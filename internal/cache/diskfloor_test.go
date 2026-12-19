package cache

import (
	"context"
	"log/slog"
	"math"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gitlab.com/banyan-vcs/git-cdn/internal/nativegit"
	"gitlab.com/banyan-vcs/git-cdn/internal/protocol"
)

// Below its floor the volume takes no hydration: nothing is fetched, the
// scope backs nothing off, and the fetch that follows once the floor is
// lifted is an ordinary one.
func TestHydrationStopsBelowTheDiskFloor(t *testing.T) {
	setup := reconcileFixture(t)
	setup.store.SetMinFreeDiskBytes(math.MaxInt64)
	ctx := context.Background()
	l, err := setup.store.Acquire(ctx, setup.key)
	require.NoError(t, err)
	_, err = l.Ensure(ctx, setup.origin, nil, []string{setup.second})
	require.ErrorIs(t, err, ErrDiskLow)
	l.Release()
	require.False(t, setup.store.hydrationBlocked(setup.key), "the floor backed the scope off")
	files, err := os.ReadDir(setup.store.Tmp)
	require.NoError(t, err)
	require.Empty(t, files, "a refused hydration left staging behind")

	setup.store.SetMinFreeDiskBytes(0)
	l, err = setup.store.Acquire(ctx, setup.key)
	require.NoError(t, err)
	defer l.Release()
	hit, err := l.Ensure(ctx, setup.origin, nil, []string{setup.second})
	require.NoError(t, err)
	require.False(t, hit, "the fetch the floor refused was not run afterwards")
}

// A fetch already running when the volume reaches its floor stops at the
// next growth sample, and one that wrote its fill between two samples is
// judged at exit: the staging goes, the scope backs nothing off, and the
// fetch runs once the floor is lifted.
func TestHydrationInFlightStopsAtTheDiskFloor(t *testing.T) {
	setup := reconcileFixture(t)
	ctx := context.Background()
	l, err := setup.store.Acquire(ctx, setup.key)
	require.NoError(t, err)
	defer l.Release()
	entered, stopped := make(chan struct{}), make(chan error, 1)
	go func() {
		// A fetch that runs until the service stops it.
		_, err := l.EnsureWith(ctx, []string{setup.second}, func(ctx context.Context, _ string, _ []string) error {
			close(entered)
			<-ctx.Done()
			return ctx.Err()
		})
		stopped <- err
	}()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the fetch did not start")
	}
	setup.store.SetMinFreeDiskBytes(math.MaxInt64)
	select {
	case err := <-stopped:
		require.ErrorIs(t, err, ErrDiskLow)
	case <-time.After(10 * time.Second):
		t.Fatal("the fetch went on below the disk floor")
	}
	// One that ends between two samples finds the floor at exit.
	_, err = l.EnsureWith(ctx, []string{setup.second}, func(context.Context, string, []string) error { return nil })
	require.ErrorIs(t, err, ErrDiskLow)
	require.False(t, setup.store.hydrationBlocked(setup.key), "the floor backed the scope off")
	files, err := os.ReadDir(setup.store.Tmp)
	require.NoError(t, err)
	require.Empty(t, files, "a stopped hydration left staging behind")

	setup.store.SetMinFreeDiskBytes(0)
	hit, err := l.Ensure(ctx, setup.origin, nil, []string{setup.second})
	require.NoError(t, err)
	require.False(t, hit, "the fetch the floor stopped was not run afterwards")
}

// A stored response is new bytes on the volume, so below the floor none is
// stored and the directory stays as it was.
func TestStoredPacksStopBelowTheDiskFloor(t *testing.T) {
	s := testStore(t, 1<<20)
	s.SetPackCacheBytes(1 << 20)
	l := testLease(t, s, "floor")
	defer l.Release()
	require.True(t, storeForSnapshot(t, l, keyedKey(1), "kept", protocol.Snapshot{}))
	s.SetMinFreeDiskBytes(math.MaxInt64)
	before := chargedBytes(s)
	require.False(t, storeForSnapshot(t, l, keyedKey(2), "refused", protocol.Snapshot{}))
	require.Equal(t, before, chargedBytes(s))
	files, err := os.ReadDir(l.packDir())
	require.NoError(t, err)
	require.Len(t, files, 1, "an entry was stored below the disk floor")

	s.SetMinFreeDiskBytes(0)
	require.True(t, storeForSnapshot(t, l, keyedKey(2), "refused", protocol.Snapshot{}))
}

// Maintenance rewrites need room for a second copy of their objects, so a
// volume at its floor runs nothing; the queued work runs once space is
// back.
func TestMaintenanceStopsBelowTheDiskFloor(t *testing.T) {
	s, l, _ := populatedLease(t, 4)
	dir, key := l.Dir, l.entry.key
	before := packCount(dir)
	s.SetMinFreeDiskBytes(math.MaxInt64)
	l.Release()
	// The queue is served within moments, and the scan would find nothing
	// to requeue: give it every chance to run.
	time.Sleep(300 * time.Millisecond)
	require.Equal(t, before, packCount(dir), "a repack ran below the disk floor")
	require.Zero(t, s.Stats().Repacks)
	require.Zero(t, s.Stats().RepackSkipped)

	s.SetMinFreeDiskBytes(0)
	l, err := s.Acquire(context.Background(), key)
	require.NoError(t, err)
	l.Release()
	require.Eventually(t, func() bool { return packCount(dir) < before }, 10*time.Second, 20*time.Millisecond, "the repack did not run once the floor was lifted")
}

// The state is sampled on each check, and a transition is logged by the
// check that finds it — once, however many checks follow.
func TestDiskFloorTransitionsAreLoggedOnce(t *testing.T) {
	var output cacheLogBuffer
	g, err := nativegit.New("git", 1, nativegit.WithLogger(slog.New(slog.NewJSONHandler(&output, nil))))
	require.NoError(t, err)
	s, err := Open(t.TempDir(), g, 1<<20)
	require.NoError(t, err)
	defer s.Close()
	counted := func(message string) int {
		count := 0
		for _, event := range output.events(t) {
			if event["msg"] == message {
				count++
			}
		}
		return count
	}

	require.False(t, s.diskLow(), "a store without a floor judged the volume low")
	require.Zero(t, counted("cache disk below floor"))
	s.SetMinFreeDiskBytes(math.MaxInt64)
	require.True(t, s.diskLow())
	require.True(t, s.diskLow())
	require.Equal(t, 1, counted("cache disk below floor"))
	require.Zero(t, counted("cache disk above floor"))
	// One byte of free space is always there: the volume is above this floor.
	s.SetMinFreeDiskBytes(1)
	require.False(t, s.diskLow())
	require.False(t, s.diskLow())
	require.Equal(t, 1, counted("cache disk above floor"))
	require.Equal(t, 1, counted("cache disk below floor"))

	// Taking the floor away while the volume is low ends the state the
	// same way, and a floor set again finds and reports it afresh.
	s.SetMinFreeDiskBytes(math.MaxInt64)
	require.True(t, s.diskLow())
	require.Equal(t, 2, counted("cache disk below floor"))
	s.SetMinFreeDiskBytes(0)
	require.False(t, s.diskLow())
	require.False(t, s.diskLow())
	require.Equal(t, 2, counted("cache disk above floor"))
}
