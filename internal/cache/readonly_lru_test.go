package cache

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestReplaceFileOverwritesReadOnlyTarget(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "pack-test.pack")
	source := filepath.Join(dir, "pack-test.pack.new")
	require.NoError(t, os.WriteFile(target, []byte("old"), 0444))
	require.NoError(t, os.WriteFile(source, []byte("new"), 0600))

	require.NoError(t, replaceFile(source, target))
	got, err := os.ReadFile(target)
	require.NoError(t, err)
	require.Equal(t, []byte("new"), got)
}

func TestMaintenanceReleasePreservesAccessTime(t *testing.T) {
	store, err := Open(t.TempDir(), nil, 1<<20)
	require.NoError(t, err)
	t.Cleanup(func() { store.Close() })

	scope := strings.Repeat("a", 64)
	lease, err := store.Acquire(context.Background(), scope)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(lease.Dir, 0700))
	require.NoError(t, os.WriteFile(filepath.Join(lease.Dir, "dummy"), []byte("x"), 0600))
	lease.Release()

	stale := time.Now().Add(-48 * time.Hour).Truncate(time.Second)
	store.mu.Lock()
	entry := store.entries[scope]
	entry.accessed = stale
	entry.users++
	entry.writer = true
	store.mu.Unlock()

	maint := &Lease{Dir: filepath.Join(store.Root, "repos", scope, "repo.git"), store: store, entry: entry, gated: true}
	maint.release(false)

	store.mu.Lock()
	after := entry.accessed
	store.mu.Unlock()
	require.Equal(t, stale, after)
}
