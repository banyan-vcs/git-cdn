package cache

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// holdStep pauses the next staged maintenance step once it reaches point,
// stageHold or installHold. It returns the channel that closes when the step
// is there and the function that lets it go on. The step is let go, and the
// store closed, before the test ends.
func holdStep(t *testing.T, s *Store, point *func()) (<-chan struct{}, func()) {
	t.Helper()
	entered, release := make(chan struct{}), make(chan struct{})
	var once, letGo sync.Once
	*point = func() {
		once.Do(func() {
			close(entered)
			<-release
		})
	}
	t.Cleanup(func() {
		letGo.Do(func() { close(release) })
		require.NoError(t, s.Close())
		*point = nil
	})
	return entered, func() { letGo.Do(func() { close(release) }) }
}

func awaitStep(t *testing.T, entered <-chan struct{}) {
	t.Helper()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the maintenance step never reached the hold")
	}
}

func awaitLease(t *testing.T, acquired <-chan *Lease) *Lease {
	t.Helper()
	select {
	case lease := <-acquired:
		return lease
	case <-time.After(10 * time.Second):
		t.Fatal("the request never acquired its lease")
		return nil
	}
}

func queued(store *Store, key string, shared bool) <-chan *Lease {
	acquired := make(chan *Lease, 1)
	go func() {
		var lease *Lease
		var err error
		if shared {
			lease, err = store.AcquireShared(context.Background(), key)
		} else {
			lease, err = store.Acquire(context.Background(), key)
		}
		if err == nil {
			acquired <- lease
		}
	}()
	return acquired
}

func leaseArrived(acquired <-chan *Lease) func() bool {
	return func() bool {
		select {
		case <-acquired:
			return true
		default:
			return false
		}
	}
}

// commitRoot adds a commit to work and hydrates it into the scope, as a
// request does, and returns its OID.
func commitRoot(t *testing.T, s *Store, l *Lease, work, origin string, revision int) string {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(work, "data"), []byte(fmt.Sprintf("revision %d\n", revision)), 0600))
	maintenanceGit(t, s.Git, work, "add", "data")
	maintenanceGit(t, s.Git, work, "commit", "-q", "-m", fmt.Sprintf("revision %d", revision))
	root := maintenanceGit(t, s.Git, work, "rev-parse", "HEAD")
	hit, err := l.Ensure(context.Background(), origin, nil, []string{root})
	require.NoError(t, err)
	require.False(t, hit)
	return root
}

// A staged step holds the gate to stage and to install only. While Git works
// in the staging copy a request is served at once, and the pack its
// hydration lands stays beside what the repack installs.
func TestStagedRepackServesARequestAndKeepsItsPack(t *testing.T) {
	s, l, work, roots := hydratedScope(t, 4)
	origin := (&url.URL{Scheme: "file", Path: work}).String()
	entered, letGo := holdStep(t, s, &stageHold)
	l.Release()
	awaitStep(t, entered)
	next, err := s.Acquire(context.Background(), l.entry.key)
	require.NoError(t, err)
	root := commitRoot(t, s, next, work, origin, 10)
	next.Release()
	letGo()
	require.Eventually(t, func() bool { return s.Stats().Repacks == 1 }, 10*time.Second, 10*time.Millisecond)
	stats := s.Stats()
	require.Zero(t, stats.RepackFailed)
	lease, err := s.Acquire(context.Background(), l.entry.key)
	require.NoError(t, err)
	defer lease.Release()
	require.Equal(t, 2, packCount(lease.Dir), "the merged packs and the one hydrated meanwhile")
	require.True(t, lease.complete(context.Background(), append(roots, root), false))
	maintenanceGit(t, s.Git, lease.Dir, "fsck", "--connectivity-only", "--no-dangling")
}

// A request that queues behind the install waits for it: an install is not
// something a request cancels.
func TestStagedInstallIsNotPreempted(t *testing.T) {
	s, l, roots := populatedLease(t, 4)
	entered, letGo := holdStep(t, s, &installHold)
	l.Release()
	awaitStep(t, entered)
	s.mu.Lock()
	cancel := l.entry.cancelMaint
	s.mu.Unlock()
	require.Nil(t, cancel, "the install is registered for preemption")
	acquired := queued(s, l.entry.key, false)
	require.Never(t, leaseArrived(acquired), 200*time.Millisecond, 10*time.Millisecond, "a request went through the install")
	letGo()
	next := awaitLease(t, acquired)
	require.Eventually(t, func() bool { return s.Stats().Repacks == 1 }, 10*time.Second, 10*time.Millisecond)
	require.Equal(t, 1, packCount(next.Dir))
	require.True(t, next.complete(context.Background(), roots, false))
	next.Release()
}

// A collection leaves out what is unreachable from the refs it staged with.
// A hydration after that may have made some of it reachable, so that attempt
// installs nothing, counts for nothing and is retried; the objects it would
// have expired are still there.
func TestStagedCollectionInstallsNothingAfterAWriter(t *testing.T) {
	s, l, work, _ := hydratedScope(t, 32)
	origin := (&url.URL{Scheme: "file", Path: work}).String()
	old := orphanBlob(t, l, "expired garbage", time.Now().Add(-30*24*time.Hour))
	before, err := readGCTime(l.Dir, time.Time{})
	require.NoError(t, err)
	backoff := maintenanceFailureBackoff
	maintenanceFailureBackoff = 20 * time.Millisecond
	t.Cleanup(func() { maintenanceFailureBackoff = backoff })
	s.mu.Lock()
	l.entry.lastGC = time.Now().Add(-2 * s.repack.GCInterval)
	key, entry := l.entry.key, l.entry
	s.mu.Unlock()
	entered, letGo := holdStep(t, s, &stageHold)
	l.Release()
	awaitStep(t, entered)
	next, err := s.Acquire(context.Background(), key)
	require.NoError(t, err)
	commitRoot(t, s, next, work, origin, 10)
	next.Release()
	letGo()
	require.Eventually(t, func() bool { return s.Stats().GCSkipped == 1 }, 10*time.Second, 10*time.Millisecond)
	stats := s.Stats()
	require.Zero(t, stats.GCs)
	require.Zero(t, stats.GCFailed)
	lease, err := s.Acquire(context.Background(), key)
	require.NoError(t, err)
	requireObject(t, lease, old, true)
	last, err := readGCTime(lease.Dir, time.Time{})
	require.NoError(t, err)
	require.Equal(t, before, last, "the skipped collection stamped the scope")
	lease.Release()
	// The next attempt finds the scope as it staged it and collects.
	require.Eventually(t, func() bool {
		s.mu.Lock()
		s.queueRepackLocked(entry, true)
		s.mu.Unlock()
		return s.Stats().GCs == 1
	}, 10*time.Second, 20*time.Millisecond)
	lease, err = s.Acquire(context.Background(), key)
	require.NoError(t, err)
	defer lease.Release()
	requireObject(t, lease, old, false)
}

// Readers change nothing in a scope, so a collection installs after them.
// The install waits for the gate as a writer, and a reader that arrives
// behind it waits in turn.
func TestStagedCollectionInstallsAfterReaders(t *testing.T) {
	s, l, _, _ := hydratedScope(t, 32)
	old := orphanBlob(t, l, "expired garbage", time.Now().Add(-30*24*time.Hour))
	s.mu.Lock()
	l.entry.lastGC = time.Now().Add(-2 * s.repack.GCInterval)
	key, entry := l.entry.key, l.entry
	s.mu.Unlock()
	entered, letGo := holdStep(t, s, &stageHold)
	l.Release()
	awaitStep(t, entered)
	reader, err := s.AcquireShared(context.Background(), key)
	require.NoError(t, err)
	letGo()
	require.Eventually(t, func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return entry.writers == 1
	}, 10*time.Second, 5*time.Millisecond, "the install did not wait for the gate")
	behind := queued(s, key, true)
	require.Never(t, leaseArrived(behind), 200*time.Millisecond, 10*time.Millisecond, "a reader went ahead of the waiting install")
	require.Zero(t, s.Stats().GCs)
	reader.Release()
	next := awaitLease(t, behind)
	require.Eventually(t, func() bool { return s.Stats().GCs == 1 }, 10*time.Second, 10*time.Millisecond)
	next.Release()
	lease, err := s.Acquire(context.Background(), key)
	require.NoError(t, err)
	defer lease.Release()
	requireObject(t, lease, old, false)
}

// Shutdown while a step is staged discards it: nothing is installed, the
// staging copy goes, and the scope is as it was.
func TestCloseDiscardsAStagedStep(t *testing.T) {
	s, l, roots := populatedLease(t, 4)
	entered, letGo := holdStep(t, s, &stageHold)
	l.Release()
	awaitStep(t, entered)
	closed := make(chan error, 1)
	go func() { closed <- s.Close() }()
	letGo()
	select {
	case err := <-closed:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("Close did not return")
	}
	require.Zero(t, s.Stats().Repacks)
	require.Equal(t, 10, packCount(l.Dir))
	require.True(t, l.complete(context.Background(), roots, false))
	files, err := os.ReadDir(s.Tmp)
	require.NoError(t, err)
	require.Empty(t, files, "the staging copy was left behind")
}

// The bitmap step is staged the same way: its Git work runs with the gate
// open.
func TestStagedBitmapStepServesRequests(t *testing.T) {
	s, l, _ := compactLease(t)
	key, entry := l.entry.key, l.entry
	entered, letGo := holdStep(t, s, &stageHold)
	l.Release()
	s.mu.Lock()
	s.queueRepackLocked(entry, true)
	s.mu.Unlock()
	awaitStep(t, entered)
	next, err := s.Acquire(context.Background(), key)
	require.NoError(t, err)
	next.Release()
	letGo()
	require.Eventually(t, func() bool { return s.Stats().Bitmaps == 1 }, 10*time.Second, 10*time.Millisecond)
	require.Zero(t, s.Stats().BitmapFailed)
	lease, err := s.Acquire(context.Background(), key)
	require.NoError(t, err)
	defer lease.Release()
	require.Len(t, indexFiles(t, lease), 2)
}
