package cache

import (
	"context"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"gitlab.com/banyan-vcs/git-cdn/internal/logging"
	"gitlab.com/banyan-vcs/git-cdn/internal/protocol"
)

// The response pack cache stores complete upload-pack responses verbatim,
// keyed by the serving side (repository identity, request content and the
// live ref snapshot). Entries are self-contained: a hit can stream the
// stored file without consulting repository objects. Correctness of reuse
// relies on the request pipeline: the snapshot fingerprint covers ref views
// (new tags change include-tag output even for identical want sets), and
// want OIDs are validated against the live snapshot before prepare runs.
// Entries share the repository scope, so they count toward the persistent
// cache budget and disappear with whole-scope LRU eviction — or before it:
// a scope whose packs cover a shortage of the budget keeps its objects.
//
// The index is the only authority for how many bytes the entries occupy:
// directory rescans leave files under packcache/ out of the scope size and
// the index sizes are added instead. Storing, pruning, invalidating and
// losing a file then each adjust the budget exactly once, whichever order
// they happen in.
//
// An entry serves before its data is durable. The node wrote it from the
// page cache, and after a crash the directory entry can be on the disk
// while its bytes are not: on ext4 the file then keeps its full size and
// reads as zeros, which the size check on lookup cannot tell. So the entry
// is published under the staging suffix, and a background flush syncs it
// and renames it into place. A crash before that loses the entry and never
// data: at startup every staging file is an orphan. Git syncs the object
// packs it writes itself; only these files needed the arrangement.
//
// An entry answers to the one snapshot its key was derived from, so once
// the upstream moves on nothing names it again. The repository keeps the
// entries of the two newest snapshots it has seen and drops the rest when
// the next response is stored or its storage refs catch up.

func (s *Store) packDir(scope string) string {
	return filepath.Join(s.scopeDir(scope), "packcache")
}

func (l *Lease) packDir() string {
	return l.store.packDir(l.entry.key)
}

// Entries carry the published size and the snapshot they answer to in
// their name, and a mismatch on lookup (truncation, tampering) removes the
// entry and forces regeneration. An entry stored before names carried the
// snapshot keeps its shorter name.
func packName(hexed string, size int64, tag string) string {
	name := hexed + "-" + strconv.FormatInt(size, 10)
	if tag != "" {
		name += "-" + tag
	}
	return name
}

// snapshotTag identifies a snapshot in an entry's name: the first eight
// bytes of its fingerprint, in hex.
func snapshotTag(snapshot protocol.Snapshot) string {
	fingerprint := snapshot.Fingerprint()
	return hex.EncodeToString(fingerprint[:8])
}

// hexFixed reports whether s is n lowercase hex digits.
func hexFixed(s string, n int) bool {
	if len(s) != n {
		return false
	}
	for _, c := range s {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

func tagged(tag string) bool { return hexFixed(tag, 16) }

// stagingSuffix marks what the next start must not trust: a link whose
// publication did not finish, and an entry published in this process whose
// data has not reached the disk yet.
const stagingSuffix = ".staging"

// packFileName classifies a file of a response-pack directory by its name.
// hexed, size and tag name the index entry a published file answers to —
// an entry written before names carried a snapshot has none — and hexed is
// empty for a link still being published; pending is set while a published
// file is still under the staging suffix.
func packFileName(name string) (hexed string, size int64, tag string, pending bool) {
	if strings.HasSuffix(name, stagingSuffix) {
		name, pending = strings.TrimSuffix(name, stagingSuffix), true
	}
	// The key is hex, so the first dash starts the size.
	hexed, digits, ok := strings.Cut(name, "-")
	if !ok || !digest(hexed) {
		return "", 0, "", false
	}
	digits, tag, _ = strings.Cut(digits, "-")
	if tag != "" && !tagged(tag) {
		return "", 0, "", false
	}
	size, err := strconv.ParseInt(digits, 10, 64)
	if err != nil || size <= 0 {
		return "", 0, "", false
	}
	return hexed, size, tag, pending
}

// LookupPack opens the stored response for key in the named scope. A nil
// file with a nil error means the key is absent; the caller streams the
// file and closes it. No repository lease is required: racing eviction is
// safe because callers pin the scope, and an opened file streams even
// after its directory disappears. The in-memory index turns the hot path
// into one open, of the file whose name already carries its size; a
// mismatch (truncation, tampering, external removal) drops the index entry
// and the file so the next request regenerates.
func (s *Store) LookupPack(scope string, key []byte) (*os.File, error) {
	if s.PackCacheBytes() <= 0 || len(key) != 32 || !digest(scope) {
		return nil, nil
	}
	hexed := fmt.Sprintf("%x", key)
	s.mu.Lock()
	e := s.entries[scope]
	if e == nil || e.packs == nil {
		s.mu.Unlock()
		return nil, nil
	}
	// The entry's shape is taken under the lock: a flush or a newer
	// generation may replace it while this lookup is on the disk.
	var found *packEntry
	if p := e.packs[hexed]; p != nil {
		// Recency is in-memory only: it orders pruning inside this process.
		p.accessed = time.Now()
		found = &packEntry{size: p.size, accessed: p.accessed, pending: p.pending, tag: p.tag}
	}
	s.mu.Unlock()
	if found == nil {
		return nil, nil
	}
	published := packName(hexed, found.size, found.tag)
	// An entry published moments ago serves from the staging name until its
	// flush renames it, which may fall between the index and the disk: the
	// name its index entry named is tried first and the other one second.
	names := []string{published, published + stagingSuffix}
	if found.pending {
		names[0], names[1] = names[1], names[0]
	}
	dir := s.packDir(scope)
	// Both names are tried whatever the first attempt returned. Missing is
	// only certain when neither was there: anything else may be the flush's
	// rename under way, and the entry then keeps its place in the index.
	var file *os.File
	missing := true
	var failure error
	for _, name := range names {
		var err error
		if file, err = openForServe(filepath.Join(dir, name)); err == nil {
			break
		}
		missing = missing && os.IsNotExist(err)
		if !os.IsNotExist(err) {
			failure = err
		}
	}
	if file == nil {
		if missing {
			s.forgetPack(scope, hexed, found.size)
			s.Git.Logger().Debug("response pack cache entry missing", "cache_key", scope)
		} else {
			logging.Failure(context.Background(), s.Git.Logger(), "response pack cache lookup failed", failure, slog.String("cache_key", scope))
		}
		return nil, nil
	}
	// The size is the open file's: that is the one that streams.
	info, err := file.Stat()
	if err != nil {
		file.Close()
		logging.Failure(context.Background(), s.Git.Logger(), "response pack cache lookup failed", err, slog.String("cache_key", scope))
		return nil, nil
	}
	if info.Size() != found.size {
		s.Git.Logger().Warn("response pack cache entry invalidated", "cache_key", scope, "reason", "size_mismatch", "expected_bytes", found.size, "actual_bytes", info.Size())
		path := file.Name()
		file.Close()
		_ = os.Remove(path)
		s.forgetPack(scope, hexed, found.size)
		return nil, nil
	}
	return file, nil
}

// dropPackLocked drops the index entry of size bytes and returns its bytes
// to the budgets. Only the entry of the size the caller saw goes: a
// generation published since replaced it and keeps its own account.
// Caller holds mu.
func (s *Store) dropPackLocked(e *entry, hexed string, size int64) {
	if p := e.packs[hexed]; p != nil && p.size == size {
		delete(e.packs, hexed)
		e.size -= p.size
		s.usedBytes -= p.size
	}
}

// forgetPack drops the index entry of size bytes. Caller has released mu;
// the map write re-acquires it.
func (s *Store) forgetPack(scope, hexed string, size int64) {
	s.mu.Lock()
	if e := s.entries[scope]; e != nil {
		s.dropPackLocked(e, hexed, size)
	}
	s.mu.Unlock()
}

// chargePack enters a published entry into the index, replacing the entry
// of an earlier generation of the same key, and moves the budgets by the
// difference. Caller holds Store.mu.
func (s *Store) chargePack(e *entry, hexed string, size int64, tag string, pending bool, accessed time.Time) {
	if e.packs == nil {
		e.packs = make(map[string]*packEntry)
	}
	previous := int64(0)
	if old := e.packs[hexed]; old != nil {
		previous = old.size
	}
	e.packs[hexed] = &packEntry{size: size, accessed: accessed, pending: pending, tag: tag}
	e.size += size - previous
	s.usedBytes += size - previous
}

// observeSnapshotLocked records the snapshot a response was served or
// stored for. A scope keeps the response packs of the two newest snapshots
// it has seen, and an older advertisement that still turns up — a request
// authorized before a push, an origin whose refs flap — must not turn them
// over. Caller holds Store.mu.
func (s *Store) observeSnapshotLocked(e *entry, snapshot protocol.Snapshot) {
	tag := snapshotTag(snapshot)
	if tag == e.snapshotCurrent || e.snapshotCurrent != "" && !snapshot.ObservedAt.IsZero() && snapshot.ObservedAt.Before(e.snapshotAt) {
		return
	}
	e.snapshotPrevious, e.snapshotCurrent, e.snapshotAt = e.snapshotCurrent, tag, snapshot.ObservedAt
}

// LookupPack opens a stored response for key under the lease's scope.
func (l *Lease) LookupPack(key []byte) (*os.File, error) {
	return l.store.LookupPack(l.entry.key, key)
}

// sweepStaging removes what a previous process left under the staging
// suffix: the link of a publication that did not finish, and an entry it
// was serving but had not flushed. Neither is safe to trust, and the
// directory lock excludes live requests at startup.
func sweepStaging(dir string) {
	files, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, file := range files {
		if !file.IsDir() && strings.HasSuffix(file.Name(), stagingSuffix) {
			_ = os.Remove(filepath.Join(dir, file.Name()))
		}
	}
}

// holdPackFlush is a test seam that pauses the flush worker before a job,
// so tests can observe an entry that serves but is not durable yet.
var holdPackFlush func()

// StorePack publishes the spooled response at source under key and prunes
// the repository's response-pack budget. It reports whether a new entry
// was written; failures are recoverable, the caller keeps serving from the
// spool. Concurrent shared leases serialize pack publication through the
// scope's pack mutex without excluding readers elsewhere. The entry's bytes
// enter the scope size and the store budget here, whichever lease stored
// them: a reader lease never rescans its scope, so without this the budget
// would miss every entry stored on the shared path. The snapshot is the one
// the response was authorized under: it names the entry and tells which
// entries of the scope it supersedes.
//
// The entry is indexed at once and serves; the flush that makes its data
// durable follows in the background.
func (l *Lease) StorePack(key []byte, snapshot protocol.Snapshot, source string) (bool, error) {
	l.entry.packMu.Lock()
	defer l.entry.packMu.Unlock()
	limit := l.store.PackCacheBytes()
	if limit <= 0 || len(key) != 32 {
		return false, nil
	}
	if l.store.diskLow() {
		return false, nil // a volume this close to full takes nothing new
	}
	tag := snapshotTag(snapshot)
	l.store.mu.Lock()
	l.store.observeSnapshotLocked(l.entry, snapshot)
	l.store.mu.Unlock()
	dir := l.packDir()
	if err := ensureDirectory(dir); err != nil {
		return false, err
	}
	hexed := fmt.Sprintf("%x", key)
	staging := filepath.Join(dir, hexed) + stagingSuffix
	_ = os.Remove(staging)
	if err := linkOrCopy(source, staging); err != nil {
		return false, err
	}
	info, err := os.Lstat(staging)
	if err != nil {
		return false, err
	}
	if info.Size() > limit {
		_ = os.Remove(staging)
		return false, nil // a response this large never fits the budget
	}
	target := filepath.Join(dir, packName(hexed, info.Size(), tag))
	if _, err := os.Lstat(target); err == nil {
		_ = os.Remove(staging)
		now := time.Now()
		l.store.mu.Lock()
		// Already published. The index may have lost sight of it while
		// another lookup was on the disk; charge it again rather than
		// regenerate the response for every request.
		l.store.chargePack(l.entry, hexed, info.Size(), tag, false, now)
		l.store.mu.Unlock()
		return false, nil
	}
	// Drop a stale entry from an earlier generation with the same key and a
	// different size, so the index and the directory keep exactly one file
	// per response key. A generation of the same size still waiting for its
	// flush goes too: this one replaces it, under the name it used.
	pending := target + stagingSuffix
	if published, err := os.ReadDir(dir); err == nil {
		prefix := hexed + "-"
		for _, stale := range published {
			name := stale.Name()
			if name != filepath.Base(target) && strings.HasPrefix(name, prefix) {
				_ = os.Remove(filepath.Join(dir, name))
			}
		}
	}
	if err := os.Rename(staging, pending); err != nil {
		_ = os.Remove(staging)
		return false, err
	}
	now := time.Now()
	l.store.mu.Lock()
	l.store.chargePack(l.entry, hexed, info.Size(), tag, true, now)
	l.store.mu.Unlock()
	// Superseded entries go before the pruning decides by recency: they
	// were served until the snapshot moved, so they can be the more
	// recently used half of the directory.
	l.dropSupersededPacks(dir, hexed)
	l.prunePacks(dir, limit)
	// Like a writer's release, a stored entry may push the store over its
	// budget; the oldest idle scopes make room.
	l.store.mu.Lock()
	_ = l.store.makeRoomLocked(0)
	l.store.mu.Unlock()
	l.store.scheduleTrashClean()
	l.store.queuePackFlush(&packFlush{store: l.store, scope: l.entry.key, hexed: hexed, size: info.Size(), pending: pending, target: target})
	return true, nil
}

// dropSupersededPacks removes the entries of snapshots the scope has left
// behind: every snapshot but the two newest it has seen. A response is
// keyed by the snapshot it was authorized under, so nothing asks for those
// entries again. Entries written before names carried a snapshot have no
// tag and stand in for the previous one until the next turn. spared names
// the key of an entry the caller just wrote: its generation is paid for
// and the requests waiting on it are about to read it, whatever snapshot
// it answers to. Caller holds the scope's pack mutex, so no other
// publisher touches the directory meanwhile; a reader still streaming a
// removed entry keeps its open file.
func (l *Lease) dropSupersededPacks(dir, spared string) {
	l.store.mu.Lock()
	current, previous := l.entry.snapshotCurrent, l.entry.snapshotPrevious
	l.store.mu.Unlock()
	if current == "" {
		return
	}
	files, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	type removed struct {
		hexed string
		size  int64
	}
	var gone []removed
	var bytes int64
	for _, file := range files {
		hexed, size, tag, _ := packFileName(file.Name())
		if hexed == "" || hexed == spared || file.IsDir() || tag == current || tag == previous {
			continue
		}
		if err := os.Remove(filepath.Join(dir, file.Name())); err == nil {
			gone = append(gone, removed{hexed, size})
			bytes += size
		}
	}
	if len(gone) == 0 {
		return
	}
	l.store.mu.Lock()
	for _, g := range gone {
		l.store.dropPackLocked(l.entry, g.hexed, g.size)
	}
	l.store.mu.Unlock()
	l.store.Git.Logger().Info("response pack cache superseded", "cache_key", l.entry.key, "entries", len(gone), "bytes", bytes)
}

// prunePacks removes stray staging files and the least recently served
// entries until the directory fits the budget. The lease guarantees no
// other publisher touches the directory meanwhile.
func (l *Lease) prunePacks(dir string, limit int64) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	type packed struct {
		path, hexed string
		size        int64
		accessed    time.Time
		indexed     bool
	}
	var total int64
	var packs []packed
	var staging []string
	// The directory is read before the store lock is taken: one stat per
	// entry must not hold the mutex every other scope's gate waits on.
	for _, entry := range entries {
		path := filepath.Join(dir, entry.Name())
		if entry.IsDir() {
			continue
		}
		p := packed{path: path}
		hexed, _, _, _ := packFileName(entry.Name())
		if hexed != "" {
			p.hexed = hexed
		} else if strings.HasSuffix(entry.Name(), stagingSuffix) {
			staging = append(staging, path)
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		p.size, p.accessed = info.Size(), info.ModTime()
		packs = append(packs, p)
		total += info.Size()
	}
	l.store.mu.Lock()
	for i := range packs {
		if indexed := l.entry.packs[packs[i].hexed]; indexed != nil {
			packs[i].accessed, packs[i].indexed = indexed.accessed, true
		}
	}
	l.store.mu.Unlock()
	// Oldest recency first. An entry outside the index was never served by
	// this process and is not reachable through it; it goes before any
	// indexed entry, oldest publish first.
	sort.Slice(packs, func(i, j int) bool {
		a, b := packs[i], packs[j]
		if a.indexed != b.indexed {
			return !a.indexed
		}
		if a.accessed.Equal(b.accessed) {
			return a.path < b.path
		}
		return a.accessed.Before(b.accessed)
	})
	for _, path := range staging {
		_ = os.Remove(path)
	}
	var evicted, evictedBytes int64
	var removed []packed
	for _, p := range packs {
		if total <= limit {
			break
		}
		if err := os.Remove(p.path); err == nil {
			total -= p.size
			evicted++
			evictedBytes += p.size
			removed = append(removed, p)
		}
	}
	if evicted == 0 {
		return
	}
	l.store.mu.Lock()
	for _, p := range removed {
		l.store.dropPackLocked(l.entry, p.hexed, p.size)
	}
	l.store.mu.Unlock()
	l.store.Git.Logger().Info("response pack cache pruned", "cache_key", l.entry.key, "entries_evicted", evicted,
		"evicted_bytes", evictedBytes, "remaining_bytes", total, "max_pack_cache_bytes", limit)
}

// stripPacksLocked drops the least recently served response packs of an
// idle scope until short bytes are free. Caller holds mu and has found the
// scope idle: no publisher holds its pack mutex then, and a flush still
// running for one of the entries finds it gone and leaves it alone. Both
// names of an entry go, the staging one first, so a flush renaming it in
// between leaves nothing behind. The removals run under the mutex, as an
// eviction's rename does: a scope holds a handful of packs, and this only
// runs when the budget is short.
func (s *Store) stripPacksLocked(e *entry, short int64) {
	type stored struct {
		hexed string
		pack  *packEntry
	}
	packs := make([]stored, 0, len(e.packs))
	for hexed, p := range e.packs {
		packs = append(packs, stored{hexed, p})
	}
	sort.Slice(packs, func(i, j int) bool {
		if packs[i].pack.accessed.Equal(packs[j].pack.accessed) {
			return packs[i].hexed < packs[j].hexed
		}
		return packs[i].pack.accessed.Before(packs[j].pack.accessed)
	})
	dir := s.packDir(e.key)
	var evicted int
	var bytes int64
	for _, p := range packs {
		if short <= 0 {
			break
		}
		published := filepath.Join(dir, packName(p.hexed, p.pack.size, p.pack.tag))
		_ = os.Remove(published + stagingSuffix)
		_ = os.Remove(published)
		s.dropPackLocked(e, p.hexed, p.pack.size)
		evicted++
		bytes += p.pack.size
		short -= p.pack.size
	}
	s.Git.Logger().Info("response pack cache evicted", "cache_key", e.key, "entries_evicted", evicted, "evicted_bytes", bytes)
}

func linkOrCopy(source, target string) error {
	if err := os.Link(source, target); err == nil {
		return nil
	}
	in, err := os.Open(source)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0600)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	if closeErr := out.Close(); err == nil {
		err = closeErr
	}
	return err
}

// packFlush is one published entry waiting for the flush that makes its
// data durable. One without a file flushes nothing: it only reports, when
// its turn comes, that every entry queued before it is done.
type packFlush struct {
	store *Store
	scope string
	hexed string
	size  int64
	// pending is the entry's file under the staging suffix, target its
	// published name.
	pending, target string
	// done is closed when the job ends.
	done chan struct{}
}

// flush makes a published entry durable: the file is synced where it
// serves, then renamed into its published name. Only the file this job
// synced is renamed — a generation published since took the name and has a
// flush of its own — and an entry that left the index meanwhile, by
// pruning or eviction, is left alone.
func (j *packFlush) flush() {
	if j.done != nil {
		defer close(j.done)
	}
	s := j.store
	if j.pending == "" {
		return
	}
	synced, err := flushPackFile(j.pending)
	if err != nil {
		if !os.IsNotExist(err) {
			logging.Failure(context.Background(), s.Git.Logger(), "response pack flush failed", err, slog.String("cache_key", j.scope))
		}
		return
	}
	s.mu.Lock()
	e := s.entries[j.scope]
	s.mu.Unlock()
	if e == nil {
		return
	}
	renamed := false
	e.packMu.Lock()
	if info, err := os.Lstat(j.pending); err == nil && os.SameFile(synced, info) {
		if err := os.Rename(j.pending, j.target); err == nil {
			renamed = true
			syncDirectory(filepath.Dir(j.target))
		} else if !os.IsNotExist(err) {
			logging.Failure(context.Background(), s.Git.Logger(), "response pack flush failed", err, slog.String("cache_key", j.scope))
		}
	}
	e.packMu.Unlock()
	if !renamed {
		return
	}
	s.mu.Lock()
	if s.entries[j.scope] == e {
		if p := e.packs[j.hexed]; p != nil && p.size == j.size {
			p.pending = false
		}
	}
	s.mu.Unlock()
}

// flushPackFile is how the flush worker syncs an entry. Tests replace it to
// make a flush fail.
var flushPackFile = syncFile

// syncFile flushes a file's data to the disk and reports what the file is
// on the disk, so a later rename can tell it from one published under the
// same name since.
func syncFile(path string) (os.FileInfo, error) {
	file, err := openForFlush(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	return info, file.Sync()
}

// syncDirectory makes a rename under dir durable. Where the system cannot
// sync a directory the rename still happened; a crash can only undo it,
// which costs the entry.
func syncDirectory(dir string) {
	if file, err := os.Open(dir); err == nil {
		_ = file.Sync()
		file.Close()
	}
}

// packFlushQueue bounds the entries waiting for their flush. Past it an
// entry stays published and not durable until the worker catches up.
const packFlushQueue = 256

// queuePackFlush hands a published entry to the flush worker. A full queue
// leaves it published and not durable: it serves, and the next start
// sweeps it.
func (s *Store) queuePackFlush(job *packFlush) {
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	if closed {
		return
	}
	select {
	case s.flushQueue <- job:
	default:
	}
}

// flushPacks is the worker behind queuePackFlush. Close closes the queue
// and waits for the jobs still in it, so a clean shutdown keeps every entry
// it published.
func (s *Store) flushPacks() {
	defer close(s.flushDone)
	for job := range s.flushQueue {
		if hold := holdPackFlush; hold != nil {
			hold()
		}
		job.flush()
	}
}
