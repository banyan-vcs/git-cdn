package cache

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gitlab.com/banyan-vcs/git-cdn/internal/protocol"
)

// storeTestPack publishes a source file as a response-pack entry under the
// lease's scope and returns the entry's key bytes. It is stored for the
// zero snapshot, like every entry of a test that does not turn snapshots.
func storeTestPack(t *testing.T, l *Lease, payload []byte) []byte {
	t.Helper()
	source := filepath.Join(t.TempDir(), "source")
	require.NoError(t, os.WriteFile(source, payload, 0600))
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i)
	}
	stored, err := l.StorePack(key, protocol.Snapshot{}, source)
	require.NoError(t, err)
	require.True(t, stored)
	return key
}

// testPackName is the published name of an entry storeTestPack stored.
func testPackName(key []byte, size int64) string {
	return packName(hexed(key), size, snapshotTag(protocol.Snapshot{}))
}

// snapshotForTip builds the snapshot of a one-ref advertisement of tip,
// observed at the given time, the way the server builds it at parse time.
func snapshotForTip(t *testing.T, tip string, observed time.Time) protocol.Snapshot {
	t.Helper()
	data := append(protocol.Encode(tip+" refs/heads/main\n"), []byte("0000")...)
	snapshot, err := protocol.ParseRefs(data)
	require.NoError(t, err)
	snapshot.ObservedAt = observed
	return snapshot
}

// storeForSnapshot publishes payload under key for snapshot and reports
// whether a new entry was written.
func storeForSnapshot(t *testing.T, l *Lease, key []byte, payload string, snapshot protocol.Snapshot) bool {
	t.Helper()
	source := filepath.Join(t.TempDir(), "source")
	require.NoError(t, os.WriteFile(source, []byte(payload), 0600))
	stored, err := l.StorePack(key, snapshot, source)
	require.NoError(t, err)
	return stored
}

// keyedKey is the response key of a test entry, unique to id.
func keyedKey(id byte) []byte {
	key := make([]byte, 32)
	key[31] = id
	return key
}

// The response-pack index is rebuilt from published entry names at startup,
// so warm lookups after a restart resolve with one Stat instead of a
// directory scan.
func TestPackIndexSurvivesRestart(t *testing.T) {
	root := t.TempDir()
	s, err := Open(root, nil, 1<<20)
	require.NoError(t, err)
	s.SetPackCacheBytes(1 << 20)
	l := testLease(t, s, "indexed")
	payload := []byte("response body for the index test")
	key := storeTestPack(t, l, payload)
	l.Release()
	require.NoError(t, s.Close())

	s, err = Open(root, nil, 1<<20)
	require.NoError(t, err)
	s.SetPackCacheBytes(1 << 20)
	defer s.Close()
	scope := s.Key("indexed")
	file, err := s.LookupPack(scope, key)
	require.NoError(t, err)
	require.NotNil(t, file, "rebuilt index lost the entry")
	got, err := os.ReadFile(file.Name())
	require.NoError(t, err)
	file.Close()
	require.Equal(t, payload, got)
}

// A truncated or tampered entry fails its Stat validation once, drops from
// the index and the directory, and the next lookup regenerates.
func TestPackIndexSelfHealsTruncation(t *testing.T) {
	s := testStore(t, 1<<20)
	s.SetPackCacheBytes(1 << 20)
	l := testLease(t, s, "healing")
	key := storeTestPack(t, l, []byte("full response body that will be truncated"))
	scope := l.entry.key
	path := filepath.Join(s.packDir(scope), testPackName(key, int64(len("full response body that will be truncated"))))
	l.Release()
	settlePacks(t, s)

	require.NoError(t, os.Truncate(path, 4))
	file, err := s.LookupPack(scope, key)
	require.NoError(t, err)
	require.Nil(t, file, "truncated entry still served")
	_, err = os.Stat(path)
	require.True(t, os.IsNotExist(err), "truncated entry survived on disk")
	s.mu.Lock()
	_, indexed := s.entries[scope].packs[string(hexed(key))]
	s.mu.Unlock()
	require.False(t, indexed, "truncated entry stayed in the index")
	file, err = s.LookupPack(scope, key)
	require.NoError(t, err)
	require.Nil(t, file, "self-healed lookup served a stale entry")
}

// Publishing a new generation removes a stale same-key file with a
// different size, so exactly one file per response key remains.
func TestPackStoreRemovesStaleSameKeyEntries(t *testing.T) {
	s := testStore(t, 1<<20)
	s.SetPackCacheBytes(1 << 20)
	l := testLease(t, s, "stale")
	key := storeTestPack(t, l, []byte("first generation body"))
	scope := l.entry.key
	stale := storeTestPack(t, l, []byte("second generation body with a different length"))
	_ = stale
	l.Release()
	entries, err := os.ReadDir(s.packDir(scope))
	require.NoError(t, err)
	require.Len(t, entries, 1, "stale same-key entry survived the new publication")
	file, err := s.LookupPack(scope, key)
	require.NoError(t, err)
	require.NotNil(t, file)
	info, err := file.Stat()
	require.NoError(t, err)
	file.Close()
	require.EqualValues(t, int64(len("second generation body with a different length")), info.Size())
}

// Recency stamps throttle to one persisted write per interval, keep the
// in-memory timestamp fresh, and flush the final ordering at Close so a
// clean restart still evicts the least recently used scope.
func TestAccessStampsThrottleAndFlushAtClose(t *testing.T) {
	s := testStore(t, 1<<20)
	s.SetPackCacheBytes(1 << 20)
	a := storedBytes(t, s, "stale", 64)
	b := storedBytes(t, s, "fresh", 64)
	stamp := func(dir string) time.Time {
		info, err := os.Stat(filepath.Join(dir, ".access"))
		require.NoError(t, err)
		return info.ModTime()
	}
	beforeA, beforeB := stamp(filepath.Dir(a)), stamp(filepath.Dir(b))
	// Touch the stale scope again within the flush interval: the stamp on
	// disk must not move, while in-memory recency and the dirty flag do.
	l := testLease(t, s, "stale")
	l.Release()
	require.Equal(t, beforeA, stamp(filepath.Dir(a)), "throttled release persisted a recency stamp")
	require.Equal(t, beforeB, stamp(filepath.Dir(b)))
	s.mu.Lock()
	staleEntry, freshEntry := s.entries[s.Key("stale")], s.entries[s.Key("fresh")]
	// Coarse clocks can stamp both scopes in the same tick; recency must
	// never fall behind, and the dirty flag is the deterministic signal.
	order := !staleEntry.accessed.Before(freshEntry.accessed)
	dirty := staleEntry.accessDirty
	s.mu.Unlock()
	require.True(t, order, "in-memory recency fell behind the untouched scope")
	require.True(t, dirty, "suppressed flush did not mark the entry dirty")

	require.NoError(t, s.Close())
	s.mu.Lock()
	dirty = staleEntry.accessDirty
	s.mu.Unlock()
	require.False(t, dirty, "Close did not flush the dirty stamp")
	afterA, afterB := stamp(filepath.Dir(a)), stamp(filepath.Dir(b))
	require.False(t, afterA.Before(beforeA), "Close moved the stamp backwards")
	require.Equal(t, beforeB, afterB, "Close flushed an unmodified scope")
}

// storeKeyedPack publishes payload under a key that is unique to id.
func storeKeyedPack(t *testing.T, l *Lease, id byte, payload string) []byte {
	t.Helper()
	key := keyedKey(id)
	require.True(t, storeForSnapshot(t, l, key, payload, protocol.Snapshot{}))
	return key
}

// An entry stored under a shared reader lease enters the scope size and the
// store budget at once — a reader never rescans its scope — and pruning,
// a writer's rescan and an external removal each settle the bytes exactly
// once.
func TestStoredPacksEnterTheBudgetOnce(t *testing.T) {
	s := testStore(t, 1<<20)
	s.SetPackCacheBytes(1 << 20)
	writer := testLease(t, s, "accounted")
	scope := writer.entry.key
	writer.Release()
	base := s.Stats().Bytes
	first := []byte("stored on the shared path")

	shared, err := s.AcquireShared(context.Background(), scope)
	require.NoError(t, err)
	storeKeyedPack(t, shared, 1, string(first))
	shared.Release()
	require.EqualValues(t, base+int64(len(first)), s.Stats().Bytes, "a shared-path entry was not charged")

	// A smaller per-scope budget prunes the older entry and returns its bytes.
	s.SetPackCacheBytes(int64(len(first) + 3))
	shared, err = s.AcquireShared(context.Background(), scope)
	require.NoError(t, err)
	secondKey := storeKeyedPack(t, shared, 2, "second")
	shared.Release()
	require.EqualValues(t, base+6, s.Stats().Bytes, "pruning did not return the evicted bytes")

	// A writer's rescan keeps the remaining entry and does not count it twice.
	exclusive := testLease(t, s, "accounted")
	exclusive.Release()
	require.EqualValues(t, base+6, s.Stats().Bytes, "a rescan disagreed with the index")

	// An entry deleted from outside leaves the index and the budget on its
	// next lookup, and a further rescan does not subtract it again. The
	// entry's flush goes first: until it renames the file, a listing and a
	// removal by the listed name can fall on either side of the rename.
	settlePacks(t, s)
	entries, err := os.ReadDir(s.packDir(scope))
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.NoError(t, os.Remove(filepath.Join(s.packDir(scope), entries[0].Name())))
	file, err := s.LookupPack(scope, secondKey)
	require.NoError(t, err)
	require.Nil(t, file)
	require.EqualValues(t, base, s.Stats().Bytes, "a lost entry kept its bytes charged")
	exclusive = testLease(t, s, "accounted")
	exclusive.Release()
	require.EqualValues(t, base, s.Stats().Bytes, "a rescan charged or refunded a lost entry twice")
}

// Within a scope the least recently served entry is pruned first, not the
// oldest one: a long-lived entry that keeps being served outlives a newer
// one nobody asked for.
func TestPackPruningEvictsLeastRecentlyServed(t *testing.T) {
	s := testStore(t, 1<<20)
	s.SetPackCacheBytes(1 << 20)
	l := testLease(t, s, "recency")
	scope := l.entry.key
	first := storeKeyedPack(t, l, 1, "first response body")
	second := storeKeyedPack(t, l, 2, "second response body")
	// Past the clock's resolution, so the touch is strictly later.
	time.Sleep(20 * time.Millisecond)
	file, err := s.LookupPack(scope, first)
	require.NoError(t, err)
	require.NotNil(t, file)
	file.Close()
	s.SetPackCacheBytes(int64(len("first response body") + len("third body")))
	third := storeKeyedPack(t, l, 3, "third body")
	l.Release()
	entries, err := os.ReadDir(s.packDir(scope))
	require.NoError(t, err)
	require.Len(t, entries, 2, "pruning did not bring the directory within its budget")
	file, err = s.LookupPack(scope, second)
	require.NoError(t, err)
	require.Nil(t, file, "the least recently served entry survived")
	for _, key := range [][]byte{first, third} {
		file, err = s.LookupPack(scope, key)
		require.NoError(t, err)
		require.NotNil(t, file, "a recently served entry was pruned")
		file.Close()
	}
}

// settlePacks waits until every entry published so far has had its flush.
func settlePacks(t *testing.T, s *Store) {
	t.Helper()
	require.NotNil(t, s.flushQueue, "the store is closed")
	done := make(chan struct{})
	s.flushQueue <- &packFlush{store: s, done: done}
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the flush worker did not reach the entries published so far")
	}
}

// holdPackFlushes pauses the flush worker before each job and returns what
// resumes it.
func holdPackFlushes(t *testing.T) (release func()) {
	t.Helper()
	gate := make(chan struct{})
	previous := holdPackFlush
	holdPackFlush = func() { <-gate }
	var once sync.Once
	release = func() { once.Do(func() { close(gate) }) }
	t.Cleanup(func() {
		release()
		holdPackFlush = previous
	})
	return release
}

// pendingPacks reports whether the scope's entry for key still waits for
// its flush.
func pendingPack(t *testing.T, s *Store, scope string, key []byte) bool {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.entries[scope].packs[string(hexed(key))].pending
}

// An entry serves from the moment it is published, under the staging name,
// until a background flush has put its data on the disk and renamed it. A
// writer's rescan keeps it under either name, and a lookup that falls on
// either side of the rename finds it.
func TestStoredPackServesBeforeItsFlush(t *testing.T) {
	s := testStore(t, 1<<20)
	s.SetPackCacheBytes(1 << 20)
	release := holdPackFlushes(t)
	l := testLease(t, s, "unflushed")
	payload := []byte("published before its data reached the disk")
	key := storeTestPack(t, l, payload)
	scope := l.entry.key
	published := filepath.Join(s.packDir(scope), testPackName(key, int64(len(payload))))
	l.Release()

	file, err := s.LookupPack(scope, key)
	require.NoError(t, err)
	require.NotNil(t, file, "an entry waiting for its flush did not serve")
	name := file.Name()
	got, err := io.ReadAll(file)
	file.Close()
	require.NoError(t, err)
	require.Equal(t, payload, got)
	require.Equal(t, published+stagingSuffix, name, "an unflushed entry serves under its published name")
	require.True(t, pendingPack(t, s, scope, key))

	// A writer's rescan sees the entry's file under the staging name and
	// keeps the entry and its bytes.
	writer := testLease(t, s, "unflushed")
	writer.Release()
	require.EqualValues(t, len(payload), s.Stats().Bytes, "a rescan dropped an entry waiting for its flush")
	file, err = s.LookupPack(scope, key)
	require.NoError(t, err)
	require.NotNil(t, file, "a rescan lost an entry waiting for its flush")
	file.Close()

	release()
	require.Eventually(t, func() bool {
		_, err := os.Stat(published)
		return err == nil && !pendingPack(t, s, scope, key)
	}, 5*time.Second, 5*time.Millisecond, "the flush never renamed the entry into place")
	_, err = os.Stat(published + stagingSuffix)
	require.True(t, os.IsNotExist(err), "the staging name outlived the flush")
	file, err = s.LookupPack(scope, key)
	require.NoError(t, err)
	require.NotNil(t, file)
	require.Equal(t, published, file.Name(), "a flushed entry still serves under its staging name")
	file.Close()
}

// A flush that fails leaves the entry as it was: published, under the
// staging name, serving, and not trusted by the next start.
func TestAFailedFlushLeavesTheEntryServing(t *testing.T) {
	s := testStore(t, 1<<20)
	s.SetPackCacheBytes(1 << 20)
	previous := flushPackFile
	flushPackFile = func(string) (os.FileInfo, error) { return nil, syscall.EIO }
	t.Cleanup(func() { flushPackFile = previous })
	l := testLease(t, s, "flush-fails")
	payload := []byte("whose flush fails")
	key := storeTestPack(t, l, payload)
	scope := l.entry.key
	settlePacks(t, s)
	l.Release()

	require.True(t, pendingPack(t, s, scope, key))
	file, err := s.LookupPack(scope, key)
	require.NoError(t, err)
	require.NotNil(t, file, "an entry whose flush failed stopped serving")
	require.Equal(t, stagingSuffix, filepath.Ext(file.Name()))
	file.Close()
	require.EqualValues(t, len(payload), s.Stats().Bytes)
}

// An entry the previous process published but never flushed is gone after
// a restart: its bytes may never have reached the disk.
func TestRestartSweepsEntriesNeverFlushed(t *testing.T) {
	root := t.TempDir()
	s, err := Open(root, nil, 1<<20)
	require.NoError(t, err)
	key := make([]byte, 32)
	key[31] = 7
	packDir := filepath.Join(root, "repos", s.Key("a"), "packcache")
	require.NoError(t, os.MkdirAll(packDir, 0700))
	require.NoError(t, os.WriteFile(filepath.Join(packDir, hexed(key)+"-4"+stagingSuffix), []byte("pack"), 0600))
	require.NoError(t, s.Close())

	s, err = Open(root, nil, 1<<20)
	require.NoError(t, err)
	defer s.Close()
	s.SetPackCacheBytes(1 << 20)
	_, err = os.Stat(filepath.Join(packDir, hexed(key)+"-4"+stagingSuffix))
	require.True(t, os.IsNotExist(err), "an entry that was never flushed survived the restart")
	file, err := s.LookupPack(s.Key("a"), key)
	require.NoError(t, err)
	require.Nil(t, file)
}

// Pruning judges an entry waiting for its flush like any other, and takes
// its file under the staging name.
func TestPruningEvictsAnEntryAwaitingItsFlush(t *testing.T) {
	s := testStore(t, 1<<20)
	s.SetPackCacheBytes(1 << 20)
	release := holdPackFlushes(t)
	l := testLease(t, s, "pruned")
	scope := l.entry.key
	first := storeKeyedPack(t, l, 1, "first response body")
	s.SetPackCacheBytes(int64(len("first response body")+len("second")) - 1)
	second := storeKeyedPack(t, l, 2, "second")
	l.Release()

	entries, err := os.ReadDir(s.packDir(scope))
	require.NoError(t, err)
	require.Len(t, entries, 1, "pruning did not bring the directory within its budget")
	file, err := s.LookupPack(scope, first)
	require.NoError(t, err)
	require.Nil(t, file, "an entry waiting for its flush survived pruning")
	require.EqualValues(t, len("second"), s.Stats().Bytes, "pruning left the evicted bytes charged")

	release()
	published := filepath.Join(s.packDir(scope), testPackName(second, int64(len("second"))))
	require.Eventually(t, func() bool {
		_, err := os.Stat(published)
		return err == nil && !pendingPack(t, s, scope, second)
	}, 5*time.Second, 5*time.Millisecond)
	file, err = s.LookupPack(scope, second)
	require.NoError(t, err)
	require.NotNil(t, file)
	file.Close()
}

// A lookup that finds its entry's file gone forgets the generation it
// read, not a newer one published under the same key in the meantime: the
// newer one keeps its file and its bytes stay charged.
func TestForgettingAPackSparesANewerGeneration(t *testing.T) {
	s := testStore(t, 1<<20)
	l := testLease(t, s, "generations")
	scope := l.entry.key
	charge := func(size int64) {
		s.mu.Lock()
		s.chargePack(l.entry, "abcd", size, "", false, time.Now())
		s.mu.Unlock()
	}
	s.mu.Lock()
	base := s.usedBytes
	s.mu.Unlock()
	charge(100)
	charge(120)
	s.forgetPack(scope, "abcd", 100)
	s.mu.Lock()
	kept, indexed := s.usedBytes, l.entry.packs["abcd"] != nil
	s.mu.Unlock()
	require.True(t, indexed, "a lookup of the older generation forgot the newer one")
	require.EqualValues(t, base+120, kept)

	s.forgetPack(scope, "abcd", 120)
	s.mu.Lock()
	refunded, indexed := s.usedBytes, l.entry.packs["abcd"] != nil
	s.mu.Unlock()
	require.False(t, indexed)
	require.EqualValues(t, base, refunded, "the forgotten generation kept its bytes charged")
}

func hexed(key []byte) string {
	const digits = "0123456789abcdef"
	out := make([]byte, 0, len(key)*2)
	for _, b := range key {
		out = append(out, digits[b>>4], digits[b&0xf])
	}
	return string(out)
}
