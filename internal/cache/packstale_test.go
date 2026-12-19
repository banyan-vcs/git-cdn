package cache

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gitlab.com/banyan-vcs/git-cdn/internal/protocol"
)

// packFiles lists the names in a scope's response-pack directory as they
// are once published: an entry still waiting for its flush is listed by the
// name it will have.
func packFiles(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	var names []string
	for _, entry := range entries {
		names = append(names, strings.TrimSuffix(entry.Name(), stagingSuffix))
	}
	return names
}

// indexedPacks sums the bytes the store charges for the scope's response
// packs and names the keys it indexes.
func indexedPacks(s *Store, scope string) (keys []string, bytes int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for key, pack := range s.entries[scope].packs {
		keys = append(keys, key)
		bytes += pack.size
	}
	slices.Sort(keys)
	return keys, bytes
}

func chargedBytes(s *Store) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.usedBytes
}

func serves(s *Store, scope string, key []byte) bool {
	file, err := s.LookupPack(scope, key)
	if err != nil || file == nil {
		return false
	}
	file.Close()
	return true
}

// The entry name names its snapshot after the size. A name written before
// snapshots were carried has no tag, and a link still being published has
// no entry.
func TestPackFileNameReadsBothGenerationsOfNames(t *testing.T) {
	const hexed = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	const tag = "0123456789abcdef"
	h, size, seen, pending := packFileName(hexed + "-4096-" + tag)
	require.Equal(t, hexed, h)
	require.EqualValues(t, 4096, size)
	require.Equal(t, tag, seen)
	require.False(t, pending)

	h, size, seen, pending = packFileName(hexed + "-4096")
	require.Equal(t, hexed, h)
	require.EqualValues(t, 4096, size)
	require.Empty(t, seen)
	require.False(t, pending)

	h, size, seen, pending = packFileName(hexed + "-4096-" + tag + stagingSuffix)
	require.Equal(t, hexed, h)
	require.EqualValues(t, 4096, size)
	require.Equal(t, tag, seen)
	require.True(t, pending)

	for _, name := range []string{hexed + stagingSuffix, hexed + "-4096-nothexadecimal", hexed + "-0-" + tag, "not-a-key"} {
		h, size, seen, pending = packFileName(name)
		require.Empty(t, h, name)
		require.Zero(t, size, name)
		require.Empty(t, seen, name)
		require.False(t, pending, name)
	}
}

// A response is keyed by the snapshot it was authorized under, so a push
// leaves the entries before it without a caller. The two newest snapshots
// keep theirs; a third turns the oldest out and returns its bytes.
func TestPackStoreDropsSnapshotsBehindTheLastTwo(t *testing.T) {
	s := testStore(t, 1<<20)
	s.SetPackCacheBytes(1 << 20)
	l := testLease(t, s, "snapshots")
	defer l.Release()
	scope, dir := l.entry.key, l.packDir()
	started := time.Now().Add(-time.Hour)
	first := snapshotForTip(t, strings.Repeat("1", 40), started)
	second := snapshotForTip(t, strings.Repeat("2", 40), started.Add(time.Minute))
	third := snapshotForTip(t, strings.Repeat("3", 40), started.Add(2*time.Minute))
	scoped := func() int64 {
		s.mu.Lock()
		defer s.mu.Unlock()
		return l.entry.size
	}
	empty := chargedBytes(s) - scoped()
	require.Zero(t, empty, "a fresh scope holds bytes besides its response packs")

	require.True(t, storeForSnapshot(t, l, keyedKey(1), "first response", first))
	require.Equal(t, []string{packName(hexed(keyedKey(1)), int64(len("first response")), snapshotTag(first))}, packFiles(t, dir))
	require.EqualValues(t, len("first response"), chargedBytes(s))

	// The previous snapshot keeps its place: requests authorized under it
	// are still finishing.
	require.True(t, storeForSnapshot(t, l, keyedKey(2), "second", second))
	require.Len(t, packFiles(t, dir), 2)
	require.True(t, storeForSnapshot(t, l, keyedKey(3), "third", third))
	require.ElementsMatch(t, []string{
		packName(hexed(keyedKey(2)), int64(len("second")), snapshotTag(second)),
		packName(hexed(keyedKey(3)), int64(len("third")), snapshotTag(third)),
	}, packFiles(t, dir))
	require.EqualValues(t, len("second")+len("third"), chargedBytes(s), "the superseded entry kept its bytes charged")
	require.EqualValues(t, len("second")+len("third"), scoped())
	require.False(t, serves(s, scope, keyedKey(1)))
	require.True(t, serves(s, scope, keyedKey(2)))
	require.True(t, serves(s, scope, keyedKey(3)))
}

// A request authorized before a push can finish generating after one
// authorized after it stored. Its entry is still written — the requests
// waiting on that generation read it — and it goes with the next turn.
func TestPackStoreKeepsAStragglerUntilTheNextTurn(t *testing.T) {
	s := testStore(t, 1<<20)
	s.SetPackCacheBytes(1 << 20)
	l := testLease(t, s, "straggler")
	defer l.Release()
	scope, dir := l.entry.key, l.packDir()
	started := time.Now().Add(-time.Hour)
	first := snapshotForTip(t, strings.Repeat("1", 40), started)
	second := snapshotForTip(t, strings.Repeat("2", 40), started.Add(time.Minute))
	third := snapshotForTip(t, strings.Repeat("3", 40), started.Add(2*time.Minute))

	require.True(t, storeForSnapshot(t, l, keyedKey(1), "current", second))
	require.True(t, storeForSnapshot(t, l, keyedKey(2), "straggler", first))
	require.Len(t, packFiles(t, dir), 2)
	require.True(t, serves(s, scope, keyedKey(1)), "a straggler displaced the current snapshot's entry")
	require.True(t, storeForSnapshot(t, l, keyedKey(3), "next", third))
	require.ElementsMatch(t, []string{
		packName(hexed(keyedKey(1)), int64(len("current")), snapshotTag(second)),
		packName(hexed(keyedKey(3)), int64(len("next")), snapshotTag(third)),
	}, packFiles(t, dir))
}

// An origin whose advertisement flaps between two states must not lose
// the entries of each state on every turn.
func TestPackStoreKeepsBothSidesOfAFlappingAdvertisement(t *testing.T) {
	s := testStore(t, 1<<20)
	s.SetPackCacheBytes(1 << 20)
	l := testLease(t, s, "flapping")
	defer l.Release()
	dir := l.packDir()
	started := time.Now().Add(-time.Hour)
	side := func(digit string, minute time.Duration) protocol.Snapshot {
		return snapshotForTip(t, strings.Repeat(digit, 40), started.Add(minute))
	}
	stores := []struct {
		id   byte
		side protocol.Snapshot
	}{
		{1, side("a", 0)}, {2, side("b", time.Minute)}, {3, side("a", 2*time.Minute)}, {4, side("b", 3*time.Minute)},
	}
	for _, store := range stores {
		require.True(t, storeForSnapshot(t, l, keyedKey(store.id), "response", store.side))
	}
	require.Len(t, packFiles(t, dir), len(stores))
}

// Entries written before names carried a snapshot have no tag. They keep
// serving, stand in for the previous snapshot through one turn, and go
// with the next.
func TestPackStoreRetiresUntaggedEntriesAfterATurn(t *testing.T) {
	root := t.TempDir()
	s, err := Open(root, nil, 1<<20)
	require.NoError(t, err)
	s.SetPackCacheBytes(1 << 20)
	started := time.Now().Add(-time.Hour)
	first := snapshotForTip(t, strings.Repeat("1", 40), started)
	second := snapshotForTip(t, strings.Repeat("2", 40), started.Add(time.Minute))
	third := snapshotForTip(t, strings.Repeat("3", 40), started.Add(2*time.Minute))
	l := testLease(t, s, "legacy")
	require.True(t, storeForSnapshot(t, l, keyedKey(1), "tagged", first))
	legacy := keyedKey(9)
	untagged := hexed(legacy) + "-" + strconv.Itoa(len("legacy"))
	require.NoError(t, os.WriteFile(filepath.Join(l.packDir(), untagged), []byte("legacy"), 0600))
	l.Release()
	require.NoError(t, s.Close())

	s, err = Open(root, nil, 1<<20)
	require.NoError(t, err)
	defer s.Close()
	s.SetPackCacheBytes(1 << 20)
	scope, dir := s.Key("legacy"), s.packDir(s.Key("legacy"))
	require.True(t, serves(s, scope, legacy), "an untagged entry stopped serving after the upgrade")
	require.True(t, serves(s, scope, keyedKey(1)))
	l = testLease(t, s, "legacy")
	defer l.Release()
	base := chargedBytes(s)

	require.True(t, storeForSnapshot(t, l, keyedKey(2), "second", second))
	require.ElementsMatch(t, []string{untagged, packName(hexed(keyedKey(2)), int64(len("second")), snapshotTag(second))}, packFiles(t, dir))
	require.EqualValues(t, len("second")-len("tagged"), chargedBytes(s)-base)
	require.True(t, storeForSnapshot(t, l, keyedKey(3), "third", third))
	require.ElementsMatch(t, []string{
		packName(hexed(keyedKey(2)), int64(len("second")), snapshotTag(second)),
		packName(hexed(keyedKey(3)), int64(len("third")), snapshotTag(third)),
	}, packFiles(t, dir))
	require.False(t, serves(s, scope, legacy))
	require.EqualValues(t, len("second")+len("third")-len("tagged")-len("legacy"), chargedBytes(s)-base, "the untagged entry kept its bytes charged")
}

// A repository that only serves warm hits stores nothing new, so its
// superseded entries go when reconciliation catches its refs up.
func TestReconcileRetiresPacksOfOlderSnapshots(t *testing.T) {
	setup := reconcileFixture(t)
	setup.store.SetPackCacheBytes(1 << 20)
	started := time.Now().Add(-time.Hour)
	older := snapshotForTip(t, strings.Repeat("0", 40), started)
	previous := snapshotForTip(t, setup.first, started.Add(time.Minute))
	l, err := setup.store.Acquire(context.Background(), setup.key)
	require.NoError(t, err)
	dir := l.packDir()
	require.True(t, storeForSnapshot(t, l, keyedKey(1), "older", older))
	require.True(t, storeForSnapshot(t, l, keyedKey(2), "previous", previous))
	l.Release()
	kept := packName(hexed(keyedKey(2)), int64(len("previous")), snapshotTag(previous))

	setup.store.Reconcile(setup.key, setup.snapshotFor(setup.second))
	require.Eventually(t, func() bool {
		return slices.Equal(packFiles(t, dir), []string{kept})
	}, 10*time.Second, 20*time.Millisecond, "reconciliation left the superseded entry")
	// Reconciliation grows the scope's refs on its own account, so the
	// response-pack bytes are read from the index.
	keys, bytes := indexedPacks(setup.store, setup.key)
	require.Equal(t, []string{hexed(keyedKey(2))}, keys)
	require.EqualValues(t, len("previous"), bytes)
}

// Entry names carry their snapshot, so a restart loses nothing: the entries
// serve again, and the first turn on the reopened store returns exactly
// the bytes of the entries that turn leaves behind.
func TestPackSnapshotTagsSurviveRestart(t *testing.T) {
	root := t.TempDir()
	s, err := Open(root, nil, 1<<20)
	require.NoError(t, err)
	s.SetPackCacheBytes(1 << 20)
	started := time.Now().Add(-time.Hour)
	first := snapshotForTip(t, strings.Repeat("1", 40), started)
	second := snapshotForTip(t, strings.Repeat("2", 40), started.Add(time.Minute))
	third := snapshotForTip(t, strings.Repeat("3", 40), started.Add(2*time.Minute))
	l := testLease(t, s, "tagged")
	require.True(t, storeForSnapshot(t, l, keyedKey(1), "first body", first))
	require.True(t, storeForSnapshot(t, l, keyedKey(2), "second body", second))
	l.Release()
	require.NoError(t, s.Close())

	s, err = Open(root, nil, 1<<20)
	require.NoError(t, err)
	defer s.Close()
	s.SetPackCacheBytes(1 << 20)
	scope, dir := s.Key("tagged"), s.packDir(s.Key("tagged"))
	require.True(t, serves(s, scope, keyedKey(1)))
	require.True(t, serves(s, scope, keyedKey(2)))
	l = testLease(t, s, "tagged")
	defer l.Release()
	base := chargedBytes(s)

	require.True(t, storeForSnapshot(t, l, keyedKey(3), "third body", third))
	require.Equal(t, []string{packName(hexed(keyedKey(3)), int64(len("third body")), snapshotTag(third))}, packFiles(t, dir))
	require.EqualValues(t, len("third body")-len("first body")-len("second body"), chargedBytes(s)-base, "a restart lost or doubled the refunded bytes")
}
