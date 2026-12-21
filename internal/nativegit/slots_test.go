package nativegit

import (
	"context"
	"io"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestBulkCommandsAreTheLongOnes(t *testing.T) {
	for _, args := range [][]string{
		{"-c", "protocol.version=2", "fetch", "--no-tags", "--stdin", "origin"},
		{"index-pack", "--fix-thin", "--strict"},
		{"repack", "--geometric=2", "-d"},
		{"prune", "--expire=2000-01-01T00:00:00Z"},
		{"commit-graph", "write", "--reachable"},
		{"multi-pack-index", "write", "--bitmap"},
	} {
		require.True(t, bulkCommand(args), "%v", args)
	}
	for _, args := range [][]string{
		{"init", "--quiet", "--bare", "dir"},
		{"update-ref", "--stdin"},
		{"for-each-ref", "--format=%(refname) %(objectname)"},
		{"rev-list", "--objects", "--missing=error", "--quiet", "--stdin"},
		{"cat-file", "--batch-check=%(objectname) %(objecttype)"},
		{"symbolic-ref", "HEAD", "refs/heads/main"},
		{"rev-parse", "HEAD"},
		{"-c", "uploadpack.allowFilter=true", "upload-pack", "--stateless-rpc", "view"},
	} {
		require.False(t, bulkCommand(args), "%v", args)
	}
}

func settled(t *testing.T, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !condition() {
		require.True(t, time.Now().Before(deadline), "the slots did not settle")
		time.Sleep(5 * time.Millisecond)
	}
}

// held reports whether every bulk slot is taken and as many bulk commands
// are waiting.
func held(s *slots) func() bool {
	return func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.bulk == s.bulkLimit && len(s.waiters) == s.bulkLimit
	}
}

// Six bulk commands against four slots: three run, three wait, and the
// fourth slot is left to a short command. A short command waiting behind
// the three is the one served when a slot frees.
func TestBulkCommandsLeaveASlotToTheOthers(t *testing.T) {
	s := newSlots(4)
	released, finished := make(chan struct{}), make(chan struct{})
	for range 6 {
		go func() {
			defer func() { finished <- struct{}{} }()
			release, err := s.acquire(context.Background(), true)
			if err == nil {
				<-released
				release()
			}
		}()
	}
	settled(t, held(s))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	first, err := s.acquire(ctx, false)
	require.NoError(t, err, "the free slot was not the short command's")
	// All four slots are taken: the next short command waits behind the
	// three bulk ones, and the first short one's slot is its, not theirs.
	served := make(chan error, 1)
	go func() {
		release, err := s.acquire(context.Background(), false)
		if err == nil {
			release()
		}
		served <- err
	}()
	settled(t, func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return len(s.waiters) == 4
	})
	first()
	select {
	case err := <-served:
		require.NoError(t, err, "the short command waited behind the bulk ones")
	case <-time.After(5 * time.Second):
		t.Fatal("the short command was not served")
	}
	s.mu.Lock()
	require.Equal(t, 1, s.free, "a waiting bulk command took the slot back")
	require.Len(t, s.waiters, 3)
	s.mu.Unlock()
	close(released)
	for range 6 {
		<-finished
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	require.Equal(t, 4, s.free)
	require.Zero(t, s.bulk)
	require.Empty(t, s.waiters)
}

// A short command goes without waiting while a bulk command still may: the
// reserve holds a slot back from bulk work only.
func TestShortCommandsUseEverySlot(t *testing.T) {
	s := newSlots(2)
	var release []func()
	for range 2 {
		one, err := s.acquire(context.Background(), false)
		require.NoError(t, err)
		release = append(release, one)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 0)
	defer cancel()
	_, err := s.acquire(ctx, true)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	for _, one := range release {
		one()
	}
	// A limit of one has nothing to reserve.
	single := newSlots(1)
	one, err := single.acquire(context.Background(), true)
	require.NoError(t, err)
	one()
}

// A waiter whose context ends leaves the queue, and takes no slot when the
// queue moves; one granted at that moment gives the slot back.
func TestACancelledWaiterTakesNoSlot(t *testing.T) {
	s := newSlots(1)
	one, err := s.acquire(context.Background(), false)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	waited := make(chan error, 1)
	go func() {
		release, err := s.acquire(ctx, false)
		if err == nil {
			release()
		}
		waited <- err
	}()
	settled(t, func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return len(s.waiters) == 1
	})
	cancel()
	require.ErrorIs(t, <-waited, context.Canceled)
	s.mu.Lock()
	require.Empty(t, s.waiters)
	s.mu.Unlock()
	one()
	s.mu.Lock()
	require.Equal(t, 1, s.free)
	s.mu.Unlock()
}

// TestSlotHelperProcess stands in for a Git process: it says it started and
// then runs until the service ends it.
func TestSlotHelperProcess(t *testing.T) {
	if os.Getenv("GIT_CDN_TEST_SLOT") != "1" {
		t.Skip("subprocess fixture")
	}
	sleep, err := time.ParseDuration(os.Getenv("GIT_CDN_TEST_SLOT_SLEEP"))
	if err != nil {
		sleep = time.Minute
	}
	io.WriteString(os.Stdout, "started\n")
	time.Sleep(sleep)
}

type startedWriter struct{ started chan struct{} }

func (w startedWriter) Write(p []byte) (int, error) {
	select {
	case w.started <- struct{}{}:
	default:
	}
	return len(p), nil
}

// Through the runner: with two slots a second fetch waits while a short
// command starts at once, and starts itself when the first fetch ends.
func TestRunnerKeepsASlotForShortCommands(t *testing.T) {
	runner, err := New(os.Args[0], 2)
	require.NoError(t, err)
	run := func(name string) (context.CancelFunc, <-chan struct{}, <-chan error) {
		ctx, cancel := context.WithCancel(context.Background())
		started, done := make(chan struct{}, 1), make(chan error, 1)
		go func() {
			done <- runner.Run(ctx, t.TempDir(), nil, startedWriter{started}, map[string]string{"GIT_CDN_TEST_SLOT": "1", "GIT_CDN_TEST_SLOT_SLEEP": "2m"}, "-test.run=^TestSlotHelperProcess$", name)
		}()
		return cancel, started, done
	}
	startedWithin := func(t *testing.T, started <-chan struct{}) {
		t.Helper()
		select {
		case <-started:
		case <-time.After(30 * time.Second):
			t.Fatal("the command did not start")
		}
	}
	first, firstStarted, firstDone := run("fetch")
	startedWithin(t, firstStarted)
	second, secondStarted, secondDone := run("fetch")
	short, shortStarted, shortDone := run("rev-parse")
	startedWithin(t, shortStarted)
	select {
	case <-secondStarted:
		t.Fatal("a second fetch ran against the reserve")
	case <-time.After(300 * time.Millisecond):
	}
	first()
	require.ErrorIs(t, <-firstDone, context.Canceled)
	startedWithin(t, secondStarted)
	second()
	short()
	require.ErrorIs(t, <-secondDone, context.Canceled)
	require.ErrorIs(t, <-shortDone, context.Canceled)
	// Each command that got a slot is in the queue-wait histogram, under
	// its class.
	waited := runner.QueueWait().Series()
	require.Len(t, waited, 2)
	require.Equal(t, []string{"bulk"}, waited[0].Values)
	require.EqualValues(t, 2, waited[0].Histogram.Count())
	require.Equal(t, []string{"short"}, waited[1].Values)
	require.EqualValues(t, 1, waited[1].Histogram.Count())
}
