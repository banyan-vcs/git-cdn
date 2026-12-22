package cache

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gitlab.com/banyan-vcs/git-cdn/internal/nativegit"
	"gitlab.com/banyan-vcs/git-cdn/internal/protocol"
)

func maintenanceGit(t *testing.T, g *nativegit.Runner, dir string, args ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if len(args) > 0 && args[0] == "commit" {
		env := map[string]string{"GIT_AUTHOR_NAME": "Cache Test", "GIT_AUTHOR_EMAIL": "test@example.invalid", "GIT_COMMITTER_NAME": "Cache Test", "GIT_COMMITTER_EMAIL": "test@example.invalid"}
		// A Git child sees no GIT_ variable of the process, so a test that
		// pins the clock with t.Setenv gets the dates passed here.
		for _, name := range []string{"GIT_AUTHOR_DATE", "GIT_COMMITTER_DATE"} {
			if value := os.Getenv(name); value != "" {
				env[name] = value
			}
		}
		require.NoError(t, g.Run(ctx, dir, nil, os.Stderr, env, args...))
		return ""
	}
	output, err := g.Output(ctx, dir, "", args...)
	require.NoError(t, err, "git %v", args)
	return strings.TrimSpace(string(output))
}

func packCount(dir string) int {
	files, _ := filepath.Glob(filepath.Join(dir, "objects", "pack", "*.pack"))
	return len(files)
}

func populatedLease(t *testing.T, threshold int, formats ...string) (*Store, *Lease, []string) {
	t.Helper()
	s, l, _, roots := hydratedScope(t, threshold, formats...)
	return s, l, roots
}

// hydratedScope is populatedLease with the work repository the roots were
// committed in, for tests that commit there again.
func hydratedScope(t *testing.T, threshold int, formats ...string) (*Store, *Lease, string, []string) {
	t.Helper()
	s, l, work := scopeLease(t, threshold, formats...)
	roots := populateScope(t, s.Git, l, work, 10)
	require.GreaterOrEqual(t, packCount(l.Dir), 2)
	return s, l, work, roots
}

// scopeLease opens a store that indexes packs of any size and returns an
// exclusive lease on a scope of it and an empty work repository.
func scopeLease(t *testing.T, threshold int, formats ...string) (*Store, *Lease, string) {
	t.Helper()
	g, err := nativegit.New("git", 4)
	require.NoError(t, err)
	s, err := Open(t.TempDir(), g, 64<<20, RepackOptions{PackThreshold: threshold, Timeout: 30 * time.Second, BitmapMinPack: 1})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	l, err := s.Acquire(context.Background(), s.Key("origin/repository.git:sha1"))
	require.NoError(t, err)
	if len(formats) > 0 {
		require.NoError(t, s.ensureScope(l.entry.key))
		maintenanceGit(t, g, "", "init", "-q", "--bare", "--object-format=sha1", "--ref-format="+formats[0], l.Dir)
	}
	work := filepath.Join(t.TempDir(), "work")
	maintenanceGit(t, g, "", "init", "-q", "--object-format=sha1", "--initial-branch=main", work)
	return s, l, work
}

// populateScope commits n revisions in work and fetches each into the
// scope through the lease, which lands one pack per revision. The content
// names work: a second repository committing in the same second would
// otherwise repeat the first one's commits, object for object.
func populateScope(t *testing.T, g *nativegit.Runner, l *Lease, work string, n int) []string {
	t.Helper()
	var roots []string
	for i := 0; i < n; i++ {
		require.NoError(t, os.WriteFile(filepath.Join(work, "data"), []byte(fmt.Sprintf("revision %d of %s\n", i, work)), 0600))
		maintenanceGit(t, g, work, "add", "data")
		maintenanceGit(t, g, work, "commit", "-q", "-m", fmt.Sprintf("revision %d", i))
		root := maintenanceGit(t, g, work, "rev-parse", "HEAD")
		hit, err := l.Ensure(context.Background(), (&url.URL{Scheme: "file", Path: work}).String(), nil, []string{root})
		require.NoError(t, err)
		require.False(t, hit)
		roots = append(roots, root)
	}
	return roots
}

func TestGeometricRepackPreservesEveryCachedRoot(t *testing.T) {
	s, l, roots := populatedLease(t, 4)
	defer l.Release()
	before := packCount(l.Dir)
	changed, err := l.Repack(context.Background())
	require.NoError(t, err)
	require.True(t, changed)
	require.Less(t, packCount(l.Dir), before)
	for _, root := range roots {
		require.True(t, l.complete(context.Background(), []string{root}, false))
	}
	maintenanceGit(t, s.Git, l.Dir, "fsck", "--connectivity-only", "--no-dangling")
	require.Zero(t, s.Stats().ReservedBytes)
}

func TestRepackBudgetFailureLeavesOriginalPacksReadable(t *testing.T) {
	s, l, roots := populatedLease(t, 4)
	defer l.Release()
	before, err := os.ReadDir(filepath.Join(l.Dir, "objects", "pack"))
	require.NoError(t, err)
	s.maxBytes.Store(l.entry.size + 1)
	changed, err := l.Repack(context.Background())
	require.ErrorIs(t, err, ErrCapacity)
	require.False(t, changed)
	after, err := os.ReadDir(filepath.Join(l.Dir, "objects", "pack"))
	require.NoError(t, err)
	var oldNames, newNames []string
	for _, file := range before {
		oldNames = append(oldNames, file.Name())
	}
	for _, file := range after {
		newNames = append(newNames, file.Name())
	}
	require.Equal(t, oldNames, newNames)
	require.True(t, l.complete(context.Background(), roots, false))
	require.Zero(t, s.Stats().ReservedBytes)
	files, err := os.ReadDir(s.Tmp)
	require.NoError(t, err)
	require.Empty(t, files)
}

func TestBackgroundRepackWaitsForQueuedRepositoryLease(t *testing.T) {
	s, l, roots := populatedLease(t, 4)
	before := packCount(l.Dir)
	acquired := make(chan *Lease, 1)
	go func() {
		next, err := s.Acquire(context.Background(), l.entry.key)
		if err == nil {
			acquired <- next
		}
	}()
	require.Eventually(t, func() bool { s.mu.Lock(); defer s.mu.Unlock(); return l.entry.users == 2 }, time.Second, 5*time.Millisecond)
	l.Release()
	var next *Lease
	select {
	case next = <-acquired:
	case <-time.After(time.Second):
		require.FailNow(t, "queued lease did not acquire")
	}
	require.Zero(t, s.Stats().Repacks)
	require.Equal(t, before, packCount(next.Dir))
	next.Release()
	require.Eventually(t, func() bool { return s.Stats().Repacks > 0 }, 10*time.Second, 10*time.Millisecond)
	lease, err := s.Acquire(context.Background(), s.Key("origin/repository.git:sha1"))
	require.NoError(t, err)
	defer lease.Release()
	require.Less(t, packCount(lease.Dir), before)
	require.True(t, lease.complete(context.Background(), roots, false))
	// The fixture's ten hydrations, and the repack that ran to its end,
	// are in the duration histograms.
	require.EqualValues(t, 10, s.Hydration().Count())
	var repacked int64
	for _, ran := range s.Maintenance().Series() {
		if ran.Values[0] == "repack" {
			repacked = ran.Histogram.Count()
		}
	}
	require.GreaterOrEqual(t, repacked, int64(1), "the repack that ran to its end is not in the maintenance histogram")
}

// A request that preempts maintenance stops its completeness walk. The
// repack reports that as a cancellation — logged at DEBUG, counted for
// nothing — not as an incomplete repository, which would be a warning.
func TestPreemptedCompletenessWalkIsACancellation(t *testing.T) {
	s := testStore(t, 1<<20)
	g, err := nativegit.New("git", 1)
	require.NoError(t, err)
	s.Git = g
	l := testLease(t, s, "a")
	defer l.Release()
	_, err = l.rewrite(&stoppedWhenWatched{Context: context.Background(), stopped: make(chan struct{})}, false, time.Now())
	require.ErrorIs(t, err, context.Canceled)
}

// stoppedWhenWatched cancels itself the first time the Git runner waits on
// it, as a waiting request stops the walk of a maintenance run.
type stoppedWhenWatched struct {
	context.Context
	stopped chan struct{}
	once    sync.Once
}

func (c *stoppedWhenWatched) Done() <-chan struct{} {
	c.once.Do(func() { close(c.stopped) })
	return c.stopped
}

func (c *stoppedWhenWatched) Err() error {
	select {
	case <-c.stopped:
		return context.Canceled
	default:
		return nil
	}
}

func TestOlderQueuedSnapshotDoesNotRegressSynchronizedRefs(t *testing.T) {
	s, l, roots := populatedLease(t, 32)
	defer l.Release()
	observed := time.Now()
	newer := protocol.Snapshot{ObservedAt: observed, Refs: []protocol.Ref{{Name: "HEAD", OID: roots[len(roots)-1], Symref: "refs/heads/main"}, {Name: "refs/heads/main", OID: roots[len(roots)-1]}}}
	require.NoError(t, l.SyncRefs(context.Background(), newer))
	older := protocol.Snapshot{ObservedAt: observed.Add(-time.Second), Refs: []protocol.Ref{{Name: "refs/heads/removed", OID: roots[0]}}}
	require.NoError(t, l.SyncRefs(context.Background(), older))
	require.Equal(t, roots[len(roots)-1], maintenanceGit(t, s.Git, l.Dir, "rev-parse", "refs/cache/upstream/heads/main"))
	_, err := s.Git.Output(context.Background(), l.Dir, "", "show-ref", "--verify", "refs/cache/upstream/heads/removed")
	require.Error(t, err)
}
