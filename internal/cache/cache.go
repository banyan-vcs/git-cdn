package cache

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gitlab.com/banyan-vcs/git-cdn/internal/histogram"
	"gitlab.com/banyan-vcs/git-cdn/internal/logging"
	"gitlab.com/banyan-vcs/git-cdn/internal/nativegit"
	"gitlab.com/banyan-vcs/git-cdn/internal/protocol"
)

type Store struct {
	Root          string
	Tmp           string
	Git           *nativegit.Runner
	lock          *os.File
	mu            sync.Mutex
	entries       map[string]*entry
	maxBytes      atomic.Int64
	usedBytes     int64
	reservedBytes int64
	packCache     atomic.Int64
	// hydrationDuration is how long the hydrations that fetched objects
	// took; maintenanceDuration how long each finished repack, collection
	// and bitmap step took, by kind.
	hydrationDuration   histogram.Histogram
	maintenanceDuration histogram.Group
	// minFreeDisk is the free space the cache volume must keep, zero for
	// none; diskLowState remembers whether the last check found the volume
	// below it, so that each transition is logged once.
	minFreeDisk  atomic.Int64
	diskLowState atomic.Bool
	evictions    uint64
	evictedBytes uint64
	evicted      uint64
	// trash lists evicted repository directories moved under Tmp for
	// deletion outside mu; cleaning marks the background cleaner running.
	trash    []string
	cleaning bool
	// hydrationBackoffs remembers, per scope key, hydrations that failed.
	hydrationBackoffs Backoffs
	// siteRequests counts the fetches served per site since the process
	// started; the scopes themselves are counted through their entries.
	siteRequests map[string]int64
	outbound     Outbound
	repack       RepackOptions
	repackQueue  chan string
	maintenance  context.Context
	cancel       context.CancelFunc
	workers      sync.WaitGroup
	// flushQueue carries published response packs to the flush that makes
	// their data durable; flushDone is closed once that worker has exited.
	flushQueue    chan *packFlush
	flushDone     chan struct{}
	closeOnce     sync.Once
	closeErr      error
	closed        bool
	repacks       uint64
	repackFailed  uint64
	repackSkipped uint64
	gcs           uint64
	gcFailed      uint64
	gcSkipped     uint64
	bitmaps       uint64
	bitmapFailed  uint64
	bitmapSkipped uint64
	reconciles    uint64
	rootsRetired  uint64
}

// scopeDir is the directory of the scope key: its repository, its
// response packs and its records.
func (s *Store) scopeDir(key string) string {
	return filepath.Join(s.Root, "repos", key)
}

// repoDir is the object repository of the scope key.
func (s *Store) repoDir(key string) string {
	return filepath.Join(s.scopeDir(key), "repo.git")
}

func Open(root string, git *nativegit.Runner, maxBytes int64, options ...RepackOptions) (*Store, error) {
	if maxBytes <= 0 {
		return nil, errCacheLimit
	}
	root, err := filepath.Abs(root)
	if err != nil || strings.ContainsAny(root, "\r\n") {
		return nil, fmt.Errorf("invalid cache directory")
	}
	if err := os.MkdirAll(root, 0700); err != nil {
		return nil, err
	}
	lock, err := lockDirectory(filepath.Join(root, ".lock"))
	if err != nil {
		return nil, err
	}
	s := &Store{Root: root, Tmp: filepath.Join(root, "tmp"), Git: git, lock: lock, entries: make(map[string]*entry), hydrationBackoffs: NewBackoffs(hydrationBackoffSources)}
	s.maxBytes.Store(maxBytes)
	s.repack = RepackOptions{PackThreshold: 32, Timeout: 2 * time.Minute}
	if len(options) > 0 {
		s.repack = options[0]
	}
	if s.repack.GCInterval == 0 {
		s.repack.GCInterval = 24 * time.Hour
	}
	if s.repack.BitmapMinPack <= 0 {
		s.repack.BitmapMinPack = defaultBitmapMinPack
	}
	if s.repack.GCRetention == 0 {
		s.repack.GCRetention = MinimumGCRetention
	}
	// A full cruft repack is far heavier than a geometric one; without an
	// explicit GC deadline it shares the repack's.
	if s.repack.GCTimeout <= 0 {
		s.repack.GCTimeout = s.repack.Timeout
	}
	if s.repack.PackThreshold < 2 || s.repack.Timeout <= 0 || s.repack.GCInterval <= 0 || s.repack.GCRetention < MinimumGCRetention {
		s.Close()
		return nil, fmt.Errorf("invalid repack options")
	}
	if err = ensureDirectory(s.Tmp); err != nil {
		s.Close()
		return nil, err
	}
	// The directory lock excludes live requests while removing files left by a crash.
	files, err := os.ReadDir(s.Tmp)
	if err == nil {
		for _, file := range files {
			if err = os.RemoveAll(filepath.Join(s.Tmp, file.Name())); err != nil {
				break
			}
		}
	}
	if err != nil {
		s.Close()
		return nil, err
	}
	if err := s.loadEntries(); err != nil {
		s.Close()
		return nil, err
	}
	if err := s.makeRoomLocked(0); err != nil {
		s.Close()
		return nil, err
	}
	s.scheduleTrashClean()
	git.Logger().Info("cache store opened", "cache_bytes", s.usedBytes, "max_cache_bytes", s.maxBytes.Load(), "repository_count", len(s.entries),
		"eviction_count", s.evictions, "evicted_bytes", s.evictedBytes)
	s.flushQueue = make(chan *packFlush, packFlushQueue)
	s.flushDone = make(chan struct{})
	go s.flushPacks()
	if git != nil {
		s.maintenance, s.cancel = context.WithCancel(context.Background())
		s.repackQueue = make(chan string, 64)
		s.workers.Add(1)
		for _, e := range s.entries {
			s.queueRepackLocked(e, true)
		}
		go s.maintain()
	}
	return s, nil
}

func (s *Store) Close() error {
	s.closeOnce.Do(func() {
		// Flag closure under mu so a Reconcile racing this Close either
		// registers in workers before the Wait below or returns at once.
		s.mu.Lock()
		s.closed = true
		s.mu.Unlock()
		if s.cancel != nil {
			s.cancel()
		}
		// Join the maintenance worker and every in-flight reconciliation
		// goroutine: their git children are killed by the cancel above and
		// waited for, so no writes land in the cache directory afterwards.
		s.workers.Wait()
		// Published response packs still waiting for their flush are made
		// durable before the directory lock goes: a clean shutdown keeps them.
		if s.flushQueue != nil {
			close(s.flushQueue)
			<-s.flushDone
		}
		// Persist suppressed recency stamps so a clean shutdown leaves the
		// true last-touch ordering for the next start.
		type stamp struct {
			key string
			at  time.Time
		}
		var due []stamp
		s.mu.Lock()
		for _, e := range s.entries {
			if e.accessDirty && e.size > 0 {
				e.accessDirty = false
				due = append(due, stamp{key: e.key, at: e.accessed})
			}
		}
		s.mu.Unlock()
		for _, item := range due {
			s.flushAccess(s.scopeDir(item.key), item.at, true)
		}
		s.closeErr = s.lock.Close()
	})
	return s.closeErr
}

func (s *Store) Key(identity string) string {
	identityHash := sha256.Sum256([]byte(identity))
	return hex.EncodeToString(identityHash[:])
}

// SetPackCacheBytes configures the per-repository response-pack budget.
// Zero disables response-pack caching; it must be set before serving.
func (s *Store) SetPackCacheBytes(limit int64) {
	if limit < 0 {
		limit = 0
	}
	s.packCache.Store(limit)
}

// PackCacheBytes reports the configured per-repository response-pack budget.
func (s *Store) PackCacheBytes() int64 { return s.packCache.Load() }

type Lease struct {
	Dir   string
	store *Store
	entry *entry
	// shared marks a reader lease: it excludes concurrent writers but not
	// other readers, and it never mutates repository state.
	shared bool
	// gated says the lease holds its gate now. A staged maintenance step
	// lets go of the exclusive gate while Git works in its staging copy and
	// takes it back to install; one that fails before that releases ungated.
	gated bool
}

// Acquire takes the exclusive repository lease for key. Hydration, ref
// reconciliation and maintenance writers require it.
func (s *Store) Acquire(ctx context.Context, key string) (*Lease, error) {
	return s.acquire(ctx, key, false)
}

// AcquireShared takes a reader lease for key. Concurrent readers run in
// parallel; writers wait until the last reader releases.
func (s *Store) AcquireShared(ctx context.Context, key string) (*Lease, error) {
	return s.acquire(ctx, key, true)
}

func (s *Store) acquire(ctx context.Context, key string, shared bool) (*Lease, error) {
	if !digest(key) {
		return nil, fmt.Errorf("invalid cache key")
	}
	s.mu.Lock()
	e := s.entries[key]
	if e == nil {
		e = newEntry(key)
		s.entries[key] = e
	}
	// Waiting callers also pin the entry so eviction cannot replace their gate.
	e.users++
	if !shared {
		e.writers++
	}
	for !e.gateReady(shared) {
		// Only a caller that is still waiting preempts long maintenance.
		// One that already timed out or lost its client leaves the
		// repack, GC or reconciliation it would have cancelled alone.
		if ctx.Err() != nil {
			s.unpinWaiter(e, shared)
			s.mu.Unlock()
			return nil, ctx.Err()
		}
		// A waiting request preempts long maintenance: cancel it so the
		// queued reader or writer can proceed; maintenance retries later.
		if cancel := e.cancelMaint; cancel != nil {
			cancel()
		}
		changed := e.changed
		s.mu.Unlock()
		select {
		case <-changed:
			s.mu.Lock()
		case <-ctx.Done():
			s.mu.Lock()
			s.unpinWaiter(e, shared)
			s.mu.Unlock()
			return nil, ctx.Err()
		}
	}
	e.takeGate(shared)
	e.accessed = time.Now()
	s.mu.Unlock()
	return &Lease{Dir: s.repoDir(key), store: s, entry: e, shared: shared, gated: true}, nil
}

// unpinWaiter releases a caller that waited for the gate and gave up.
// Caller holds Store.mu.
func (s *Store) unpinWaiter(e *entry, shared bool) {
	if !shared {
		e.writers--
	}
	e.users--
	if e.users == 0 && e.size == 0 {
		delete(s.entries, e.key)
	}
}

// reconcileHold is a test seam that pauses a reconciliation goroutine after
// it takes its lease, so tests can observe Close joining it deterministically.
// reconcileCommitHold pauses one that is about to write its refs, past the
// point where a queued request can still cancel it.
var (
	reconcileHold       func()
	reconcileCommitHold func()
)

// ReconcileIdleWait bounds how long a scheduled reconciliation waits for its
// scope to go idle before it gives up and leaves the trigger due. Tests
// shorten it.
var ReconcileIdleWait = 2 * time.Second

// Reconcile refreshes the scope's storage refs to snapshot on a background
// exclusive lease. It never blocks or fails the caller; reconciliation
// catches up on the next trigger when the lease or the store is gone. The
// goroutine joins the store's workers, so Close waits for a reconciliation
// still holding its lease instead of racing its writes with removal of the
// cache directory. Triggers are debounced — the snapshot fingerprint must
// drift from the last applied one, or hydrations must accumulate — and the
// lease is taken only while the scope is completely idle, so reconciliation
// never queues behind (and blocks) fresh readers; a queued request can also
// preempt it through the maintenance cancellation hook.
//
// One run waits per scope at most, and it applies the newest snapshot asked
// for by the time it holds the lease. A trigger arriving while it waits
// only replaces that snapshot, so every locally served request can arm the
// reconciliation — response-pack hits included — without stacking a run per
// request. A request arms it before it releases the scope, so a run a
// request preempted finds that request's snapshot and never reapplies the
// older one it was started for.
func (s *Store) Reconcile(key string, snapshot protocol.Snapshot) {
	fp := snapshot.Fingerprint()
	s.mu.Lock()
	e := s.entries[key]
	// Whichever way the gates below fall, the scope has seen this snapshot:
	// a warm hit alone can be what tells that the response packs of an
	// older one are superseded.
	if e != nil {
		s.observeSnapshotLocked(e, snapshot)
	}
	if e == nil || e.size == 0 || s.closed || s.Git == nil || s.maintenance == nil {
		s.mu.Unlock()
		return
	}
	if fp == e.reconcileFP && e.hydrateSince < reconcileHydrationDelta {
		s.mu.Unlock()
		return
	}
	if !e.reconcile.Due(time.Now()) {
		s.mu.Unlock()
		return
	}
	e.reconcileWant = snapshot
	if e.reconcileWaiting {
		s.mu.Unlock()
		return
	}
	e.reconcileWaiting = true
	s.workers.Add(1)
	s.mu.Unlock()
	go s.reconcile(key, e)
}

// reconcile is the background run Reconcile starts. It keeps applying the
// scope's newest wanted snapshot until one of them is the last asked for,
// the scope stays busy, or three attempts were preempted: a scope under
// constant traffic keeps its trigger due, and the next request served arms
// it again.
func (s *Store) reconcile(key string, e *entry) {
	defer s.workers.Done()
	for attempt := 1; ; attempt++ {
		busy := false
		ctx, cancel := context.WithTimeout(s.maintenance, time.Minute)
		lease := s.acquireIdle(key, e, cancel)
		if lease == nil {
			busy = true
			cancel()
		} else {
			if hold := reconcileHold; hold != nil {
				hold()
			}
			s.mu.Lock()
			snapshot := e.reconcileWant
			s.mu.Unlock()
			ctx = logging.WithLogger(ctx, s.Git.Logger().With("operation", "reconcile"))
			logging.Logger(ctx, s.Git.Logger()).DebugContext(ctx, "cache reconciliation started", "cache_key", key, "attempt", attempt)
			err := lease.SyncRefs(ctx, snapshot)
			preempted := ctx.Err() == context.Canceled
			cancel()
			s.mu.Lock()
			e.cancelMaint = nil
			// A foreground request cancels reconciliation to make progress.
			// Its newer snapshot must not inherit failure backoff from that cancellation.
			if err != nil && !preempted {
				e.reconcile.Fail(time.Now(), reconcileFailureBackoff, reconcileFailureBackoff)
			}
			s.mu.Unlock()
			lease.Release()
		}
		s.mu.Lock()
		// A request that asked for another snapshot while this run waited or
		// ran found the scope's run already here and started none, so the
		// newest snapshot is this run's to apply.
		done := busy || attempt >= 3 || e.reconcileFP == e.reconcileWant.Fingerprint() || !e.reconcile.Due(time.Now()) || s.closed || s.entries[key] != e
		if done {
			e.reconcileWaiting = false
		}
		s.mu.Unlock()
		if done {
			return
		}
		// Preempted by a queued request: give it time to finish before
		// waiting for the scope to go idle again.
		time.Sleep(100 * time.Millisecond)
	}
}

// acquireIdle takes the exclusive gate for background reconciliation only
// when the scope is completely idle — no readers, writers or waiters — and
// registers maintenance preemption so a queued request cancels the work
// instead of waiting behind it. A busy scope keeps the trigger due, and the
// next request retries. The brief retry loop absorbs the microseconds in
// which the spawning request path has not yet released its own lease.
func (s *Store) acquireIdle(key string, e *entry, cancel context.CancelFunc) *Lease {
	deadline := time.Now().Add(ReconcileIdleWait)
	for {
		s.mu.Lock()
		if s.closed || s.entries[key] != e {
			s.mu.Unlock()
			return nil
		}
		if e.users == 0 && !e.writer && e.readers == 0 {
			e.users++
			e.writer = true
			e.cancelMaint = cancel
			s.mu.Unlock()
			return &Lease{Dir: s.repoDir(key), store: s, entry: e, gated: true}
		}
		s.mu.Unlock()
		if time.Now().After(deadline) {
			return nil
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// scope makes the Git processes of ctx run in the control group of this
// lease's repository. Without control groups it is the same context. A
// store built without a Git runner — tests drive stages without Git —
// confines nothing.
func (l *Lease) scope(ctx context.Context) context.Context {
	if l.store.Git == nil || !l.store.Git.Confined() {
		return ctx
	}
	return nativegit.ForScope(ctx, l.entry.key)
}

// Release gives up the lease. A lease that served a request releases like a
// foreground holder; see release.
func (l *Lease) Release() {
	l.release(true)
}

// Pin marks the scope for key as in use without holding its gate, so
// eviction cannot remove it while the caller streams its files. The
// returned function releases the pin and refreshes scope recency; it is
// nil when the scope is absent, in which case there is nothing to protect
// and the caller falls back to the gated path.
func (s *Store) Pin(key string) func() {
	if !digest(key) {
		return nil
	}
	s.mu.Lock()
	e := s.entries[key]
	if e == nil {
		s.mu.Unlock()
		return nil
	}
	e.users++
	e.accessed = time.Now()
	s.mu.Unlock()
	return func() {
		s.mu.Lock()
		e.users--
		e.accessed = time.Now()
		at := e.accessed
		flush := e.claimAccessFlushLocked(at)
		if e.users == 0 && e.size == 0 {
			delete(s.entries, e.key)
			_ = os.Remove(s.scopeDir(e.key))
		}
		s.mu.Unlock()
		s.flushAccess(s.scopeDir(e.key), at, flush)
	}
}

// claimAccessFlushLocked reports whether the persisted recency stamp is
// due and reserves the flush so concurrent releases do not duplicate it.
// A suppressed flush marks the entry dirty: within a process LRU uses the
// in-memory timestamp, and Close persists dirty stamps so a clean restart
// still sees the true last-touch ordering. Caller holds Store.mu.
func (e *entry) claimAccessFlushLocked(now time.Time) bool {
	if e.size <= 0 {
		return false
	}
	if now.Sub(e.accessFlushed) < accessFlushInterval {
		e.accessDirty = true
		return false
	}
	e.accessFlushed = now
	e.accessDirty = false
	return true
}

// flushAccess persists a recency stamp outside the store mutex: the file
// is last-writer-wins per scope, and holding the global lock across disk
// writes serialized every concurrent response.
func (s *Store) flushAccess(dir string, at time.Time, due bool) {
	if !due {
		return
	}
	access := filepath.Join(dir, ".access")
	if err := os.WriteFile(access, nil, 0600); err == nil {
		_ = os.Chtimes(access, at, at)
	}
}

// release gives up the lease. A foreground holder — a request, or a
// reconciliation a request armed — makes its scope a candidate for
// maintenance and has its recency refreshed: the scope was just in use. A
// maintenance holder does neither, so a failed or idle geometric repack is
// not requeued at once and does not mask how long the scope has been idle.
func (l *Lease) release(foreground bool) {
	s := l.store
	e := l.entry
	now := time.Now()
	// Writers rescan their scope while still holding its exclusive gate,
	// before taking the global mutex, so the walk does not block every
	// other scope's gate operations. Readers skip the rescan; nothing they
	// do changes the scope's object packs. Neither does a maintenance step
	// that failed while ungated.
	var measured scopeMeasure
	haveSize := false
	if l.gated && !l.shared {
		if m, err := measureScope(filepath.Dir(l.Dir)); err == nil {
			measured, haveSize = m, true
		}
	}
	s.mu.Lock()
	if foreground {
		e.accessed = now
	}
	if haveSize {
		s.applyMeasureLocked(e, measured)
	}
	// Claim after the size update: a writer's first release publishes the
	// scope size, and that release must also stamp recency.
	flush := false
	if foreground {
		flush = e.claimAccessFlushLocked(now)
	}
	if l.gated {
		e.dropGate(l.shared)
		e.signalGate()
	}
	e.users--
	// Any overage from interrupted metadata writes is reclaimed when leases end.
	_ = s.makeRoomLocked(0)
	if e.users == 0 && e.size == 0 {
		delete(s.entries, e.key)
		_ = os.Remove(filepath.Dir(l.Dir))
	}
	if foreground && e.users == 0 && s.entries[e.key] == e {
		s.queueRepackLocked(e, false)
	}
	s.mu.Unlock()
	s.flushAccess(filepath.Dir(l.Dir), now, flush)
	s.scheduleTrashClean()
}
