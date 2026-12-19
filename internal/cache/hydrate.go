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

func (l *Lease) complete(ctx context.Context, roots []string, all bool) bool {
	ctx = l.scope(ctx)
	args := []string{"rev-list", "--objects", "--missing=error", "--quiet"}
	if all {
		args = append(args, "--all")
	} else {
		args = append(args, "--stdin")
	}
	err := l.store.Git.Run(ctx, l.Dir, strings.NewReader(strings.Join(roots, "\n")+"\n"), io.Discard, nil, args...)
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

func (l *Lease) EnsureWith(ctx context.Context, roots []string, source HydrateSource) (hit bool, err error) {
	// The hydration source runs under this context too, so the Git
	// processes of a source the service did not write are confined as well.
	ctx = l.scope(ctx)
	started := time.Now()
	phase := "scope"
	// attempted marks that the fetch itself ran (and failed); a request
	// whose deadline ran out before that says nothing about the scope.
	attempted := false
	defer func() {
		attrs := []slog.Attr{slog.String("cache_key", l.entry.key), slog.String("phase", phase), slog.Int("root_count", len(roots)),
			slog.Int64("duration_ms", time.Since(started).Milliseconds())}
		switch {
		case err == nil:
			if hit {
				logging.Logger(ctx, l.store.Git.Logger()).LogAttrs(ctx, slog.LevelDebug, "cache objects reused", attrs...)
			} else {
				logging.Logger(ctx, l.store.Git.Logger()).LogAttrs(ctx, slog.LevelInfo, "cache objects hydrated", attrs...)
			}
		case errors.Is(err, ErrHydrationBackoff):
			attrs = append(attrs, slog.Int64("backoff_ms", l.store.hydrationWait(l.entry.key).Milliseconds()))
			logging.Logger(ctx, l.store.Git.Logger()).LogAttrs(ctx, slog.LevelDebug, "cache hydration deferred by backoff", attrs...)
		case errors.Is(err, ErrDiskLow):
			logging.Logger(ctx, l.store.Git.Logger()).LogAttrs(ctx, slog.LevelDebug, "cache hydration deferred below the disk floor", attrs...)
		default:
			if err == ErrCapacity {
				attrs = append(attrs, slog.String("reason", "capacity_unavailable"))
			}
			// A canceled caller left or the service is stopping; that says
			// nothing about the scope. Anything else does: a fetch that ran
			// out of time, a local failure before it.
			if !errors.Is(err, context.Canceled) && (attempted || !errors.Is(err, context.DeadlineExceeded)) {
				attrs = append(attrs, slog.Int64("backoff_ms", l.store.hydrationFailed(l.entry.key).Milliseconds()))
			}
			logging.Failure(ctx, l.store.Git.Logger(), "cache hydration failed", err, attrs...)
		}
	}()
	g := l.store.Git
	if err = l.store.ensureScope(l.entry.key); err != nil {
		return false, err
	}
	_, existsErr := os.Stat(filepath.Join(l.Dir, "HEAD"))
	exists := existsErr == nil
	phase = "check_objects"
	if exists && l.complete(ctx, roots, false) {
		return true, nil
	}
	// Roots that are missing are not fetched while the scope backs off from
	// its last failed hydration: the attempt costs a full fetch_timeout
	// under the exclusive gate, and repeating it per request is what the
	// storm does.
	if l.store.hydrationBlocked(l.entry.key) {
		phase = "backoff"
		return false, ErrHydrationBackoff
	}
	// A fetch lands a new pack on the volume. Below its floor that is left
	// undone, and like a backoff this is no failure of the scope.
	if l.store.diskLow() {
		phase = "disk_floor"
		return false, ErrDiskLow
	}
	phase = "initialize_staging"
	stage, err := os.MkdirTemp(l.store.Tmp, "hydrate-")
	if err != nil {
		return false, err
	}
	defer os.RemoveAll(stage)
	if err := g.InitBare(ctx, stage); err != nil {
		return false, err
	}
	if !exists {
		if err := atomicFile(stage, gcFile, []byte(fmt.Sprintf("%d\n", time.Now().Unix()))); err != nil {
			return false, err
		}
	}
	// Use previous roots for negotiation only if their dependency graph is
	// intact. A walk that found it intact also names what the later walks
	// may leave out: the closures of every ref.
	phase = "negotiate"
	var verified []string
	if exists && l.complete(ctx, nil, true) {
		objects := filepath.Join(l.Dir, "objects")
		if err := os.WriteFile(filepath.Join(stage, "objects", "info", "alternates"), []byte(objects+"\n"), 0600); err != nil {
			return false, err
		}
		refs, err := g.Output(ctx, l.Dir, "", "for-each-ref", "--format=%(refname) %(objectname)")
		if err != nil {
			return false, err
		}
		var updates strings.Builder
		for _, line := range strings.Split(strings.TrimSpace(string(refs)), "\n") {
			if line == "" {
				continue
			}
			name, oid, found := strings.Cut(line, " ")
			if !found {
				return false, fmt.Errorf("invalid cached ref")
			}
			verified = append(verified, oid)
			if strings.HasPrefix(name, "refs/cache/roots/") {
				fmt.Fprintf(&updates, "update %s %s\n", name, oid)
			}
		}
		if updates.Len() > 0 {
			if err := g.Run(ctx, stage, strings.NewReader(updates.String()), io.Discard, nil, "update-ref", "--stdin"); err != nil {
				return false, err
			}
		}
	}
	phase = "fetch_objects"
	logging.Logger(ctx, g.Logger()).InfoContext(ctx, "cache hydration started", "cache_key", l.entry.key, "root_count", len(roots))
	attempted = true
	if err := l.runBounded(ctx, stage, func(ctx context.Context) error { return source(ctx, stage, roots) }); err != nil {
		return false, err
	}
	phase = "verify_objects"
	if err := l.walk(ctx, stage, roots, verified); err != nil {
		return false, err
	}
	phase = "publish_objects"
	if err := l.publish(ctx, stage, roots, exists, verified); err != nil {
		return false, err
	}
	// Hydrations grow the root set; the count feeds the accumulation gate
	// that reconciles scopes whose upstream snapshot never drifts.
	l.store.mu.Lock()
	l.entry.hydrateSince++
	l.store.mu.Unlock()
	l.store.hydrationRecovered(l.entry.key)
	return false, nil
}
