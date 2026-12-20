package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"gitlab.com/banyan-vcs/git-cdn/internal/config"
	"gitlab.com/banyan-vcs/git-cdn/internal/server"
	"gitlab.com/banyan-vcs/git-cdn/internal/sshproxy"
)

// logLevel adapts slog.Level to the pflag Value interface, parsing the
// same DEBUG/INFO/WARN/ERROR words the flag has always accepted.
type logLevel slog.Level

func (l *logLevel) String() string { return slog.Level(*l).String() }

func (l *logLevel) Type() string { return "level" }

func (l *logLevel) Set(text string) error {
	var parsed slog.Level
	if err := parsed.UnmarshalText([]byte(text)); err != nil {
		return fmt.Errorf("invalid log level %q", text)
	}
	*l = logLevel(parsed)
	return nil
}

func newServeCommand() *cobra.Command {
	var (
		path  string
		level logLevel = logLevel(slog.LevelInfo)
	)
	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Run the CDN daemon",
		Args:  cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			logger := slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: (*slog.Level)(&level)}))
			return serve(logger, path)
		},
	}
	cmd.Flags().StringVar(&path, "config", config.DefaultConfigPath, "Path to the YAML configuration")
	cmd.Flags().Var(&level, "log-level", "Log level: DEBUG, INFO, WARN or ERROR")
	return cmd
}

// shutdownGrace bounds how long in-flight work may finish after a stop
// signal. HTTP responses and SSH sessions get the same window.
var shutdownGrace = 15 * time.Second

// drainListener hands the HTTP server connections that finish sending
// before they close, once the stop signal has arrived. A handler counts a
// response as sent when the kernel has taken the bytes; a client on a slow
// link has not received them yet, and in a container the network leaves
// with the process, so exiting then cut the tail off a transfer that had
// made its grace. On Linux, closing waits no longer than the grace that is
// left for the kernel to hand the bytes over. A wait that runs out left
// bytes behind and is counted for the shutdown log.
type drainListener struct {
	net.Listener
	// stopAt is the end of the grace, stored at the stop signal. Before
	// it a close is a plain close.
	stopAt      atomic.Value
	undelivered atomic.Int64
}

func (l *drainListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &drainConn{Conn: conn, listener: l}, nil
}

func (l *drainListener) stop(grace time.Duration) {
	l.stopAt.Store(time.Now().Add(grace))
}

type drainConn struct {
	net.Conn
	listener *drainListener
	// closing serializes Close and stays held until the close is done.
	// During a stop the server closes an idle connection from two
	// goroutines, Shutdown and the connection's own loop, and a second
	// caller that returned at once let Shutdown count the connection done
	// while the first was still waiting on the network.
	closing sync.Mutex
	closed  bool
}

func (c *drainConn) Close() error {
	c.closing.Lock()
	defer c.closing.Unlock()
	if c.closed {
		return net.ErrClosed
	}
	c.closed = true
	// Linux is the system where a lingering close is known to wait for
	// the kernel; on Windows and macOS Close returns at once with the
	// option set, so it is not set there and nothing is waited for.
	if runtime.GOOS != "linux" {
		return c.Conn.Close()
	}
	var wait time.Duration
	if deadline, ok := c.listener.stopAt.Load().(time.Time); ok {
		if remaining := time.Until(deadline); remaining > 0 {
			// Whole seconds, rounded up: the wait outlasts the grace by
			// less than one.
			wait = time.Duration(int(remaining/time.Second)+1) * time.Second
			if tcp, ok := c.Conn.(*net.TCPConn); ok {
				_ = tcp.SetLinger(int(wait / time.Second))
			}
		}
	}
	started := time.Now()
	err := c.Conn.Close()
	if wait > 0 && time.Since(started) >= wait-100*time.Millisecond {
		c.listener.undelivered.Add(1)
	}
	return err
}

// CloseWrite keeps the standard server's early-close path working: a
// connection it answered before the request body was read is half-closed
// first, so the client sees the whole response before the socket goes.
func (c *drainConn) CloseWrite() error {
	if tcp, ok := c.Conn.(*net.TCPConn); ok {
		return tcp.CloseWrite()
	}
	return errors.New("connection cannot be half-closed")
}

// serve runs the daemon until SIGINT or SIGTERM arrives.
func serve(logger *slog.Logger, path string) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return run(ctx, stop, logger, path)
}

// newHTTPServer builds the server behind one listener. net/http reports its
// own failures through a log.Logger, in plain text; left to its default,
// they went to stderr beside the structured log. They go into it instead.
func newHTTPServer(logger *slog.Logger) *http.Server {
	return &http.Server{
		ErrorLog:          log.New(httpErrorWriter{logger: logger}, "", 0),
		ReadHeaderTimeout: 10 * time.Second,
	}
}

// httpErrorWriter takes what net/http reports about a connection, over
// HTTP/1 and HTTP/2 alike. A TLS handshake that never started, or a
// listener that stumbled, is what a port scan or a misconfigured probe
// leaves: a debug record, which the default level leaves out. A panic the
// server caught in a handler is a defect of this process and stays
// visible.
type httpErrorWriter struct {
	logger *slog.Logger
}

func (w httpErrorWriter) Write(p []byte) (int, error) {
	line := strings.TrimSuffix(string(p), "\n")
	if strings.HasPrefix(line, "http: panic serving") || strings.HasPrefix(line, "http2: panic serving") {
		w.logger.Error(line)
	} else {
		w.logger.Debug(line)
	}
	return len(p), nil
}

// run serves both frontends until ctx is done — the stop signal, or stop
// called by a listener that failed — and returns once in-flight transfers
// had their grace.
func run(ctx context.Context, stop context.CancelFunc, logger *slog.Logger, path string) error {
	c, err := config.Load(path)
	if err != nil {
		return err
	}
	handler, err := server.New(c, logger)
	if err != nil {
		return err
	}
	defer handler.Close()
	handler.SetConfigPath(path)
	if c.AdminListen != nil && *c.AdminListen != "" {
		// Loopback-only operations endpoint: status, scopes, drain and
		// reload. It stops accepting with the other listeners so a
		// shutdown cuts all entrances at once.
		adminServer := newHTTPServer(logger)
		adminServer.Handler = handler.AdminHandler()
		adminServer.BaseContext = func(_ net.Listener) context.Context { return ctx }
		adminListener, err := net.Listen("tcp", *c.AdminListen)
		if err != nil {
			return err
		}
		defer adminListener.Close()
		go func() {
			<-ctx.Done()
			// Close the server, not just its listener: Serve maps a closed
			// listener to ErrServerClosed only while the server itself is
			// shutting down, so a bare listener close was reported as a
			// listener failure on every stop.
			adminServer.Close()
		}()
		go func() {
			// net.ErrClosed is this listener being closed by run's deferred
			// cleanup on the way out after another listener failed to start;
			// that failure is already the returned error and must not be
			// reported a second time.
			if err := adminServer.Serve(adminListener); err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, net.ErrClosed) {
				logger.Error("admin listener failed")
				stop()
			}
		}()
		logger.Info("git CDN admin listening", "address", adminListener.Addr().String())
	}
	// sshStopped is closed once the SSH frontend stopped accepting and its
	// running sessions had their grace.
	var sshStopped chan struct{}
	if c.SSH != nil {
		sshServer, err := sshproxy.New(c, handler, sshproxy.WithLogger(logger))
		if err != nil {
			return err
		}
		handler.SetSSHSessionCounter(sshServer.SessionCount)
		sshListener, err := net.Listen("tcp", c.SSH.Listen)
		if err != nil {
			sshServer.Close()
			return err
		}
		defer sshServer.Close()
		defer sshListener.Close()
		sshStopped = make(chan struct{})
		go func() {
			defer close(sshStopped)
			// Stop accepting first, then give running clones the same
			// grace the HTTP server gets before they are cut off. run
			// waits for this: returning earlier would reach the deferred
			// Close and cut every session the grace was meant to protect.
			<-ctx.Done()
			sshListener.Close()
			if cut := sshServer.Drain(shutdownGrace); cut > 0 {
				logger.Warn("shutdown grace expired; closing SSH sessions", "sessions", cut)
			}
		}()
		go func() {
			if err := sshServer.Serve(sshListener); err != nil && !errors.Is(err, net.ErrClosed) {
				logger.Error("SSH listener failed")
				stop()
			}
		}()
		logger.Info("git CDN SSH listening", "address", sshListener.Addr().String())
	}
	// No absolute ReadTimeout: it bounded the whole request including a
	// push body, so an upload that took longer than it was cut off while
	// still making progress. Headers keep their own deadline, and the
	// handler bounds each request-body read by the idle timeout instead.
	// Request contexts are not derived from the stop signal: cancelling
	// them trips the per-request deadline handler, which moves the socket
	// deadlines to now, and the next write of every in-flight response
	// failed at the signal instead of after the grace. A client that
	// disconnects still cancels its own request; Shutdown below bounds the
	// rest.
	httpServer := newHTTPServer(logger)
	httpServer.Addr = c.Listen
	httpServer.Handler = handler
	httpServer.IdleTimeout = 2 * time.Minute
	listener, err := net.Listen("tcp", c.Listen)
	if err != nil {
		return err
	}
	defer listener.Close()
	serving := &drainListener{Listener: listener}
	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		<-ctx.Done()
		serving.stop(shutdownGrace)
		shutdown, cancel := context.WithTimeout(context.Background(), shutdownGrace)
		defer cancel()
		if err := httpServer.Shutdown(shutdown); err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				logger.Warn("shutdown grace expired; closing remaining connections", "active_requests", handler.ActiveRequests())
			}
			httpServer.Close()
		}
		if cut := serving.undelivered.Load(); cut > 0 {
			logger.Warn("shutdown grace expired; responses still undelivered", "responses", cut)
		}
	}()
	logger.Info("git CDN listening", "address", listener.Addr().String(), "mode", c.Mode, "tls", c.TLSCert != "")
	if c.TLSCert != "" {
		err = httpServer.ServeTLS(serving, c.TLSCert, c.TLSKey)
	} else {
		err = httpServer.Serve(serving)
	}
	// Serve has returned: a listener failure is the returned error, and a
	// stop signal closed the server underneath it. Either way the other
	// frontends stop now, and their shutdown is waited for below.
	stop()
	<-shutdownDone
	if sshStopped != nil {
		<-sshStopped
	}
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}
