package cache

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"gitlab.com/banyan-vcs/git-cdn/internal/nativegit"
)

// multiPackIndex prefixes the two files git multi-pack-index writes: the
// index itself and, with --bitmap, the reachability bitmap that belongs to
// it.
const multiPackIndex = "multi-pack-index"

// defaultBitmapMinPack is the smallest pack the bitmap step indexes when the
// options name none. Below it a clone's response generates in a few
// milliseconds, worth neither the index bytes nor the read every upload-pack
// begins with.
const defaultBitmapMinPack = 1 << 20

// bitmapShare says which packs the bitmap step indexes: those at least this
// share of the scope's biggest regular pack. An index over small packs makes
// the objects in them expensive to serve — on Git 2.47.3 a fetch of twenty
// commits that each pushed a 1.5 MB blob took 81 ms while an index covered
// their packs and 5 ms when it covered the big pack beside them alone — and
// over the big packs alone it shortens a clone's generation as much as a
// complete one does.
const bitmapShare = 4

// bitmapPacks returns the regular packs of packDir that the bitmap step
// indexes, named by their index files, and the bytes of those indexes. A
// pack qualifies when it weighs at least one of share of the biggest regular
// pack, and only when that one weighs at least min. The step passes
// bitmapShare and the configured minimum; zero for both takes every regular
// pack. The names are sorted, so the index written from them is
// reproducible.
func bitmapPacks(packDir string, min, share int64) (names []string, indexBytes int64, err error) {
	files, err := os.ReadDir(packDir)
	if err != nil {
		return nil, 0, err
	}
	var regular []string
	packBytes := make(map[string]int64)
	idxBytes := make(map[string]int64)
	cruft := make(map[string]bool)
	for _, file := range files {
		stem, ext, found := strings.Cut(file.Name(), ".")
		if !found {
			continue
		}
		if ext == "mtimes" {
			cruft[stem] = true
			continue
		}
		if ext != "pack" && ext != "idx" {
			continue
		}
		info, err := file.Info()
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, 0, err
		}
		if ext == "pack" {
			regular = append(regular, stem)
			packBytes[stem] = info.Size()
		} else {
			idxBytes[stem] = info.Size()
		}
	}
	var biggest int64
	for _, stem := range regular {
		if !cruft[stem] {
			biggest = max(biggest, packBytes[stem])
		}
	}
	if biggest < min {
		return nil, 0, nil
	}
	for _, stem := range regular {
		if cruft[stem] || (share > 0 && packBytes[stem]*share < biggest) {
			continue
		}
		names = append(names, stem+".idx")
		indexBytes += idxBytes[stem]
	}
	slices.Sort(names)
	return names, indexBytes, nil
}

// indexNames returns the pack index basenames a multi-pack-index names, and
// false when there is none the node can read: no file, or one of another
// version or built on other indexes. Only its header and its pack names
// chunk are read; the format is in gitformat-chunk.
func indexNames(path string) ([]string, bool) {
	file, err := os.Open(path)
	if err != nil {
		return nil, false
	}
	defer file.Close()
	var header [12]byte
	if _, err := io.ReadFull(file, header[:]); err != nil || string(header[:4]) != "MIDX" || header[4] != 1 || header[7] != 0 || header[6] == 0 {
		return nil, false
	}
	chunks := int(header[6])
	lookup := make([]byte, (chunks+1)*12)
	if _, err := io.ReadFull(file, lookup); err != nil {
		return nil, false
	}
	var start, end uint64
	for i := 0; i < chunks; i++ {
		entry := lookup[i*12:]
		if string(entry[:4]) == "PNAM" {
			start = binary.BigEndian.Uint64(entry[4:])
			end = binary.BigEndian.Uint64(lookup[(i+1)*12+4:])
		}
	}
	if start == 0 || end <= start || end-start > 1<<20 {
		return nil, false
	}
	data := make([]byte, end-start)
	if _, err := file.ReadAt(data, int64(start)); err != nil {
		return nil, false
	}
	var names []string
	for _, name := range strings.Split(string(data), "\x00") {
		if name != "" {
			names = append(names, name)
		}
	}
	return names, uint32(len(names)) == binary.BigEndian.Uint32(header[8:])
}

// WriteBitmap gives a scope that has no reachability bitmap one, without
// rewriting a pack: git multi-pack-index write --bitmap runs in a staging
// copy over the scope's big packs, see bitmapShare, and the index and its
// bitmap are installed by rename. upload-pack, reading the scope through a
// view's alternates, then copies the stored objects into a clone instead of
// encoding them again.
//
// Git writes no bitmap for packs that do not hold the whole history of
// their commits, as a pack fetched after pushes beside the first hydration
// does not. A scope of two packs then gets an index over both, as it did
// before packs could be left out of one; the step has nothing more to offer
// a larger one, and its collection gives it a bitmap beside a single pack.
// A collection's full repack replaces both files that way. A geometric
// repack keeps them while it removed no pack they name, see rewrite, and
// drops them otherwise; the maintenance queue runs this step again.
//
// Caller holds the scope's exclusive gate, which the step lets go of while
// Git works in the staging copy and takes back to install.
func (l *Lease) WriteBitmap(ctx context.Context) (bool, error) {
	ctx = l.scope(ctx)
	if err := ctx.Err(); err != nil {
		return false, err
	}
	packDir := filepath.Join(l.Dir, "objects", "pack")
	files, err := os.ReadDir(packDir)
	if err != nil {
		return false, err
	}
	for _, file := range files {
		if filepath.Ext(file.Name()) == ".bitmap" {
			return false, nil
		}
	}
	packs, indexBytes, err := bitmapPacks(packDir, l.store.repack.BitmapMinPack, bitmapShare)
	if err != nil || len(packs) == 0 {
		return false, err
	}
	changed, err := l.writeIndex(ctx, files, packs, indexBytes)
	if regular := regularPackCount(l.Dir); errors.Is(err, errBitmapUnclosed) && regular <= 2 && len(packs) < regular {
		packs, indexBytes, err = bitmapPacks(packDir, 0, 0)
		if err != nil {
			return false, err
		}
		changed, err = l.writeIndex(ctx, files, packs, indexBytes)
	}
	if errors.Is(err, errBitmapUnclosed) {
		// The big packs do not hold the history of their commits: the
		// scope gets no bitmap before its collection.
		return false, nil
	}
	return changed, err
}

// errBitmapUnclosed is Git's refusal to write a bitmap over packs that do
// not hold the whole history of their commits.
var errBitmapUnclosed = errors.New("packs do not hold the history of their commits")

// writeIndex writes an index with its bitmap over packs in a staging copy
// of the scope and installs both. files is a listing of the scope's pack
// directory made under the gate: the index it may hold goes first.
func (l *Lease) writeIndex(ctx context.Context, files []os.DirEntry, packs []string, indexBytes int64) (bool, error) {
	if len(packs) == 0 {
		return false, nil
	}
	packDir := filepath.Join(l.Dir, "objects", "pack")
	// An index carries an entry per object, a seventh more than a pack
	// index does, and the bitmap about a quarter of the index. Twice the
	// pack index bytes covers both with room, and the floor covers the fixed
	// parts of a small scope.
	budget := int64(1<<20) + 2*indexBytes
	// Read under the store lock, as a rewrite reads its budget.
	l.store.mu.Lock()
	budget = min(budget, l.store.maxBytes.Load()-l.entry.size)
	l.store.mu.Unlock()
	if budget <= 0 {
		return false, nil
	}
	r, err := l.reserve(budget)
	if err != nil {
		return false, err
	}
	defer r.release()
	stage, err := os.MkdirTemp(l.store.Tmp, "bitmap-")
	if err != nil {
		return false, err
	}
	defer os.RemoveAll(stage)
	shared, err := stageScope(ctx, l.Dir, stage)
	if err != nil {
		return false, err
	}
	l.reopen()
	if hold := stageHold; hold != nil {
		hold()
	}
	staged := filepath.Join(stage, "objects", "pack")
	err = watchGrowth(ctx, l.store.floorReached, func() int64 { return budget }, func() (int64, error) { return addedBytes(staged, shared) }, func(ctx context.Context) error {
		return l.store.Git.Run(ctx, stage, strings.NewReader(strings.Join(packs, "\n")+"\n"), io.Discard, nil, "multi-pack-index", "write", "--bitmap", "--stdin-packs")
	})
	var unclosed *nativegit.Error
	if errors.As(err, &unclosed) && unclosed.Kind == nativegit.FailureBitmapUnclosed {
		return false, errBitmapUnclosed
	}
	if err != nil {
		return false, err
	}
	written, err := os.ReadDir(staged)
	if err != nil {
		return false, err
	}
	var names []string
	withBitmap := false
	for _, file := range written {
		if !strings.HasPrefix(file.Name(), multiPackIndex) {
			continue
		}
		names = append(names, file.Name())
		withBitmap = withBitmap || strings.HasSuffix(file.Name(), ".bitmap")
	}
	if !withBitmap {
		// An index alone would be installed for nothing and written again
		// on the next pass: the scope still has no bitmap.
		return false, fmt.Errorf("multi-pack-index wrote no bitmap")
	}
	// A write that finished between two growth samples is judged the same
	// way at exit.
	var size int64
	for _, name := range names {
		info, err := os.Stat(filepath.Join(staged, name))
		if err != nil {
			return false, err
		}
		size += info.Size()
	}
	if size > budget {
		return false, ErrCapacity
	}
	if err := l.regate(ctx); err != nil {
		return false, err
	}
	if hold := installHold; hold != nil {
		hold()
	}
	// An index without a bitmap, or one of another checksum, goes first.
	for _, file := range files {
		if strings.HasPrefix(file.Name(), multiPackIndex) {
			if err := os.Remove(filepath.Join(packDir, file.Name())); err != nil {
				return false, err
			}
		}
	}
	for _, name := range names {
		if err := replaceFile(filepath.Join(staged, name), filepath.Join(packDir, name)); err != nil {
			return false, err
		}
	}
	return true, nil
}

// addedBytes sums what a staging pack directory holds beyond the files
// linked from its scope: what a step that rewrites no pack adds.
func addedBytes(packDir string, shared map[string]os.FileInfo) (int64, error) {
	files, err := os.ReadDir(packDir)
	if err != nil {
		return 0, err
	}
	var size int64
	for _, file := range files {
		info, err := file.Info()
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return 0, err
		}
		if linked := shared[filepath.Join("objects", "pack", file.Name())]; linked != nil && os.SameFile(linked, info) {
			continue
		}
		size += info.Size()
	}
	return size, nil
}

// indexRemains reports whether a scope's multi-pack-index survived a rewrite
// of its packs: every pack it names is still there. named is what
// indexNames read before the rewrite. A pack the rewrite added is left out
// of the index on purpose: a later step may cover it.
func indexRemains(packDir string, named []string) bool {
	if len(named) == 0 {
		return false
	}
	for _, name := range named {
		if _, err := os.Stat(filepath.Join(packDir, name)); err != nil {
			return false
		}
	}
	return true
}

// bitmapDueLocked reports whether the bitmap step has work for the scope: it
// holds no reachability bitmap, one of its regular packs is large enough to
// index, and its last attempt is not backing off. Caller holds Store.mu.
func (s *Store) bitmapDueLocked(e *entry, now time.Time) bool {
	return !e.hasBitmap && e.biggestPack >= s.repack.BitmapMinPack && e.bitmap.Due(now)
}
