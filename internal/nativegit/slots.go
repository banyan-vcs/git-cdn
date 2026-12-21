package nativegit

import (
	"context"
	"slices"
	"sync"
)

// bulkCommands hold their slot for seconds or minutes on behalf of hydration
// or maintenance. What a request waits on — rev-list, cat-file, upload-pack
// — is short beside them, and must not queue behind four fetches.
var bulkCommands = []string{"fetch", "index-pack", "repack", "prune", "commit-graph", "multi-pack-index"}

func bulkCommand(args []string) bool { return slices.Contains(bulkCommands, commandName(args)) }

// slots is the process limit of a Runner. A bulk command takes a slot only
// while one more stays free for the others, so a limit of four runs three
// fetches and leaves the fourth slot to the request that arrives meanwhile;
// with no bulk command waiting, every slot is in use. A freed slot goes to
// a waiting short command first, whatever order the waiters came in. A
// limit of one reserves nothing.
type slots struct {
	free      int
	bulk      int
	bulkLimit int
	waiters   []*slotWaiter
	mu        sync.Mutex
}

type slotWaiter struct {
	bulk    bool
	granted bool
	ready   chan struct{}
}

func newSlots(limit int) *slots {
	return &slots{free: limit, bulkLimit: max(limit-1, 1)}
}

// acquire holds a slot until the returned function is called. A context that
// ends first returns its error; a slot granted in that moment goes back.
func (s *slots) acquire(ctx context.Context, bulk bool) (func(), error) {
	s.mu.Lock()
	if s.takeLocked(bulk) {
		s.mu.Unlock()
		return func() { s.release(bulk) }, nil
	}
	waiter := &slotWaiter{bulk: bulk, ready: make(chan struct{})}
	s.waiters = append(s.waiters, waiter)
	s.mu.Unlock()
	select {
	case <-waiter.ready:
		return func() { s.release(bulk) }, nil
	case <-ctx.Done():
		s.mu.Lock()
		if waiter.granted {
			s.releaseLocked(bulk)
		} else {
			s.waiters = slices.DeleteFunc(s.waiters, func(other *slotWaiter) bool { return other == waiter })
		}
		s.mu.Unlock()
		return nil, ctx.Err()
	}
}

// takeLocked takes a slot for a command of the class, and reports whether
// the limit and the reserve allow one.
func (s *slots) takeLocked(bulk bool) bool {
	if s.free == 0 || (bulk && s.bulk >= s.bulkLimit) {
		return false
	}
	s.free--
	if bulk {
		s.bulk++
	}
	return true
}

func (s *slots) release(bulk bool) {
	s.mu.Lock()
	s.releaseLocked(bulk)
	s.mu.Unlock()
}

func (s *slots) releaseLocked(bulk bool) {
	s.free++
	if bulk {
		s.bulk--
	}
	// The waiting short commands first; a bulk waiter that cannot be
	// admitted ends the pass, since the reason holds for the rest.
	for _, class := range []bool{false, true} {
		for i := 0; i < len(s.waiters); {
			waiter := s.waiters[i]
			if waiter.bulk != class {
				i++
				continue
			}
			if !s.takeLocked(class) {
				return
			}
			s.waiters = slices.Delete(s.waiters, i, i+1)
			waiter.granted = true
			close(waiter.ready)
		}
	}
}
