package sshproxy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gitlab.com/banyan-vcs/git-cdn/internal/cache"
	"gitlab.com/banyan-vcs/git-cdn/internal/config"
	"gitlab.com/banyan-vcs/git-cdn/internal/logging"
	"gitlab.com/banyan-vcs/git-cdn/internal/nativegit"
	"gitlab.com/banyan-vcs/git-cdn/internal/protocol"
	"gitlab.com/banyan-vcs/git-cdn/internal/server"
	"golang.org/x/crypto/ssh"
)

const passwordOnlyBanner = "Git CDN supports SSH password/token authentication only; public-key authentication is not supported.\n" +
	"Use a password/token accepted by the origin, or connect directly to the origin to use SSH keys.\n"

// sessionsPerConnection bounds the session channels one connection may run
// at once. The HTTP side sizes its response broadcast pool from the same
// figure, for the two frontends of one deployment.
const sessionsPerConnection = 4

type Server struct {
	cfg              config.Config
	backend          *server.Server
	git              *nativegit.Runner
	signer           ssh.Signer
	slots            chan struct{}
	mu               sync.Mutex
	connections      map[net.Conn]bool
	closed           bool
	workers          sync.WaitGroup
	local, forwarded atomic.Uint64
	hydrations       atomic.Uint64
	logger           *slog.Logger
	connContext      func(context.Context, net.Conn) context.Context
	sessionContext   func(context.Context, SessionInfo) context.Context
	probes           probeFlights
	authFailures     authThrottle
	outbound         outbound
	// sessions counts the channels being served and live joins them; a
	// drain waits for these rather than for connections.
	sessions int
	live     sync.WaitGroup
	// refusals folds the warnings for connections turned away at the door.
	refusals logWindow
}

func New(c config.Config, backend *server.Server, options ...Option) (*Server, error) {
	if err := c.Validate(); err != nil {
		return nil, err
	}
	if c.SSH == nil {
		return nil, fmt.Errorf("ssh configuration required")
	}
	data, err := os.ReadFile(c.SSH.HostKey)
	if err != nil {
		return nil, fmt.Errorf("cannot read SSH host key")
	}
	signer, err := ssh.ParsePrivateKey(data)
	if err != nil {
		return nil, fmt.Errorf("invalid SSH host key")
	}
	proxy, err := c.OutboundProxy()
	if err != nil {
		return nil, fmt.Errorf("upstream_proxy: %w", err)
	}
	roots, err := c.UpstreamRoots()
	if err != nil {
		return nil, err
	}
	g := backend.NativeGit()
	s := &Server{cfg: c, backend: backend, git: g, signer: signer, slots: make(chan struct{}, c.SSH.MaxConnections), connections: map[net.Conn]bool{}, logger: slog.Default(), refusals: logWindow{window: refusalLogWindow},
		outbound: outbound{proxy: proxy, roots: roots}}
	for _, option := range options {
		option(s)
	}
	return s, nil
}

// SessionCount reports live SSH connections for the backend's status
// endpoint.
func (s *Server) SessionCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.connections)
}

func (s *Server) Serve(listener net.Listener) error {
	for {
		conn, err := listener.Accept()
		if err != nil {
			return err
		}
		// A source address blocked for repeated password failures is
		// closed before the handshake: it never reaches the origin.
		if peer, _, err := net.SplitHostPort(conn.RemoteAddr().String()); err == nil && s.authFailures.blocked(peer) {
			s.refuse(peer, "SSH connection refused by authentication throttle")
			conn.Close()
			continue
		}
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			conn.Close()
			return net.ErrClosed
		}
		select {
		case s.slots <- struct{}{}:
			s.connections[conn] = true
			s.workers.Add(1)
			s.mu.Unlock()
			go s.handle(conn)
		default:
			s.mu.Unlock()
			peer, _, _ := net.SplitHostPort(conn.RemoteAddr().String())
			s.refuse(peer, "SSH connection refused: connection limit reached", slog.Int("max_connections", cap(s.slots)))
			conn.Close()
		}
	}
}

// refusalLogWindow is how often one reason for turning a connection away
// is logged while it keeps happening.
const refusalLogWindow = 10 * time.Second

// refuse counts a connection turned away at the door and warns about it
// no more than once per window for that reason, with the number folded
// since. A saturated limit, or a throttled source retrying in a loop,
// would otherwise write a line per attempt; the count stays exact in the
// metric.
func (s *Server) refuse(peer, message string, attrs ...slog.Attr) {
	s.backend.RecordSSHRefusal()
	folded, ok := s.refusals.allow(message, time.Now())
	if !ok {
		return
	}
	if folded > 0 {
		attrs = append(attrs, slog.Uint64("suppressed", folded))
	}
	attrs = append(attrs, slog.String("remote_ip", peer))
	s.logger.LogAttrs(context.Background(), slog.LevelWarn, message, attrs...)
}

// logWindow folds repeats of a key: the first pass in a window is allowed
// and reports how many were folded since the previous allowed one.
type logWindow struct {
	mu     sync.Mutex
	window time.Duration
	last   map[string]time.Time
	folded map[string]uint64
}

func (w *logWindow) allow(key string, now time.Time) (folded uint64, ok bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if last, seen := w.last[key]; seen && now.Before(last.Add(w.window)) {
		w.folded[key]++
		return 0, false
	}
	if w.last == nil {
		w.last, w.folded = make(map[string]time.Time), make(map[string]uint64)
	}
	w.last[key] = now
	folded, w.folded[key] = w.folded[key], 0
	return folded, true
}

// Close stops accepting, closes every connection and waits for their
// handlers to return.
func (s *Server) Close() {
	s.mu.Lock()
	s.closed = true
	for conn := range s.connections {
		conn.Close()
	}
	s.mu.Unlock()
	s.workers.Wait()
}

// Drain waits up to grace for running sessions to finish on their own and
// then closes every connection. It reports the sessions still running
// when the grace passed, the work the close cut. The listener must
// already be closed, so nothing new arrives while it waits. It waits for
// sessions, not for connections: one whose work is done has nothing left
// to give grace to, and an idle multiplexing client would otherwise hold
// the whole window.
func (s *Server) Drain(grace time.Duration) int {
	// From here on no session is admitted: nothing may join the group
	// waited on below, and a connection the listener hands over before
	// its close takes effect is closed instead of served.
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	done := make(chan struct{})
	go func() {
		s.live.Wait()
		close(done)
	}()
	cut := 0
	select {
	case <-done:
	case <-time.After(grace):
		s.mu.Lock()
		cut = s.sessions
		s.mu.Unlock()
	}
	s.Close()
	return cut
}

// admitSession counts a session channel for the drain. It refuses once a
// drain began: nothing may join the group Drain waits on, and the session
// would be refused at its exec anyway.
func (s *Server) admitSession() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	s.live.Add(1)
	s.sessions++
	return true
}

func (s *Server) endSession() {
	s.mu.Lock()
	s.sessions--
	s.mu.Unlock()
	s.live.Done()
}

// errIdleSession cancels a connection that stayed silent for longer than
// the request timeout.
var errIdleSession = errors.New("SSH session idle beyond the request timeout")

// sessionClock bounds an SSH connection by silence instead of by age. The
// connection deadline is lastActivity + timeout: every byte read or written
// restarts it, and so does a tick on which the connection is still active.
// While local work runs on the session's behalf — hydration and packing,
// which produce no traffic — the clock is suspended; that work has its own
// deadlines. A clone that keeps transferring is therefore never cut at a
// fixed age, which for a large repository on a slow link fell inside the
// transfer, and a client that goes silent is still disconnected after the
// timeout.
type sessionClock struct {
	conn    net.Conn
	timeout time.Duration
	// ready arms the clock after the handshake, which has its own short
	// bound that activity must not extend.
	ready atomic.Bool
	// busy suspends the clock while local work runs for the session.
	busy atomic.Bool
	mu   sync.Mutex
	last time.Time
	// extended is when the connection deadline was last installed.
	extended time.Time
}

func (c *sessionClock) touch() {
	if !c.ready.Load() {
		return
	}
	c.mu.Lock()
	c.last = time.Now()
	c.mu.Unlock()
	c.extend()
}

// extend moves the connection deadline to the idle horizon. It is called on
// activity and periodically, so a transfer keeps its deadline ahead of it
// even when no single read or write reports progress.
func (c *sessionClock) extend() {
	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	// Throttle the syscall: reinstalling once a quarter of the horizon
	// has elapsed keeps the deadline at least three quarters away.
	if !c.extended.IsZero() && now.Before(c.extended.Add(c.timeout/4)) {
		return
	}
	c.extended = now
	_ = c.conn.SetDeadline(now.Add(c.timeout))
}

// idle reports how long the connection has been silent. Local work counts
// as activity: a session producing a local response is not idle.
func (c *sessionClock) idle(now time.Time) time.Duration {
	if c.busy.Load() {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return now.Sub(c.last)
}

func (c *sessionClock) watch(timeout time.Duration, done <-chan struct{}, cancel context.CancelCauseFunc) {
	ticker := time.NewTicker(max(timeout/4, 50*time.Millisecond))
	defer ticker.Stop()
	for {
		select {
		case <-done:
			return
		case now := <-ticker.C:
			if idle := c.idle(now); idle >= timeout {
				cancel(errIdleSession)
				return
			}
			c.extend()
		}
	}
}

// idleContext is the session context of a connection bounded by silence.
// Cancellation and values come from the embedded context; its deadline is
// answered from the clock, so it reports when the session would time out if
// it stayed silent rather than a fixed moment.
type idleContext struct {
	context.Context
	clock *sessionClock
}

func (c *idleContext) Deadline() (time.Time, bool) {
	c.clock.mu.Lock()
	last := c.clock.last
	c.clock.mu.Unlock()
	if c.clock.busy.Load() {
		last = time.Now()
	}
	return last.Add(c.clock.timeout), true
}

func (s *Server) handle(conn net.Conn) {
	defer func() {
		conn.Close()
		s.mu.Lock()
		delete(s.connections, conn)
		s.mu.Unlock()
		<-s.slots
		s.workers.Done()
	}()
	base := context.Background()
	if s.connContext != nil {
		if enriched := s.connContext(base, conn); enriched != nil {
			base = enriched
		}
	}
	peer, _, _ := net.SplitHostPort(conn.RemoteAddr().String())
	tune := s.backend.CurrentTuning()
	clock := &sessionClock{conn: conn}
	transport := &idleConn{Conn: conn, timeout: tune.WriteIdleTimeout, touch: clock.touch}
	var password []byte
	// Leave PublicKeyCallback unset so only password authentication is offered.
	sshConfig := &ssh.ServerConfig{
		MaxAuthTries:   3,
		BannerCallback: func(ssh.ConnMetadata) string { return passwordOnlyBanner },
		PasswordCallback: func(meta ssh.ConnMetadata, value []byte) (*ssh.Permissions, error) {
			if !slices.Contains(s.cfg.SSH.AllowedUsers, meta.User()) || len(value) == 0 || len(value) > 8192 {
				return nil, fmt.Errorf("unsupported SSH credentials")
			}
			password = append(password[:0], value...)
			return &ssh.Permissions{}, nil
		},
	}
	sshConfig.AddHostKey(s.signer)
	conn.SetDeadline(time.Now().Add(15 * time.Second))
	client, channels, requests, err := ssh.NewServerConn(transport, sshConfig)
	if err != nil {
		s.logger.DebugContext(base, "SSH handshake failed", "reason", "handshake")
		return
	}
	defer client.Close()
	defer func() { clear(password) }()
	clock.timeout = tune.RequestTimeout
	bound, cancel := context.WithCancelCause(base)
	// The session context keeps a Deadline: the idle horizon, which moves
	// with activity. Embedders deriving their own timeouts from it see the
	// moment the session may be canceled if nothing happens.
	ctx := &idleContext{Context: bound, clock: clock}
	defer cancel(nil)
	transport.enabled.Store(true)
	watchDone := make(chan struct{})
	defer close(watchDone)
	go clock.watch(tune.RequestTimeout, watchDone, cancel)
	go func() {
		<-ctx.Done()
		conn.Close()
	}()
	clock.mu.Lock()
	clock.last = time.Now()
	clock.mu.Unlock()
	clock.ready.Store(true)
	clock.extend()
	gotExec := make(chan struct{})
	var markExec sync.Once
	onExec := func() { markExec.Do(func() { close(gotExec) }) }
	grace := currentPreExecGrace()
	go func() {
		timer := time.NewTimer(grace)
		defer timer.Stop()
		select {
		case <-gotExec:
		case <-ctx.Done():
		case <-timer.C:
			cancel(errPreExecTimeout)
		}
	}()
	go func() {
		for request := range requests {
			request.Reply(request.Type == "keepalive@openssh.com", nil)
		}
	}()
	var sessions sync.WaitGroup
	active := make(chan struct{}, sessionsPerConnection)
	for channel := range channels {
		if channel.ChannelType() != "session" {
			channel.Reject(ssh.UnknownChannelType, "only Git sessions are supported")
			continue
		}
		select {
		case active <- struct{}{}:
		default:
			channel.Reject(ssh.ResourceShortage, "session capacity exceeded")
			continue
		}
		if !s.admitSession() {
			channel.Reject(ssh.ResourceShortage, "node is draining")
			<-active
			continue
		}
		ch, requests, err := channel.Accept()
		if err != nil {
			s.endSession()
			<-active
			continue
		}
		sessions.Add(1)
		go func() {
			defer sessions.Done()
			defer func() {
				<-active
				s.endSession()
			}()
			s.session(ctx, ch, requests, client.User(), password, sessionScope{peer: peer, clock: clock, onExec: onExec, cancel: cancel})
		}()
	}
	cancel(nil)
	sessions.Wait()
	if errors.Is(context.Cause(ctx), errPreExecTimeout) {
		// The client authenticated locally and then never asked for
		// anything: say why it is gone, at most once per connection.
		s.logger.InfoContext(base, "SSH connection closed without an exec", "reason", "pre_exec_grace", "remote_ip", peer, "grace_ms", grace.Milliseconds())
	}
}

// preExecGrace bounds how long a post-handshake connection may hold a slot
// before sending its first exec request. Without it, a client that passes
// the local password check and stays silent (or sends keepalives) could
// occupy max_connections until request_timeout. Stored atomically so tests
// can shorten it without racing background handlers.
var preExecGrace atomic.Int64

func currentPreExecGrace() time.Duration {
	if ns := preExecGrace.Load(); ns > 0 {
		return time.Duration(ns)
	}
	return 15 * time.Second
}

var errPreExecTimeout = errors.New("SSH connection sent no exec within grace")

// sessionScope carries what an exec needs from its connection: the source
// address for the authentication throttle, the activity clock, the
// first-exec signal and the session's cancel.
type sessionScope struct {
	peer   string
	clock  *sessionClock
	onExec func()
	cancel context.CancelCauseFunc
}

type gitCommand struct {
	name, repo, operation string
}

func unquoteArgument(arg string) string {
	if len(arg) >= 2 && (arg[0] == '\'' || arg[0] == '"') && arg[len(arg)-1] == arg[0] {
		return arg[1 : len(arg)-1]
	}
	return arg
}

func parseCommand(command string) (gitCommand, error) {
	var result gitCommand
	if strings.ContainsAny(command, "\x00\r\n") {
		return result, fmt.Errorf("invalid SSH command")
	}
	name, arg, ok := strings.Cut(command, " ")
	if !ok {
		return result, fmt.Errorf("missing Git repository")
	}
	arg = strings.TrimSpace(arg)
	switch name {
	case "git-upload-pack", "git-receive-pack":
	case "git-lfs-authenticate", "git-lfs-transfer":
		boundary := strings.LastIndexByte(arg, ' ')
		if boundary < 0 {
			return result, fmt.Errorf("missing LFS operation")
		}
		result.operation = unquoteArgument(arg[boundary+1:])
		if result.operation != "download" && result.operation != "upload" {
			return result, fmt.Errorf("unsupported LFS operation")
		}
		arg = strings.TrimSpace(arg[:boundary])
	default:
		return result, fmt.Errorf("unsupported SSH command")
	}
	arg = unquoteArgument(arg)
	// ssh:// URLs send one leading slash; forward a validated relative path to
	// the fixed upstream rather than accepting an absolute filesystem path.
	arg = strings.TrimPrefix(arg, "/")
	if err := config.ValidateRepositoryPath(arg); err != nil {
		return result, err
	}
	result.name, result.repo = name, strings.TrimSuffix(arg, ".git")+".git"
	return result, nil
}

func (s *Server) route(user, repo string) (*origin, error) {
	settings := s.cfg.SSH.Upstream
	// The site is what the repository overview files the scope under: both
	// frontends of a single-origin deployment share one, while SSH upstreams
	// carry a prefix that keeps them apart from the HTTP aliases.
	site := config.SingleUpstreamID
	if s.cfg.SSH.Mode == config.ModeMulti {
		id, path, ok := strings.Cut(repo, "/")
		if !ok {
			return nil, fmt.Errorf("missing SSH upstream prefix")
		}
		value, ok := s.cfg.SSH.Upstreams[id]
		if !ok {
			return nil, fmt.Errorf("unknown SSH upstream")
		}
		settings = &value
		site = "ssh:" + id
		repo = path
	}
	// The cache ceiling is read per session: a reload may have moved it.
	o, err := makeOrigin(*settings, user, repo, s.git, s.backend.MaxCacheBytes(), s.outbound)
	if err != nil {
		return nil, err
	}
	o.site = site
	// A single-origin deployment fronts the same upstream over both
	// protocols: share its scope, keyed by the client-visible repository
	// path. Explicit identities and multi-site routing keep their own keys.
	if s.cfg.SSH.Mode == config.ModeSingle && settings.CacheIdentityURL == "" {
		if identity, ok := s.backend.SharedScopeIdentity(repo); ok {
			o.sharedIdentity = identity
		}
	}
	return o, nil
}

func (s *Server) session(ctx context.Context, ch ssh.Channel, requests <-chan *ssh.Request, user string, password []byte, scope sessionScope) {
	defer ch.Close()
	version := ""
	for request := range requests {
		switch request.Type {
		case "env":
			var env struct{ Name, Value string }
			err := ssh.Unmarshal(request.Payload, &env)
			allowed := err == nil && env.Name == "GIT_PROTOCOL" && protocol.IsV2(env.Value)
			if allowed {
				version = env.Value
			}
			request.Reply(allowed, nil)
		case "exec":
			var exec struct{ Command string }
			if scope.onExec != nil {
				scope.onExec()
			}
			if ssh.Unmarshal(request.Payload, &exec) != nil {
				request.Reply(false, nil)
				return
			}
			command, err := parseCommand(exec.Command)
			if err != nil {
				request.Reply(false, nil)
				return
			}
			if s.backend.Draining() {
				// The node is not taking new work; the client sees the same
				// shape of failure an origin error produces, with the reason
				// on stderr instead of an opaque channel rejection.
				request.Reply(true, nil)
				go ssh.DiscardRequests(requests)
				io.WriteString(ch.Stderr(), "git-cdn: node is draining\n")
				ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{1}))
				return
			}
			if s.sessionContext != nil {
				info := SessionInfo{User: user, Command: command.name, Repository: command.repo, Operation: command.operation}
				if enriched := s.sessionContext(ctx, info); enriched != nil {
					ctx = enriched
				}
			}
			o, err := s.route(user, command.repo)
			if err != nil {
				request.Reply(false, nil)
				return
			}
			request.Reply(true, nil)
			go ssh.DiscardRequests(requests)
			code := s.execute(ctx, ch, o, password, command, version, scope)
			ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{code}))
			return
		default:
			request.Reply(false, nil)
		}
	}
}

func (s *Server) execute(ctx context.Context, ch ssh.Channel, o *origin, password []byte, command gitCommand, version string, scope sessionScope) (code uint32) {
	ctx = logging.WithLogger(ctx, s.logger.With("transport", "ssh", "repository", command.repo, "command", command.name, "upstream_host", o.settings.Address))
	started := time.Now()
	tune := s.backend.CurrentTuning()
	output := &countingChannel{Channel: ch, idle: tune.WriteIdleTimeout, cancel: scope.cancel}
	ch = output
	cacheStatus := "NONE"
	packCacheHit := false
	defer func() {
		level := slog.LevelInfo
		if code != 0 {
			level = slog.LevelWarn
		}
		if ctx.Err() != nil {
			level = slog.LevelDebug
		}
		logging.Logger(ctx, s.logger).Log(ctx, level, "SSH session completed", "upstream_user", o.user,
			"cache_status", cacheStatus, "pack_cache_hit", packCacheHit, "exit_status", code, "duration_ms", time.Since(started).Milliseconds(), "response_bytes", output.bytes)
	}()
	origin, err := o.open(ctx, password, command, version)
	if err != nil {
		// Only the origin judges passwords; a rejection there is the
		// brute-force signal this proxy can see.
		var failure *originError
		if scope.peer != "" && errors.As(err, &failure) && failure.reason == "ssh_authentication" {
			s.authFailures.record(scope.peer)
		}
		io.WriteString(ch.Stderr(), err.Error()+"\n")
		return 1
	}
	if scope.peer != "" {
		s.authFailures.accepted(scope.peer)
	}
	stderrDone := make(chan struct{})
	go func() { io.Copy(ch.Stderr(), origin.err); close(stderrDone) }()
	defer func() { origin.close(); <-stderrDone }()
	// passOn hands the session to the origin from here. output, when
	// given, was already read from the origin for the client; input was
	// already read from the client for the origin.
	passOn := func(input, output []byte) uint32 {
		cacheStatus = "BYPASS"
		return s.proxy(ch, origin, input, output)
	}
	if command.name != "git-upload-pack" || !protocol.IsV2(version) {
		return passOn(nil, nil)
	}
	// A message past max_refs_bytes goes to the client whole and the
	// session is passed on, the way the HTTP frontend answers a refs
	// response it will not parse.
	advertisement, err := readMessage(origin.out, tune.MaxRefsBytes)
	if err != nil {
		if errors.Is(err, errMessageTooLarge) {
			logging.Logger(ctx, s.logger).InfoContext(ctx, "SSH session forwarded", "reason", "oversized_refs")
			return passOn(nil, advertisement)
		}
		return 1
	}
	if _, err := ch.Write(advertisement); err != nil {
		return 1
	}
	if !bytes.Contains(advertisement, []byte("version 2\n")) {
		return passOn(nil, nil)
	}
	for {
		data, err := readBoundedMessage(ch, tune.MaxRequestBytes, protocol.MaxCommandPackets)
		if err == io.EOF {
			return 0
		}
		if err != nil {
			return 1
		}
		fetch, err := protocol.ParseFetch(data)
		if err != nil {
			return 1
		}
		if fetch.Command == "ls-refs" {
			if _, err := origin.in.Write(data); err != nil {
				return 1
			}
			response, err := readMessage(origin.out, tune.MaxRefsBytes)
			if err != nil {
				if errors.Is(err, errMessageTooLarge) {
					logging.Logger(ctx, s.logger).InfoContext(ctx, "SSH session forwarded", "reason", "oversized_refs")
					return passOn(nil, response)
				}
				return 1
			}
			if _, err := ch.Write(response); err != nil {
				return 1
			}
			continue
		}
		if fetch.Command != "fetch" || !fetch.Supported || !fetch.Done || len(fetch.Wants) == 0 {
			return passOn(data, nil)
		}
		refs, err := s.sharedRefs(ctx, o, password, tune.AuthTimeout)
		if err != nil || !refs.Allows(fetch.Wants) {
			if err == nil {
				logging.Logger(ctx, s.logger).InfoContext(ctx, "SSH fetch forwarded", "reason", "unadvertised_oid")
			}
			return passOn(data, nil)
		}
		// Hydration and packing produce no traffic while they run; the
		// connection clock stands still for them and they answer to their
		// own deadlines.
		if scope.clock != nil {
			scope.clock.busy.Store(true)
		}
		file, status, packHit, err := s.backend.PrepareSSH(ctx, o.identity(), o.site, fetch, refs, data, cache.HydrateSource(func(ctx context.Context, stage string, roots []string) error {
			s.hydrations.Add(1)
			return o.hydrate(ctx, password, stage, roots)
		}))
		if scope.clock != nil {
			scope.clock.busy.Store(false)
			scope.clock.touch()
		}
		if err != nil {
			return passOn(data, nil)
		}
		s.local.Add(1)
		cacheStatus = status
		packCacheHit = packHit
		_, err = io.Copy(ch, file)
		file.Close()
		if err != nil {
			return 1
		}
		// Stateful SSH upload-pack exits after a completed fetch. The client
		// waits for this EOF before finishing its pack/index operation.
		return 0
	}
}

// errClientStalled ends a session whose client accepted no data for a
// whole write idle timeout.
var errClientStalled = errors.New("SSH client stopped reading")

// countingChannel counts the bytes a session sends its client and bounds
// each write by the write idle timeout. The transport's write deadline
// does not reach this wait: a client that stops reading fills the SSH
// window, and the channel's Write then blocks inside the library for a
// window adjustment, not on the socket. Cancelling the session closes the
// connection, which frees the write.
type countingChannel struct {
	ssh.Channel
	bytes  int64
	idle   time.Duration
	cancel context.CancelCauseFunc
}

func (c *countingChannel) Write(p []byte) (int, error) {
	if c.idle > 0 && c.cancel != nil {
		timer := time.AfterFunc(c.idle, func() { c.cancel(errClientStalled) })
		defer timer.Stop()
	}
	n, err := c.Channel.Write(p)
	c.bytes += int64(n)
	return n, err
}

func (s *Server) proxy(ch ssh.Channel, source *originSession, input, output []byte) uint32 {
	s.forwarded.Add(1)
	s.backend.RecordSSHPassthrough()
	if len(input) > 0 {
		if _, err := source.in.Write(input); err != nil {
			return 1
		}
	}
	if len(output) > 0 {
		if _, err := ch.Write(output); err != nil {
			return 1
		}
	}
	go func() { io.Copy(source.in, ch); source.in.Close() }()
	if _, err := io.Copy(ch, source.out); err != nil {
		return 1
	}
	err := source.session.Wait()
	if err == nil {
		return 0
	}
	if exit, ok := err.(*ssh.ExitError); ok {
		return uint32(exit.ExitStatus())
	}
	return 1
}
