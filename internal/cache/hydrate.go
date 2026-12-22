package cache

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"gitlab.com/banyan-vcs/git-cdn/internal/logging"
	"gitlab.com/banyan-vcs/git-cdn/internal/nativegit"
)

// complete reports whether every object reachable from roots is cached, or
// from every ref when all is set.
func (l *Lease) complete(ctx context.Context, roots []string, all bool) bool {
	if !all {
		return l.walk(ctx, l.Dir, roots, nil) == nil
	}
	err := l.store.Git.Run(l.scope(ctx), l.Dir, strings.NewReader(strings.Join(roots, "\n")+"\n"), io.Discard, nil,
		"rev-list", "--objects", "--missing=error", "--quiet", "--all")
	return err == nil
}

// maxVerifiedRefs bounds the refs a walk may leave out: each costs a commit
// parse and a tree marking. A repository with more refs than this takes
// the walk over the whole closure.
const maxVerifiedRefs = 16384

// closureInput is the stdin of a walk from roots. With verified — one
// object per ref, after a full walk found their closures complete — the
// refs are negated, everything reachable from them counts as present, and
// the walk covers only what the roots add: it stops where the roots'
// history meets theirs.
func closureInput(roots, verified []string) string {
	if len(verified) > maxVerifiedRefs {
		verified = nil
	}
	var in strings.Builder
	for _, root := range roots {
		in.WriteString(root)
		in.WriteString("\n")
	}
	for _, oid := range uniqueOIDs(verified) {
		in.WriteString("^")
		in.WriteString(oid)
		in.WriteString("\n")
	}
	return in.String()
}

// walk fails when an object reachable from roots is missing; see
// closureInput for what verified leaves out.
func (l *Lease) walk(ctx context.Context, dir string, roots, verified []string) error {
	return l.store.Git.Run(l.scope(ctx), dir, strings.NewReader(closureInput(roots, verified)), io.Discard, nil,
		"rev-list", "--objects", "--missing=error", "--quiet", "--stdin")
}

// rootsIndexMinScopeBytes gates the indexed completeness check by scope
// size. Consulting the index costs two git processes; the full walk it can
// replace costs one process plus a traversal of every object. Small scopes
// take the walk directly — measured on the benchmark fixture the index was
// a net pessimization — while large ones amortize the processes instantly.
const rootsIndexMinScopeBytes = 64 << 20

// Complete reports whether every object reachable from roots is already
// cached. Shared reader leases use it to decide whether a response can
// be generated without an exclusive lease. Large scopes first consult the
// pinned root index and fall back to the authoritative full walk.
func (l *Lease) Complete(ctx context.Context, roots []string) bool {
	if _, err := os.Stat(filepath.Join(l.Dir, "HEAD")); err != nil {
		return false
	}
	if l.indexedScope() && l.rootsCover(ctx, roots) {
		return true
	}
	return l.complete(ctx, roots, false)
}

// indexedScope reports whether the scope is large enough for the index to
// pay for its two git processes.
func (l *Lease) indexedScope() bool {
	l.store.mu.Lock()
	defer l.store.mu.Unlock()
	return l.entry.size >= rootsIndexMinScopeBytes
}

// rootsCover is the indexed completeness check. Refs under refs/cache/
// name closures that hydration verified complete — roots at publication,
// upstream refs only for objects whose closure passed the walk, retained
// refs preserving dropped roots with their objects. When every want is an
// ancestor of some indexed ref, the want's object closure is necessarily
// present and the full rev-list walk — a per-request traversal of the
// entire object graph on warm incremental fetches — can be skipped.
// Doubt (no refs, an error, a want outside every closure) falls back to
// the walk. The index is a hint, not proof: externally deleted packs, or
// a roots pin left by an interrupted publish, defeat it — but the shared
// generation then fails and the exclusive path's authoritative walk
// rehydrates, so the cache still self-heals within one request.
func (l *Lease) rootsCover(ctx context.Context, wants []string) bool {
	ctx = l.scope(ctx)
	output, err := l.store.Git.Output(ctx, l.Dir, "", "for-each-ref", "--format=%(objectname)", "refs/cache/")
	if err != nil {
		return false
	}
	var in strings.Builder
	for _, want := range wants {
		in.WriteString(want)
		in.WriteString("\n")
	}
	indexed := false
	for _, line := range strings.Split(strings.TrimSpace(string(output)), "\n") {
		oid := strings.TrimSpace(line)
		if oid == "" {
			continue
		}
		indexed = true
		in.WriteString("^")
		in.WriteString(oid)
		in.WriteString("\n")
	}
	if !indexed {
		return false
	}
	output, err = l.store.Git.Output(ctx, l.Dir, in.String(), "rev-list", "--max-count=1", "--stdin")
	return err == nil && len(output) == 0
}

// Ensure receives objects in a separate repository before publishing complete roots.
type HydrateSource func(context.Context, string, []string) error

// Outbound shapes the Git child processes that hydrate objects the way the
// service shapes its own origin connections. Without it an origin that is
// only reachable through the proxy, or whose certificate comes from a
// private authority, answers every probe and fails every hydration.
type Outbound struct {
	// Proxy routes fetches through an http, https or socks5 proxy. A
	// loopback origin is left off it, as it is off the service's transport.
	Proxy string
	// CAFile is a PEM bundle that replaces the system roots.
	CAFile string
}

// loopbackNoProxy names the origins that stay off a configured proxy. The
// service's transport skips the host "localhost" and loopback addresses;
// the list says the same to Git's curl, with the range entry for the curl
// versions that read it.
const loopbackNoProxy = "localhost,127.0.0.1,127.0.0.0/8,::1"

// SetOutbound applies the egress configuration to hydration. It belongs
// before the store serves requests: the setting needs a restart to change.
func (s *Store) SetOutbound(outbound Outbound) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.outbound = outbound
}

func (s *Store) hydrationOutbound() Outbound {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.outbound
}

func (l *Lease) Ensure(ctx context.Context, origin string, headers [][2]string, roots []string) (bool, error) {
	return l.EnsureWith(ctx, roots, func(ctx context.Context, stage string, roots []string) error {
		outbound := l.store.hydrationOutbound()
		pairs := [][2]string{
			{"credential.helper", ""}, {"credential.interactive", "false"},
			{"http.proxy", outbound.Proxy}, {"http.followRedirects", "false"},
			{"http.sslVerify", "true"}, {"http.extraHeader", ""},
			{"fetch.fsckObjects", "true"}, {"core.hooksPath", os.DevNull},
			{"fetch.unpackLimit", "0"}, {"transfer.unpackLimit", "0"},
		}
		if outbound.CAFile != "" {
			pairs = append(pairs, [2]string{"http.sslCAInfo", outbound.CAFile})
			if runtime.GOOS == "windows" {
				// Git for Windows verifies with Schannel unless its system
				// configuration says otherwise, and the Git children do not
				// read that. Schannel refuses a private authority whose
				// revocation it cannot check. The bundle is OpenSSL's trust
				// store: naming that backend verifies by the bundle alone,
				// as the service's own connections do.
				pairs = append(pairs, [2]string{"http.sslBackend", "openssl"})
			}
		}
		for _, h := range headers {
			pairs = append(pairs, [2]string{"http." + strings.TrimSuffix(origin, "/") + "/.extraHeader", h[0] + ": " + h[1]})
		}
		// Refspecs travel on stdin: a default clone of a many-ref repository
		// or an include-tag fetch covering thousands of tags names more
		// roots than a command line holds on every platform.
		var refspecs strings.Builder
		for _, root := range roots {
			refspecs.WriteString(root)
			refspecs.WriteString(":refs/cache/roots/")
			refspecs.WriteString(root)
			refspecs.WriteString("\n")
		}
		env := nativegit.ConfigEnvironment(pairs)
		if outbound.Proxy != "" {
			// Every Git child runs with NO_PROXY=* so that a proxy variable
			// from the environment never applies, and curl honours that
			// list over the configured proxy too. With a proxy configured
			// the list names the loopback origins the service's transport
			// leaves off it.
			env["NO_PROXY"] = loopbackNoProxy
		}
		args := []string{"-c", "protocol.version=2", "fetch", "--no-tags", "--no-recurse-submodules", "--no-auto-maintenance", "--no-write-fetch-head", "--stdin", origin}
		return l.store.Git.Run(ctx, stage, strings.NewReader(refspecs.String()), io.Discard, env, args...)
	})
}

// Hydration is one attempt to fetch into a scope the objects its roots
// need: the staging repository the fetch lands in, what the verification
// walk may leave out, and the record of how the attempt went.
type Hydration struct {
	lease   *Lease
	started time.Time
	phase   string
	// attempted marks that the fetch itself ran (and failed); a request
	// whose deadline ran out before that says nothing about the scope.
	attempted bool
	stage     string
	open      bool
	verified  []string
	exists    bool
}

// BeginHydration reports whether every object reachable from roots is
// cached, in which case there is nothing to fetch. Otherwise it makes the
// checks that keep a failing or a full scope from fetching, and opens the
// staging repository the fetch lands in: Ingest runs the fetch, and
// DropHydration gives the attempt up. The two steps are apart so that a
// caller delivering the pack its own way — the service answers a cold
// request with the origin's pack while Git indexes it — decides between
// them once it knows there is something to fetch. The caller holds the
// scope's exclusive gate throughout.
func (l *Lease) BeginHydration(ctx context.Context, roots []string) (hit bool, h *Hydration, err error) {
	ctx = l.scope(ctx)
	h = &Hydration{lease: l, started: time.Now(), phase: "scope"}
	// A hydration that goes on to Ingest is recorded there, where it ends.
	defer func() {
		if err != nil || hit {
			l.DropHydration(h)
			h.end(ctx, roots, hit, err)
		}
	}()
	if err = l.store.ensureScope(l.entry.key); err != nil {
		return false, h, err
	}
	_, existsErr := os.Stat(filepath.Join(l.Dir, "HEAD"))
	h.exists = existsErr == nil
	h.phase = "check_objects"
	if h.exists && l.complete(ctx, roots, false) {
		return true, h, nil
	}
	// Roots that are missing are not fetched while the scope backs off from
	// its last failed hydration: the attempt costs a full fetch_timeout
	// under the exclusive gate, and repeating it per request is what the
	// storm does.
	if l.store.hydrationBlocked(l.entry.key) {
		h.phase = "backoff"
		return false, h, ErrHydrationBackoff
	}
	// A fetch lands a new pack on the volume. Below its floor that is left
	// undone, and like a backoff this is no failure of the scope.
	if l.store.diskLow() {
		h.phase = "disk_floor"
		return false, h, ErrDiskLow
	}
	h.phase = "initialize_staging"
	if h.stage, err = os.MkdirTemp(l.store.Tmp, "hydrate-"); err != nil {
		return false, h, err
	}
	h.open = true
	if err = l.store.Git.InitBare(ctx, h.stage); err != nil {
		return false, h, err
	}
	if !h.exists {
		err = atomicFile(h.stage, gcFile, []byte(fmt.Sprintf("%d\n", time.Now().Unix())))
	}
	return false, h, err
}

// Ingest runs source in the hydration's staging repository, verifies that
// what it brought completes the roots, and publishes it to the scope. It
// ends the hydration either way: the staging repository goes once it has
// served. The caller holds the scope's exclusive gate until it returns.
func (l *Lease) Ingest(ctx context.Context, h *Hydration, roots []string, source HydrateSource) (err error) {
	ctx = l.scope(ctx)
	defer func() {
		l.DropHydration(h)
		h.end(ctx, roots, false, err)
	}()
	// The hydration source runs under this context too, so the Git
	// processes of a source the service did not write are confined as well.
	h.Fetching()
	logging.Logger(ctx, l.store.Git.Logger()).InfoContext(ctx, "cache hydration started", "cache_key", l.entry.key, "root_count", len(roots))
	if err := l.runBounded(ctx, h.stage, func(ctx context.Context) error { return source(ctx, h.stage, roots) }); err != nil {
		return err
	}
	h.phase = "verify_objects"
	if err := l.walk(ctx, h.stage, roots, h.verified); err != nil {
		return err
	}
	h.phase = "publish_objects"
	return l.publish(ctx, h.stage, roots, h.exists, h.verified)
}

// DropHydration abandons a hydration: its staging repository goes, and
// nothing of the attempt reaches the scope.
func (l *Lease) DropHydration(h *Hydration) {
	if !h.open {
		return
	}
	h.open = false
	os.RemoveAll(h.stage)
}

// FailHydration gives a hydration up with the error of a fetch that did not
// run through Ingest: it counts against the scope as a fetch that failed
// does, and the next attempt waits for the backoff.
func (l *Lease) FailHydration(ctx context.Context, h *Hydration, roots []string, err error) error {
	l.DropHydration(h)
	h.end(ctx, roots, false, err)
	return err
}

// Fresh reports whether the scope held nothing when the hydration began:
// this is the first fetch into it.
func (h *Hydration) Fresh() bool { return !h.exists }

// Fetching marks the hydration at its fetch, wherever that runs: Ingest
// does, and so does a caller fetching its own way before it. A failure
// from here is a fetch that ran.
func (h *Hydration) Fetching() {
	h.phase, h.attempted = "fetch_objects", true
}

func (h *Hydration) attrs(roots []string) []slog.Attr {
	return []slog.Attr{slog.String("cache_key", h.lease.entry.key), slog.String("phase", h.phase), slog.Int("root_count", len(roots)),
		slog.Int64("duration_ms", time.Since(h.started).Milliseconds())}
}

// end records how a hydration went, from the step that ended it. A canceled
// caller left or the service is stopping; that says nothing about the scope.
// Anything else does: a fetch that ran out of time or broke off, a local
// failure around it, and the scope backs off from the next attempt. The
// disk floor is no failure either, wherever it stopped the attempt: the
// volume, not the scope, is what did.
func (h *Hydration) end(ctx context.Context, roots []string, hit bool, err error) {
	l := h.lease
	switch {
	case err == nil && hit:
		logging.Logger(ctx, l.store.Git.Logger()).LogAttrs(ctx, slog.LevelDebug, "cache objects reused", h.attrs(roots)...)
	case errors.Is(err, ErrHydrationBackoff):
		attrs := append(h.attrs(roots), slog.Int64("backoff_ms", l.store.hydrationWait(l.entry.key).Milliseconds()))
		logging.Logger(ctx, l.store.Git.Logger()).LogAttrs(ctx, slog.LevelDebug, "cache hydration deferred by backoff", attrs...)
	case errors.Is(err, ErrDiskLow):
		logging.Logger(ctx, l.store.Git.Logger()).LogAttrs(ctx, slog.LevelDebug, "cache hydration deferred below the disk floor", h.attrs(roots)...)
	case err != nil:
		attrs := h.attrs(roots)
		if err == ErrCapacity {
			attrs = append(attrs, slog.String("reason", "capacity_unavailable"))
		}
		if !errors.Is(err, context.Canceled) && (h.attempted || !errors.Is(err, context.DeadlineExceeded)) {
			attrs = append(attrs, slog.Int64("backoff_ms", l.store.hydrationFailed(l.entry.key).Milliseconds()))
		}
		logging.Failure(ctx, l.store.Git.Logger(), "cache hydration failed", err, attrs...)
	default:
		l.store.hydrationDuration.Observe(time.Since(h.started))
		logging.Logger(ctx, l.store.Git.Logger()).LogAttrs(ctx, slog.LevelInfo, "cache objects hydrated", h.attrs(roots)...)
		l.store.mu.Lock()
		l.entry.hydrateSince++
		l.entry.writes++
		l.store.mu.Unlock()
		l.store.hydrationRecovered(l.entry.key)
	}
}

// negotiate lets the fetch leave out what the scope holds: the staging
// repository sees the scope's objects, and the walk after the fetch may
// stop where the roots' history meets the closures of the scope's refs.
// Both hold only when the scope's own dependency graph is intact, which the
// full walk here finds.
func (l *Lease) negotiate(ctx context.Context, h *Hydration) error {
	ctx = l.scope(ctx)
	if !h.exists || !l.complete(ctx, nil, true) {
		return nil
	}
	objects := filepath.Join(l.Dir, "objects")
	if err := os.WriteFile(filepath.Join(h.stage, "objects", "info", "alternates"), []byte(objects+"\n"), 0600); err != nil {
		return err
	}
	refs, err := l.store.Git.Output(ctx, l.Dir, "", "for-each-ref", "--format=%(refname) %(objectname)")
	if err != nil {
		return err
	}
	var updates strings.Builder
	for _, line := range strings.Split(strings.TrimSpace(string(refs)), "\n") {
		if line == "" {
			continue
		}
		name, oid, found := strings.Cut(line, " ")
		if !found {
			return fmt.Errorf("invalid cached ref")
		}
		h.verified = append(h.verified, oid)
		if strings.HasPrefix(name, "refs/cache/roots/") {
			fmt.Fprintf(&updates, "update %s %s\n", name, oid)
		}
	}
	if updates.Len() == 0 {
		return nil
	}
	return l.store.Git.Run(ctx, h.stage, strings.NewReader(updates.String()), io.Discard, nil, "update-ref", "--stdin")
}

func (l *Lease) EnsureWith(ctx context.Context, roots []string, source HydrateSource) (hit bool, err error) {
	hit, h, err := l.BeginHydration(ctx, roots)
	if err != nil || hit {
		return hit, err
	}
	h.phase = "negotiate"
	if err := l.negotiate(ctx, h); err != nil {
		return false, l.FailHydration(ctx, h, roots, err)
	}
	return false, l.Ingest(ctx, h, roots, source)
}

// Detached runs work after the request that prepared it has answered, in a
// worker the store's Close joins. The context work gets ends with the store
// or after timeout, and keeps the values of ctx, among them the request's
// logger and the Git scope. A store that is closing, or has no Git, takes
// no work: the answer is false, and the caller keeps what it meant to run.
func (s *Store) Detached(ctx context.Context, timeout time.Duration, work func(context.Context)) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.maintenance == nil {
		return false
	}
	s.workers.Add(1)
	base, cancel := context.WithTimeout(s.maintenance, timeout)
	go func() {
		defer s.workers.Done()
		defer cancel()
		work(detached{Context: base, values: ctx})
	}()
	return true
}

// detached is a context whose cancellation and deadline are its own and
// whose values come from the context the work was started in.
type detached struct {
	context.Context
	values context.Context
}

func (d detached) Value(key any) any { return d.values.Value(key) }
