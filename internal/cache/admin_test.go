package cache

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// The admin scopes view lists what the store actually holds, keyed by
// scope hash with the site a repository was last served for.
func TestScopesSnapshotListsServedRepositories(t *testing.T) {
	s := testStore(t, 1<<30)
	s.SetPackCacheBytes(1 << 20)
	require.Empty(t, s.Scopes(), "a fresh store listed scopes")

	l := testLease(t, s, "repo one")
	key := l.entry.key
	storeKeyedPack(t, l, 1, "stored response body")
	l.Release()

	scopes := s.Scopes()
	require.Len(t, scopes, 1)
	require.Equal(t, key, scopes[0].Scope)
	require.Equal(t, UnknownSite, scopes[0].Site, "an unserved scope reported a site")
	require.Positive(t, scopes[0].Bytes)
	require.False(t, scopes[0].LastAccess.IsZero())

	s.Served(key, "gitlab")
	scopes = s.Scopes()
	require.Len(t, scopes, 1)
	require.Equal(t, "gitlab", scopes[0].Site)
	require.Positive(t, scopes[0].Requests, "a served scope counted no requests")
}

// Shrinking the budget at runtime evicts immediately, so a reload observes
// the new ceiling without waiting for the next hydration to make room. The
// evicted directories are then deleted without a further request.
func TestSetMaxBytesShrinksEvictImmediately(t *testing.T) {
	s := testStore(t, 1<<30)
	s.SetPackCacheBytes(1 << 20)
	for _, name := range []string{"first", "second", "third"} {
		l := testLease(t, s, name)
		storeKeyedPack(t, l, 1, "response body for "+name)
		l.Release()
	}
	require.Equal(t, 3, s.Stats().Entries)

	require.NoError(t, s.SetMaxBytes(1))
	require.EqualValues(t, 1, s.Stats().MaxBytes)
	require.Zero(t, s.Stats().Entries, "a shrunk budget kept scopes resident")
	require.Empty(t, s.Scopes())
	require.Eventually(t, func() bool {
		pending, _ := filepath.Glob(filepath.Join(s.Tmp, "evicted-*"))
		return len(pending) == 0
	}, 10*time.Second, 20*time.Millisecond, "evicted directories stayed on disk on an idle store")

	require.EqualError(t, s.SetMaxBytes(0), "cache byte limit must be positive")
	require.EqualValues(t, 1, s.Stats().MaxBytes, "a rejected shrink changed the budget")
}

// A scope in use cannot be evicted. When the scopes in use alone exceed the
// new ceiling, the change is refused whole: the ceiling stays and the idle
// scopes stay.
func TestSetMaxBytesRefusesWhenScopesInUseExceedIt(t *testing.T) {
	s := testStore(t, 1<<30)
	s.SetPackCacheBytes(1 << 20)
	busy := testLease(t, s, "busy")
	storeKeyedPack(t, busy, 1, "response body for busy")
	for _, name := range []string{"first", "second"} {
		l := testLease(t, s, name)
		storeKeyedPack(t, l, 2, "response body for "+name)
		l.Release()
	}
	require.Equal(t, 3, s.Stats().Entries)
	t.Cleanup(func() { busy.Release() })

	require.ErrorIs(t, s.SetMaxBytes(1), ErrCapacity)
	require.EqualValues(t, 1<<30, s.Stats().MaxBytes, "a refused shrink changed the budget")
	require.Equal(t, 3, s.Stats().Entries, "a refused shrink evicted idle scopes")
}

// A bounded stage samples the ceiling on a timer, outside the store lock: a
// reload that has already admitted the scope in use still reaches the stage,
// which is cut on its next tick once it exceeds the new ceiling.
func TestReloadReachesAStageAlreadyRunning(t *testing.T) {
	s := testStore(t, 1<<30)
	l := testLease(t, s, "staged")
	t.Cleanup(l.Release)
	stage := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(stage, "pack"), []byte("staged bytes"), 0600))

	started, done := make(chan struct{}), make(chan error, 1)
	go func() {
		done <- l.runBounded(context.Background(), stage, func(ctx context.Context) error {
			close(started)
			<-ctx.Done()
			return context.Cause(ctx)
		})
	}()
	<-started
	require.NoError(t, s.SetMaxBytes(4))
	select {
	case err := <-done:
		require.ErrorIs(t, err, ErrCapacity)
	case <-time.After(5 * time.Second):
		t.Fatal("a stage above the reloaded ceiling kept running")
	}
}
