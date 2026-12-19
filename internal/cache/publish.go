package cache

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// replaceFile moves source over target. On Windows, Git publishes pack
// files and auxiliary metadata read-only and os.Rename refuses to overwrite
// a read-only target, so a failed rename clears the read-only bit and
// retries. Callers hold the scope's exclusive gate so no reader observes
// the change. The target is not unlinked first: where a deletion waits
// for the last handle to close, a retry that then failed would have taken
// the old file with it.
func replaceFile(source, target string) error {
	err := os.Rename(source, target)
	if err == nil || runtime.GOOS != "windows" {
		return err
	}
	_ = os.Chmod(target, 0600)
	return os.Rename(source, target)
}

func (l *Lease) fetchBounded(ctx context.Context, stage string, env map[string]string, args ...string) error {
	return l.runBounded(ctx, stage, func(ctx context.Context) error { return l.store.Git.Run(ctx, stage, nil, io.Discard, env, args...) })
}

func (l *Lease) runBounded(ctx context.Context, stage string, run func(context.Context) error) error {
	ctx = l.scope(ctx)
	// The ceiling is sampled at every check, not captured: a reload moves
	// it, and that must reach a stage that is already running.
	ceiling := func() int64 { return l.store.maxBytes.Load() }
	size, err := directorySize(stage)
	if err != nil {
		return err
	}
	if size > ceiling() {
		return ErrCapacity
	}
	err = watchGrowth(ctx, l.store.floorReached, ceiling, func() (int64, error) { return directorySize(stage) }, run)
	if err != nil {
		return err
	}
	// A fetch that wrote fast and finished between two samples is judged
	// the same way at exit.
	if err := l.store.floorReached(); err != nil {
		return err
	}
	size, err = directorySize(stage)
	if err != nil {
		return err
	}
	if size > ceiling() {
		return ErrCapacity
	}
	return nil
}

// watchGrowth runs work under a context it cancels, with the reason as the
// cause, when measure fails, reports more bytes than limit, or stop returns
// an error. All three are read at every sample, so a limit a reload moves and
// a floor the volume crosses reach a stage that is already running. A Git
// child exits with its context, so nothing keeps growing after that; the
// samples run four times a second because a fetch can write fast.
func watchGrowth(ctx context.Context, stop func() error, limit func() int64, measure func() (int64, error), work func(context.Context) error) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	done, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		ticker := time.NewTicker(200 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
				if cause := stop(); cause != nil {
					cancel(cause)
					return
				}
				size, err := measure()
				if err != nil {
					cancel(err)
					return
				}
				if size > limit() {
					cancel(ErrCapacity)
					return
				}
			}
		}
	}()
	err := work(ctx)
	close(done)
	<-stopped
	if cause := context.Cause(ctx); cause != nil {
		return cause
	}
	return err
}

// publish installs what hydration fetched in stage beside the existing
// objects, or the whole staging repository when the scope is new, names
// the roots, and checks the result: with the refs a full walk verified
// before the fetch, the check covers what the roots add to them, as the
// check in staging did. The caller holds the scope's exclusive gate.
func (l *Lease) publish(ctx context.Context, stage string, roots []string, exists bool, verified []string) error {
	ctx = l.scope(ctx)
	if !exists {
		size, err := directorySize(stage)
		if err != nil {
			return err
		}
		r, err := l.reserve(size)
		if err != nil {
			return err
		}
		defer r.release()
		return os.Rename(stage, l.Dir)
	}
	files, err := os.ReadDir(filepath.Join(stage, "objects", "pack"))
	if err != nil {
		return err
	}
	type install struct{ source, target string }
	var installs []install
	var additional int64
	for _, suffix := range []string{".pack", ".idx", ".rev"} {
		for _, file := range files {
			if !strings.HasSuffix(file.Name(), suffix) {
				continue
			}
			source := filepath.Join(stage, "objects", "pack", file.Name())
			target := filepath.Join(l.Dir, "objects", "pack", file.Name())
			info, err := file.Info()
			if err != nil {
				return err
			}
			additional += info.Size()
			old, err := os.Stat(target)
			if err == nil {
				additional -= old.Size()
			} else if !os.IsNotExist(err) {
				return err
			}
			installs = append(installs, install{source, target})
		}
	}
	var updates strings.Builder
	writes := make([]string, 0, len(roots))
	for _, root := range roots {
		fmt.Fprintf(&updates, "update refs/cache/roots/%s %s\n", root, root)
		writes = append(writes, "refs/cache/roots/"+root)
	}
	if updates.Len() > 0 {
		budget, err := refUpdateBudget(l.Dir, updates.Len())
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
	for _, file := range installs {
		if err := replaceFile(file.source, file.target); err != nil {
			return err
		}
	}
	if err := clearStaleRefWrites(l.Dir, writes); err != nil {
		return err
	}
	if err := l.store.Git.Run(ctx, l.Dir, strings.NewReader(updates.String()), io.Discard, nil, "update-ref", "--stdin"); err != nil {
		return err
	}
	if err := l.walk(ctx, l.Dir, roots, verified); err != nil {
		return fmt.Errorf("published roots have incomplete dependencies")
	}
	return nil
}
