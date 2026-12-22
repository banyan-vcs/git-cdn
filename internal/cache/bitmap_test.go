package cache

import (
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"gitlab.com/banyan-vcs/git-cdn/internal/nativegit"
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

// commitBulk adds a commit holding 64 KiB of incompressible data to work
// and returns its root.
func commitBulk(t *testing.T, g *nativegit.Runner, work string) string {
	t.Helper()
	bulk := make([]byte, 64<<10)
	_, err := rand.Read(bulk)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(work, "bulk"), bulk, 0600))
	maintenanceGit(t, g, work, "add", "bulk")
	maintenanceGit(t, g, work, "commit", "-q", "-m", "bulk")
	return maintenanceGit(t, g, work, "rev-parse", "HEAD")
}

// bigScope returns a scope whose first hydration holds a commit with 64 KiB
// of incompressible data, a pack that dwarfs the ten that follow it, and
// that commit's root.
func bigScope(t *testing.T) (*Store, *Lease, string, []string, string) {
	t.Helper()
	s, l, work := scopeLease(t, 4)
	root := commitBulk(t, s.Git, work)
	hit, err := l.Ensure(context.Background(), (&url.URL{Scheme: "file", Path: work}).String(), nil, []string{root})
	require.NoError(t, err)
	require.False(t, hit)
	roots := populateScope(t, s.Git, l, work, 10)
	return s, l, work, roots, root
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

// An index over small packs makes the objects in them expensive to serve,
// so the step indexes the big pack of a scope and leaves its small packs
// out. The pack count does not matter: a scope gets its bitmap after its
// first hydration and keeps it through the pushes that follow.
func TestBitmapStepIndexesTheBigPackAlone(t *testing.T) {
	s, l, _, _, bulk := bigScope(t)
	defer l.Release()
	packDir := filepath.Join(l.Dir, "objects", "pack")
	packs, _, err := bitmapPacks(packDir, s.repack.BitmapMinPack, bitmapShare)
	require.NoError(t, err)
	require.Len(t, packs, 1, "one pack dwarfs the other ten")
	require.Equal(t, 11, packCount(l.Dir))
	changed, err := l.WriteBitmap(context.Background())
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, 11, packCount(l.Dir), "no pack was rewritten")
	files := indexFiles(t, l)
	require.Len(t, files, 2, "an index and its bitmap")
	named, ok := indexNames(files[0])
	require.True(t, ok)
	require.Equal(t, packs, named)
	require.Positive(t, copiedObjects(t, s, l, []string{bulk}))
}

// A big pack fetched after pushes does not hold the history of its commit,
// which lies in the packs beside it: Git writes no bitmap for it. The step
// has nothing to offer the scope and leaves nothing behind.
func TestBitmapStepSkipsABigPackWithoutItsHistory(t *testing.T) {
	s, l, work, _ := hydratedScope(t, 32)
	defer l.Release()
	root := commitBulk(t, s.Git, work)
	_, err := l.Ensure(context.Background(), (&url.URL{Scheme: "file", Path: work}).String(), nil, []string{root})
	require.NoError(t, err)
	require.Equal(t, 11, packCount(l.Dir))
	changed, err := l.WriteBitmap(context.Background())
	require.NoError(t, err)
	require.False(t, changed)
	require.Empty(t, indexFiles(t, l))
}

// A scope of two packs whose big pack lacks the history of its commit gets
// an index over both, as it did before small packs were left out of one:
// the two together hold it.
func TestTwoPacksAreIndexedTogetherWhenTheBigOneLacksItsHistory(t *testing.T) {
	s, l, work := scopeLease(t, 4)
	defer l.Release()
	populateScope(t, s.Git, l, work, 1)
	root := commitBulk(t, s.Git, work)
	_, err := l.Ensure(context.Background(), (&url.URL{Scheme: "file", Path: work}).String(), nil, []string{root})
	require.NoError(t, err)
	require.Equal(t, 2, packCount(l.Dir))
	changed, err := l.WriteBitmap(context.Background())
	require.NoError(t, err)
	require.True(t, changed)
	named, ok := indexNames(indexFiles(t, l)[0])
	require.True(t, ok)
	require.Len(t, named, 2)
	require.Positive(t, copiedObjects(t, s, l, []string{root}))
}

// A geometric repack that leaves the indexed pack alone keeps the index: it
// still names what is there, Git accepts it, and upload-pack goes on using
// its bitmap. Git's geometric repack weighs packs by their object count, so
// three packs of a few objects beside the compact one are merged and the
// compact one is left.
func TestRepackKeepsAnIndexThatStillFits(t *testing.T) {
	// One clock for every commit: a repository's commits then differ from
	// another's by content alone, never by the second they were made in.
	t.Setenv("GIT_AUTHOR_DATE", "2005-04-07T22:13:13 +0000")
	t.Setenv("GIT_COMMITTER_DATE", "2005-04-07T22:13:13 +0000")
	s, l, roots := compactLease(t)
	defer l.Release()
	changed, err := l.WriteBitmap(context.Background())
	require.NoError(t, err)
	require.True(t, changed)
	named, ok := indexNames(indexFiles(t, l)[0])
	require.True(t, ok)
	work := filepath.Join(t.TempDir(), "more")
	maintenanceGit(t, s.Git, "", "init", "-q", "--object-format=sha1", "--initial-branch=main", work)
	populateScope(t, s.Git, l, work, 3)
	changed, err = l.Repack(context.Background())
	require.NoError(t, err)
	require.True(t, changed, "the small packs were merged")
	require.Equal(t, 2, packCount(l.Dir))
	files := indexFiles(t, l)
	require.Len(t, files, 2, "the index and its bitmap stay")
	still, ok := indexNames(files[0])
	require.True(t, ok)
	require.Equal(t, named, still)
	_, err = s.Git.Output(context.Background(), l.Dir, "", "multi-pack-index", "verify")
	require.NoError(t, err)
	require.Positive(t, copiedObjects(t, s, l, roots[:1]))
}

// A repack that removes the packs the index names drops it with its
// bitmap; the queue then runs the step again for what the repack left.
func TestRepackDropsAnIndexThatNoLongerFits(t *testing.T) {
	_, l, _ := populatedLease(t, 4)
	defer l.Release()
	changed, err := l.WriteBitmap(context.Background())
	require.NoError(t, err)
	require.True(t, changed)
	require.Len(t, indexFiles(t, l), 2)
	changed, err = l.Repack(context.Background())
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, 1, packCount(l.Dir), "packs of one size merge into one")
	require.Empty(t, indexFiles(t, l))
}

// A scope of small packs gets no index: the step is for a pack of at least
// a mebibyte, and a scope below that is left to its collection.
func TestAScopeOfSmallPacksIsLeftToItsCollection(t *testing.T) {
	g, err := nativegit.New("git", 4)
	require.NoError(t, err)
	s, err := Open(t.TempDir(), g, 64<<20, RepackOptions{PackThreshold: 32, Timeout: 30 * time.Second})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	require.Equal(t, int64(1<<20), s.repack.BitmapMinPack)
	l, err := s.Acquire(context.Background(), s.Key("origin/repository.git:sha1"))
	require.NoError(t, err)
	work := filepath.Join(t.TempDir(), "work")
	maintenanceGit(t, g, "", "init", "-q", "--object-format=sha1", "--initial-branch=main", work)
	populateScope(t, g, l, work, 10)
	key, entry := l.entry.key, l.entry
	l.Release()
	s.mu.Lock()
	due := s.bitmapDueLocked(entry, time.Now())
	s.mu.Unlock()
	require.False(t, due)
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

// indexNames reads the pack names of an index the node wrote and nothing
// else: a missing file, a truncated one, or one of another version.
func TestIndexNames(t *testing.T) {
	_, l, _ := compactLease(t)
	defer l.Release()
	_, ok := indexNames(filepath.Join(l.Dir, "objects", "pack", multiPackIndex))
	require.False(t, ok, "no index yet")
	changed, err := l.WriteBitmap(context.Background())
	require.NoError(t, err)
	require.True(t, changed)
	written := indexFiles(t, l)[0]
	names, ok := indexNames(written)
	require.True(t, ok)
	packs, _, err := bitmapPacks(filepath.Join(l.Dir, "objects", "pack"), 0, 0)
	require.NoError(t, err)
	require.Equal(t, packs, names)
	data, err := os.ReadFile(written)
	require.NoError(t, err)
	other := slices.Clone(data[:12])
	other[4] = 2
	dir := t.TempDir()
	for name, content := range map[string][]byte{"truncated": data[:8], "of-another-version": other, "not-an-index": []byte("pack-abc.idx\x00")} {
		path := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(path, content, 0600))
		_, ok := indexNames(path)
		require.False(t, ok, name)
	}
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

// A geometric repack goes ahead of the bitmap step when it has work: here
// it merges every pack and so drops the index. Once the scope is idle the
// step has run for what the repack left, and the scope is not queued again.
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

// A release does not queue the bitmap step, only a scan does.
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
