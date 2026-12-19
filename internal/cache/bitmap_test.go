package cache

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// compactLease returns a lease on a scope of one pack: the populated scope
// after a geometric repack, the state a first hydration leaves on a small
// scale.
func compactLease(t *testing.T) (*Store, *Lease, []string) {
	t.Helper()
	s, l, roots := populatedLease(t, 4)
	changed, err := l.Repack(context.Background())
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, 1, packCount(l.Dir))
	return s, l, roots
}

func indexFiles(t *testing.T, l *Lease) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(l.Dir, "objects", "pack", "multi-pack-index*"))
	require.NoError(t, err)
	return files
}

func packBitmaps(t *testing.T, l *Lease) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(l.Dir, "objects", "pack", "pack-*.bitmap"))
	require.NoError(t, err)
	return files
}

// copiedObjects answers one clone-shaped request for the roots through a
// view of the scope, built the way the node builds it, and reports how many
// objects pack-objects copied instead of encoding. Its trace names them.
func copiedObjects(t *testing.T, s *Store, l *Lease, roots []string) int {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	dir := t.TempDir()
	view := filepath.Join(dir, "view")
	require.NoError(t, s.Git.Run(ctx, "", nil, io.Discard, nil, "init", "-q", "--bare", "--ref-format=reftable", view))
	require.NoError(t, os.WriteFile(filepath.Join(view, "objects", "info", "alternates"), []byte(filepath.Join(l.Dir, "objects")+"\n"), 0600))
	var updates strings.Builder
	for i, root := range roots {
		fmt.Fprintf(&updates, "update refs/heads/branch%d %s\n", i, root)
	}
	require.NoError(t, s.Git.Run(ctx, view, strings.NewReader(updates.String()), io.Discard, nil, "update-ref", "--stdin"))
	var request bytes.Buffer
	line := func(text string) { fmt.Fprintf(&request, "%04x%s", len(text)+4, text) }
	line("command=fetch")
	request.WriteString("0001")
	line("thin-pack")
	line("ofs-delta")
	for _, root := range roots {
		line("want " + root)
	}
	line("done")
	request.WriteString("0000")
	trace := filepath.Join(dir, "trace")
	require.NoError(t, s.Git.Run(ctx, view, &request, io.Discard, map[string]string{"GIT_PROTOCOL": "version=2", "GIT_TRACE2_EVENT": trace},
		"-c", "uploadpack.allowFilter=true", "upload-pack", "--stateless-rpc", view))
	data, err := os.ReadFile(trace)
	require.NoError(t, err)
	// Git writes its event trace as JSON; older versions used a line format.
	reused := regexp.MustCompile(`"key":"pack-reused","value":"(\d+)"|"pack-reused" (\d+)`)
	matches := reused.FindAllStringSubmatch(string(data), -1)
	require.NotEmpty(t, matches, "pack-objects reported no reuse")
	last := matches[len(matches)-1]
	count, err := strconv.Atoi(last[1] + last[2])
	require.NoError(t, err)
	return count
}

// The step gives a scope a reachability bitmap and rewrites nothing: the
// packs stay as they were, the scope's bytes grow by what the index and the
// bitmap weigh, and a second call has nothing to do.
func TestBitmapStepIndexesAScopeWithoutRewritingIt(t *testing.T) {
	s, l, _ := compactLease(t)
	defer l.Release()
	before := s.Stats().Bytes
	changed, err := l.WriteBitmap(context.Background())
	require.NoError(t, err)
	require.True(t, changed)
	require.Len(t, indexFiles(t, l), 2, "an index and its bitmap")
	require.Empty(t, packBitmaps(t, l), "the index's bitmap is not one beside a pack")
	require.Equal(t, 1, packCount(l.Dir))
	measured, err := measureScope(filepath.Dir(l.Dir))
	require.NoError(t, err)
	require.True(t, measured.bitmap)
	require.Greater(t, s.Stats().Bytes, before)
	require.Zero(t, s.Stats().ReservedBytes)
	changed, err = l.WriteBitmap(context.Background())
	require.NoError(t, err)
	require.False(t, changed, "a scope that holds a bitmap is left alone")
	require.Len(t, indexFiles(t, l), 2)
}

// The bitmap is what upload-pack uses through a request view: a clone-shaped
// request copies the stored objects instead of encoding them again.
func TestBitmapStepLetsAViewCopyStoredObjects(t *testing.T) {
	s, l, roots := compactLease(t)
	defer l.Release()
	require.Zero(t, copiedObjects(t, s, l, roots))
	changed, err := l.WriteBitmap(context.Background())
	require.NoError(t, err)
	require.True(t, changed)
	require.Positive(t, copiedObjects(t, s, l, roots))
}

// An index over many small packs makes the objects in them expensive to
// serve, so the step leaves such a scope to its collection and takes the
// scope once a geometric repack has merged the packs.
func TestBitmapStepLeavesAScopeOfManyPacksAlone(t *testing.T) {
	_, l, _ := populatedLease(t, 4)
	defer l.Release()
	changed, err := l.WriteBitmap(context.Background())
	require.NoError(t, err)
	require.False(t, changed)
	require.Empty(t, indexFiles(t, l))
	changed, err = l.Repack(context.Background())
	require.NoError(t, err)
	require.True(t, changed)
	changed, err = l.WriteBitmap(context.Background())
	require.NoError(t, err)
	require.True(t, changed)
	require.Len(t, indexFiles(t, l), 2)
}

// The index and its bitmap are new bytes on the volume: without room for
// them nothing is written and nothing is charged.
func TestBitmapStepNeedsRoomForItsIndex(t *testing.T) {
	s, l, _ := compactLease(t)
	defer l.Release()
	s.maxBytes.Store(l.entry.size + 1)
	changed, err := l.WriteBitmap(context.Background())
	require.ErrorIs(t, err, ErrCapacity)
	require.False(t, changed)
	require.Empty(t, indexFiles(t, l))
	require.Zero(t, s.Stats().ReservedBytes)
}

// A collection replaces the index and its bitmap with a bitmap beside the
// pack it repacks into.
func TestCollectionReplacesTheIndexWithAPackBitmap(t *testing.T) {
	s, l, roots := compactLease(t)
	defer l.Release()
	changed, err := l.WriteBitmap(context.Background())
	require.NoError(t, err)
	require.True(t, changed)
	changed, err = l.Collect(context.Background())
	require.NoError(t, err)
	require.True(t, changed)
	require.Empty(t, indexFiles(t, l))
	require.Len(t, packBitmaps(t, l), 1)
	require.Positive(t, copiedObjects(t, s, l, roots))
	require.True(t, l.complete(context.Background(), roots, false))
	require.Zero(t, s.Stats().ReservedBytes)
}

// A geometric repack goes ahead of the bitmap step when it has work, since
// it drops the index; once the scope is idle the step has run for what the
// repack left, and the scope is not queued for another.
func TestBitmapStepRunsOnceTheScopeIsIdle(t *testing.T) {
	s, l, _ := populatedLease(t, 4)
	key := l.entry.key
	l.Release()
	require.Eventually(t, func() bool { return s.Stats().Bitmaps == 1 }, 10*time.Second, 10*time.Millisecond)
	lease, err := s.Acquire(context.Background(), key)
	require.NoError(t, err)
	defer lease.Release()
	require.Equal(t, 1, packCount(lease.Dir), "the geometric repack ran first")
	require.Len(t, indexFiles(t, lease), 2)
	s.mu.Lock()
	due := s.bitmapDueLocked(lease.entry, time.Now())
	s.mu.Unlock()
	require.False(t, due, "a scope that holds a bitmap is not queued for another")
}

// A scope of many packs below the repack threshold is left to its
// collection: neither step is queued for it, scan or not.
func TestAScopeOfManyPacksIsLeftToItsCollection(t *testing.T) {
	s, l, _ := populatedLease(t, 32)
	key := l.entry.key
	entry := l.entry
	l.Release()
	s.mu.Lock()
	s.queueRepackLocked(entry, true)
	s.mu.Unlock()
	require.Never(t, func() bool {
		stats := s.Stats()
		return stats.Bitmaps > 0 || stats.BitmapFailed > 0 || stats.BitmapSkipped > 0
	}, 500*time.Millisecond, 20*time.Millisecond)
	lease, err := s.Acquire(context.Background(), key)
	require.NoError(t, err)
	defer lease.Release()
	require.Empty(t, indexFiles(t, lease))
	require.Equal(t, 10, packCount(lease.Dir))
}

// A release does not queue the bitmap step, only a scan does: a request
// arriving mid-step cancels it, and a repository with steady traffic would
// restart the step in every gap between two requests.
func TestOnlyAScanQueuesTheBitmapStep(t *testing.T) {
	s, l, _ := compactLease(t)
	key := l.entry.key
	entry := l.entry
	l.Release()
	require.Never(t, func() bool { return s.Stats().Bitmaps > 0 }, 300*time.Millisecond, 20*time.Millisecond)
	s.mu.Lock()
	s.queueRepackLocked(entry, true)
	s.mu.Unlock()
	require.Eventually(t, func() bool { return s.Stats().Bitmaps == 1 }, 10*time.Second, 10*time.Millisecond)
	lease, err := s.Acquire(context.Background(), key)
	require.NoError(t, err)
	defer lease.Release()
	require.Len(t, indexFiles(t, lease), 2)
}

// A step the volume has no room for counts as one attempt and backs off,
// like a failed repack.
func TestABitmapWithoutRoomBacksOff(t *testing.T) {
	s, l, _ := compactLease(t)
	entry := l.entry
	s.maxBytes.Store(entry.size + 1)
	l.Release()
	s.mu.Lock()
	s.queueRepackLocked(entry, true)
	s.mu.Unlock()
	require.Eventually(t, func() bool {
		stats := s.Stats()
		return stats.BitmapFailed+stats.BitmapSkipped > 0
	}, 10*time.Second, 10*time.Millisecond)
	s.mu.Lock()
	due := s.bitmapDueLocked(entry, time.Now())
	s.mu.Unlock()
	require.False(t, due, "the scope was not backed off")
	require.Zero(t, s.Stats().ReservedBytes)
}
