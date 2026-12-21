package cache

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"gitlab.com/banyan-vcs/git-cdn/internal/logging"
	"gitlab.com/banyan-vcs/git-cdn/internal/protocol"
)

func upstreamRef(name string) string {
	return "refs/cache/upstream/" + strings.TrimPrefix(name, "refs/")
}

// SyncRefs consumes the unprefixed, fresh upstream snapshot. Only complete
// objects already cached are retained; uncached branches are never hydrated by
// reconciliation. Storage refs remain separate from every client's ref view.
func (l *Lease) SyncRefs(ctx context.Context, snapshot protocol.Snapshot) (err error) {
	ctx = l.scope(ctx)
	started := time.Now()
	changed := false
	retired := 0
	ctx = logging.WithLogger(ctx, logging.Logger(ctx, l.store.Git.Logger()).With("cache_key", l.entry.key))
	defer func() {
		attrs := []slog.Attr{slog.Int("ref_count", len(snapshot.Refs)),
			slog.Bool("changed", changed), slog.Int("roots_retired", retired), slog.Int64("duration_ms", time.Since(started).Milliseconds())}
		if err != nil {
			logging.Failure(ctx, l.store.Git.Logger(), "cache refs reconciliation failed", err, attrs...)
		} else {
			level := slog.LevelDebug
			if changed {
				level = slog.LevelInfo
			}
			logging.Logger(ctx, l.store.Git.Logger()).LogAttrs(ctx, level, "cache refs reconciled", attrs...)
		}
	}()
	if !snapshot.ObservedAt.IsZero() && snapshot.ObservedAt.Before(l.entry.refsObservedAt) {
		return nil
	}
	wanted := make(map[string]bool)
	for _, ref := range snapshot.Refs {
		wanted[ref.OID] = true
		if ref.Peeled != "" {
			wanted[ref.Peeled] = true
		}
	}
	var candidates []string
	for oid := range wanted {
		candidates = append(candidates, oid)
	}
	sort.Strings(candidates)
	present := make(map[string]bool)
	if len(candidates) > 0 {
		output, err := l.store.Git.Output(ctx, l.Dir, strings.Join(candidates, "\n")+"\n", "cat-file", "--batch-check=%(objectname) %(objecttype)")
		if err != nil {
			return err
		}
		var roots []string
		for _, line := range strings.Split(strings.TrimSpace(string(output)), "\n") {
			fields := strings.Fields(line)
			if len(fields) != 2 || !wanted[fields[0]] {
				return fmt.Errorf("invalid cached object response")
			}
			if fields[1] != "missing" {
				roots = append(roots, fields[0])
			}
		}
		if l.complete(ctx, roots, false) {
			for _, root := range roots {
				present[root] = true
			}
		} else {
			for _, root := range roots {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				if l.complete(ctx, []string{root}, false) {
					present[root] = true
				}
			}
		}
	}
	desired := make(map[string]string)
	head := "ref: refs/cache/upstream/unborn\n"
	for _, ref := range snapshot.Refs {
		if ref.Name == "HEAD" {
			if strings.HasPrefix(ref.Symref, "refs/") {
				head = "ref: " + upstreamRef(ref.Symref) + "\n"
			} else if present[ref.OID] {
				head = ref.OID + "\n"
			}
		} else if present[ref.OID] {
			desired[upstreamRef(ref.Name)] = ref.OID
		}
	}
	for oid := range present {
		desired["refs/cache/roots/"+oid] = oid
	}
	current, err := l.store.Git.Output(ctx, l.Dir, "", "for-each-ref", "--format=%(refname) %(objectname)")
	if err != nil {
		return err
	}
	var stored []struct{ name, oid string }
	for _, line := range strings.Split(strings.TrimSpace(string(current)), "\n") {
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 2 {
			return fmt.Errorf("invalid cached ref")
		}
		stored = append(stored, struct{ name, oid string }{fields[0], fields[1]})
	}
	// Roots leaving the advertised set retire into the grace period; the
	// count feeds the retirement metric.
	retained, err := readRetention(l.Dir)
	if err != nil {
		return err
	}
	for oid := range retained {
		if present[oid] {
			delete(retained, oid)
		} else {
			desired[retainedPrefix+oid] = oid
		}
	}
	// Preserve dropped root closures independently of the upstream ref names.
	for _, ref := range stored {
		if present[ref.oid] {
			continue
		}
		if strings.HasPrefix(ref.name, retainedPrefix) || strings.HasPrefix(ref.name, "refs/cache/roots/") || strings.HasPrefix(ref.name, "refs/cache/upstream/") {
			if retained[ref.oid] == 0 {
				retained[ref.oid] = time.Now().UnixNano()
			}
			desired[retainedPrefix+ref.oid] = ref.oid
			if strings.HasPrefix(ref.name, "refs/cache/roots/") {
				retired++
			}
		}
	}
	retentionData, err := json.Marshal(retained)
	if err != nil {
		return err
	}
	previousRetention, err := os.ReadFile(filepath.Join(l.Dir, retentionFile))
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	var updates strings.Builder
	var additional int64
	// names ends up holding every reference the transaction writes.
	var names []string
	for _, ref := range stored {
		if oid, ok := desired[ref.name]; ok {
			if oid == ref.oid {
				delete(desired, ref.name)
				continue
			}
		} else {
			fmt.Fprintf(&updates, "delete %s %s\n", ref.name, ref.oid)
			names = append(names, ref.name)
		}
	}
	for name := range desired {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if oid, ok := desired[name]; ok {
			fmt.Fprintf(&updates, "update %s %s\n", name, oid)
		}
	}
	oldHead, err := l.store.Git.Head(ctx, l.Dir)
	if err != nil {
		return err
	}
	retentionChanged := string(previousRetention) != string(retentionData)
	if retentionChanged {
		additional += int64(len(retentionData))
	}
	if updates.Len() == 0 && oldHead == head && !retentionChanged {
		l.entry.refsObservedAt = snapshot.ObservedAt
		l.recordReconcile(snapshot, retired)
		l.retireSupersededPacks()
		return nil
	}
	// The walks above are preemptible: a request that queues behind them
	// cancels them and the trigger stays due. The transaction is not. From
	// here such a request waits the milliseconds it takes instead of
	// having the walks done again. The hook is cleared under the store
	// lock, where a waiting request would have called it, and a
	// cancellation that already happened is seen the same way.
	l.store.mu.Lock()
	l.entry.cancelMaint = nil
	err = ctx.Err()
	l.store.mu.Unlock()
	if err != nil {
		return err
	}
	if hold := reconcileCommitHold; hold != nil {
		hold()
	}
	if updates.Len() > 0 || oldHead != head {
		recordBytes := updates.Len()
		if oldHead != head {
			recordBytes += len(head)
		}
		budget, err := refUpdateBudget(l.Dir, recordBytes)
		if err != nil {
			return err
		}
		additional += budget
	}
	r, err := l.reserve(additional)
	if err != nil {
		return err
	}
	defer r.release()
	// Persist timestamps before installing grace refs; interrupted updates can
	// never create a grace ref with an accidentally old/missing age.
	if retentionChanged {
		if err := atomicFile(l.Dir, retentionFile, retentionData); err != nil {
			return err
		}
	}
	if err := clearStaleRefWrites(l.Dir, names); err != nil {
		return err
	}
	if updates.Len() > 0 {
		if err := l.store.Git.Run(ctx, l.Dir, strings.NewReader(updates.String()), io.Discard, nil, "update-ref", "--stdin"); err != nil {
			return err
		}
	}
	if oldHead != head {
		if err := l.store.Git.SetHead(ctx, l.Dir, head); err != nil {
			return err
		}
	}
	l.entry.refsObservedAt = snapshot.ObservedAt
	l.recordReconcile(snapshot, retired)
	l.store.mu.Lock()
	l.entry.writes++
	l.store.mu.Unlock()
	l.retireSupersededPacks()
	changed = true
	return nil
}

// retireSupersededPacks drops the response packs of snapshots older than
// the two the scope has seen last. Reconciliation runs when the scope is
// idle, which is the only chance for a repository that keeps serving warm
// hits and stores nothing new.
func (l *Lease) retireSupersededPacks() {
	l.entry.packMu.Lock()
	defer l.entry.packMu.Unlock()
	l.dropSupersededPacks(l.packDir(), "")
}

// recordReconcile marks the snapshot as applied for trigger debouncing and
// counts the roots retired into the retention grace period. The caller has
// finished its ref transaction; this takes the store lock briefly.
func (l *Lease) recordReconcile(snapshot protocol.Snapshot, retired int) {
	l.store.mu.Lock()
	l.store.observeSnapshotLocked(l.entry, snapshot)
	l.entry.reconcileFP = snapshot.Fingerprint()
	l.entry.hydrateSince = 0
	l.entry.reconcile.Reset()
	l.store.reconciles++
	l.store.rootsRetired += uint64(retired)
	l.store.mu.Unlock()
}
