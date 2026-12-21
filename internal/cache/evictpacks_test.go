package cache

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func packPresent(t *testing.T, s *Store, scope string, key []byte) bool {
	t.Helper()
	file, err := s.LookupPack(scope, key)
	require.NoError(t, err)
	if file == nil {
		return false
	}
	file.Close()
	return true
}

// A shortage of the store budget comes out of the response packs of the
// least recently used scope while they cover it: the coldest first and only
// as many as needed. The scope keeps its objects, which need a fetch from
// the origin to come back where a pack needs one local generation. A
// shortage they cannot cover evicts scopes whole, as before.
func TestAShortageDropsPacksBeforeTheScope(t *testing.T) {
	s := testStore(t, 100)
	s.SetPackCacheBytes(1 << 20)
	a := storedBytes(t, s, "a", 10)
	l := testLease(t, s, "a")
	scope := l.entry.key
	first := storeKeyedPack(t, l, 1, strings.Repeat("1", 30))
	second := storeKeyedPack(t, l, 2, strings.Repeat("2", 30))
	third := storeKeyedPack(t, l, 3, strings.Repeat("3", 10))
	l.Release()
	// Storing b asks for 40 bytes of a store that holds 80 of 100.
	b := storedBytes(t, s, "b", 40)

	stats := s.Stats()
	require.Zero(t, stats.Evictions, "the scope was evicted for want of 20 bytes")
	require.EqualValues(t, 90, stats.Bytes, "wrong accounting: %+v", stats)
	_, err := os.Stat(filepath.Join(a, "data"))
	require.NoError(t, err, "the scope's objects did not survive")
	require.False(t, packPresent(t, s, scope, first), "the coldest pack survived")
	require.True(t, packPresent(t, s, scope, second), "a warmer pack was dropped for nothing")
	require.True(t, packPresent(t, s, scope, third), "a warmer pack was dropped for nothing")

	c := storedBytes(t, s, "c", 80)
	stats = s.Stats()
	require.EqualValues(t, 2, stats.Evictions, "wrong accounting: %+v", stats)
	require.EqualValues(t, 80, stats.Bytes, "wrong accounting: %+v", stats)
	for _, path := range []string{a, b} {
		_, err := os.Stat(path)
		require.True(t, os.IsNotExist(err), "an evicted scope survived")
	}
	_, err = os.Stat(c)
	require.NoError(t, err)
}

// A scope that holds nothing but response packs goes whole: stripped, it
// would be an empty entry waiting for a request to remove it.
func TestAShortageEvictsAScopeOfPacksAlone(t *testing.T) {
	s := testStore(t, 100)
	s.SetPackCacheBytes(1 << 20)
	l := testLease(t, s, "packs")
	scope := l.entry.key
	key := storeKeyedPack(t, l, 1, strings.Repeat("1", 30))
	l.Release()
	objects := storedBytes(t, s, "objects", 30)
	// Storing more asks for 50 bytes of a store that holds 60 of 100: the
	// oldest scope is the one of packs alone, its pack covers the ten bytes
	// short, and it is evicted all the same.
	more := storedBytes(t, s, "more", 50)

	stats := s.Stats()
	require.EqualValues(t, 1, stats.Evictions, "wrong accounting: %+v", stats)
	require.EqualValues(t, 2, stats.Entries, "wrong accounting: %+v", stats)
	require.EqualValues(t, 80, stats.Bytes, "wrong accounting: %+v", stats)
	_, err := os.Stat(filepath.Join(l.store.scopeDir(scope), ""))
	require.True(t, os.IsNotExist(err), "a scope of packs alone stayed")
	require.False(t, packPresent(t, s, scope, key))
	for _, path := range []string{objects, more} {
		_, err := os.Stat(path)
		require.NoError(t, err)
	}
}

// An entry that waits for its flush goes by its staging name, and the flush
// that follows finds nothing to rename and leaves no file behind.
func TestAShortageDropsAnEntryAwaitingItsFlush(t *testing.T) {
	s := testStore(t, 100)
	s.SetPackCacheBytes(1 << 20)
	release := holdPackFlushes(t)
	a := storedBytes(t, s, "a", 10)
	l := testLease(t, s, "a")
	scope := l.entry.key
	first := storeKeyedPack(t, l, 1, strings.Repeat("1", 30))
	second := storeKeyedPack(t, l, 2, strings.Repeat("2", 10))
	l.Release()
	// Storing b asks for 60 bytes of a store that holds 50 of 100: ten are
	// short, and the scope's coldest pack is the smallest unit that covers them.
	storedBytes(t, s, "b", 60)
	require.Zero(t, s.Stats().Evictions)
	_, err := os.Stat(filepath.Join(a, "data"))
	require.NoError(t, err, "the scope's objects did not survive")

	release()
	settlePacks(t, s)
	require.False(t, packPresent(t, s, scope, first), "the dropped entry came back")
	require.True(t, packPresent(t, s, scope, second), "the flush lost the entry that stayed")
	entries, err := os.ReadDir(s.packDir(scope))
	require.NoError(t, err)
	require.Len(t, entries, 1, "the dropped entry left a file behind")
}
