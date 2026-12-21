package cache

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// multiPackIndex prefixes the two files git multi-pack-index writes: the
// index itself and, with --bitmap, the reachability bitmap that belongs to
// it.
const multiPackIndex = "multi-pack-index"

// bitmapMaxPacks bounds the regular packs a scope may hold for its bitmap to
// be written. An index costs nothing to serve from while it covers the pack a
// first hydration leaves, or that pack and the one a geometric repack merges
// the small ones into. Over many small packs it does: on Git 2.47.3 a fetch
// of twenty commits that each pushed a 1.5 MB blob took 129 ms while the
// packs were in the index and 4 ms once they were outside it. A scope with
// more packs and no bitmap gets one from its collection, which writes it
// beside the repacked pack instead.
const bitmapMaxPacks = 2

// WriteBitmap gives a scope that has no reachability bitmap one, without
// rewriting a pack: git multi-pack-index write --bitmap runs in a staging
// copy, and the index and its bitmap are installed by rename. upload-pack,
// reading the scope through a view's alternates, then copies the stored
// objects into a clone instead of encoding them again.
//
// The step is for a scope of at most bitmapMaxPacks regular packs. A
// collection's full repack replaces both files with a bitmap beside the new
// pack. A geometric repack drops them, because it may remove packs the index
// names, and the maintenance queue runs this step again.
//
// Caller holds the scope's exclusive gate, which the step lets go of while
// Git works in the staging copy and takes back to install.
func (l *Lease) WriteBitmap(ctx context.Context) (bool, error) {
	ctx = l.scope(ctx)
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if packs := regularPackCount(l.Dir); packs == 0 || packs > bitmapMaxPacks {
		return false, nil
	}
	packDir := filepath.Join(l.Dir, "objects", "pack")
	files, err := os.ReadDir(packDir)
	if err != nil {
		return false, err
	}
	// An index carries an entry per object, a seventh more than a pack
	// index does, and the bitmap about a quarter of the index. Twice the
	// pack index bytes covers both with room, and the floor covers the fixed
	// parts of a small scope.
	budget := int64(1 << 20)
	for _, file := range files {
		switch filepath.Ext(file.Name()) {
		case ".bitmap":
			return false, nil
		case ".idx":
			info, err := file.Info()
			if err != nil {
				return false, err
			}
			budget += 2 * info.Size()
		}
	}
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
		return l.store.Git.Run(ctx, stage, nil, io.Discard, nil, "multi-pack-index", "write", "--bitmap")
	})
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

// bitmapDueLocked reports whether the bitmap step has work for the scope: it
// packs objects into few enough packs, holds no reachability bitmap, and its
// last attempt is not backing off. Caller holds Store.mu.
func (s *Store) bitmapDueLocked(e *entry, now time.Time) bool {
	return !e.hasBitmap && e.regularPacks > 0 && e.regularPacks <= bitmapMaxPacks && e.bitmap.Due(now)
}
