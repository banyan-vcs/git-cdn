package nativegit

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"gitlab.com/banyan-vcs/git-cdn/internal/cgroup"
)

// fakeGroups records the scope every command was started under. It stands
// for the control groups of a service whose kernel says what the test does.
type fakeGroups struct {
	mu       sync.Mutex
	scopes   []string
	startErr error
	killed   bool
	probeErr error
}

func (f *fakeGroups) Group(key string) cgroup.Group { return &fakeGroup{groups: f, key: key} }
func (f *fakeGroups) Probe(func() *exec.Cmd) error  { return f.probeErr }
func (f *fakeGroups) Kills() uint64                 { return 0 }
func (f *fakeGroups) Status() cgroup.Status         { return cgroup.Status{Enabled: true, Buckets: 4} }
func (f *fakeGroups) Close() error                  { return nil }

type fakeGroup struct {
	groups *fakeGroups
	key    string
}

func (g *fakeGroup) Start(cmd *exec.Cmd) error {
	g.groups.mu.Lock()
	g.groups.scopes = append(g.groups.scopes, g.key)
	err := g.groups.startErr
	g.groups.mu.Unlock()
	if err != nil {
		return err
	}
	return cmd.Start()
}

func (g *fakeGroup) Killed(error) bool { return g.groups.killed }

func (g *fakeGroup) Path() string { return "/sys/fs/cgroup/service/git/" + g.key }

// scriptRunner returns a runner whose Git is a shell script that logs what
// it was asked and exits with the given code.
func scriptRunner(t *testing.T, exitCode int, logger *slog.Logger) *Runner {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fake git is a /bin/sh script")
	}
	script := filepath.Join(t.TempDir(), "git")
	require.NoError(t, os.WriteFile(script, []byte("#!/bin/sh\nexit "+strconv.Itoa(exitCode)+"\n"), 0700))
	runner, err := New(script, 2, WithLogger(logger))
	require.NoError(t, err)
	return runner
}

func TestRunConfinesEachCommandToItsScopesGroup(t *testing.T) {
	runner := scriptRunner(t, 0, nil)
	groups := &fakeGroups{}
	runner.groups = groups
	for _, key := range []string{"scope-a", "", "scope-b", "scope-a"} {
		require.NoError(t, runner.Run(ForScope(context.Background(), key), "", nil, io.Discard, nil, "version"))
	}
	// A command without a scope belongs to the group of those.
	require.Equal(t, []string{"scope-a", "", "scope-b", "scope-a"}, groups.scopes)
}

func TestMemoryKillsCarryTheirClass(t *testing.T) {
	var output bytes.Buffer
	runner := scriptRunner(t, 137, slog.New(slog.NewJSONHandler(&output, &slog.HandlerOptions{Level: slog.LevelDebug})))
	groups := &fakeGroups{killed: true}
	runner.groups = groups
	err := runner.Run(ForScope(context.Background(), "scope-a"), "", nil, io.Discard, nil, "repack")
	var failure *Error
	require.ErrorAs(t, err, &failure)
	require.Equal(t, FailureMemoryKilled, failure.Kind, "a command killed for the memory limit is reported as an ordinary failure")
	require.Contains(t, output.String(), "Git process killed by its memory limit")
	// The group names no repository, so it is safe to log; the scope key
	// is not in the event.
	require.Contains(t, output.String(), `"cgroup":"/sys/fs/cgroup/service/git/scope-a"`)
	require.Contains(t, output.String(), `"error_reason":"memory_killed"`)
	require.Contains(t, output.String(), `"command":"repack"`)

	// Without the group's claim the same death is an ordinary failure.
	groups.killed = false
	err = runner.Run(ForScope(context.Background(), "scope-a"), "", nil, io.Discard, nil, "repack")
	require.ErrorAs(t, err, &failure)
	require.Equal(t, FailureOther, failure.Kind)
}

func TestCanceledCommandsAreNotMemoryKills(t *testing.T) {
	runner := scriptRunner(t, 0, nil)
	runner.groups = &fakeGroups{killed: true}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := runner.Run(ForScope(ctx, "scope-a"), "", nil, io.Discard, nil, "version")
	require.ErrorIs(t, err, context.Canceled)
	var failure *Error
	require.NotErrorAs(t, err, &failure)
}

func TestPlacementFailureFailsTheCommand(t *testing.T) {
	runner := scriptRunner(t, 0, nil)
	runner.groups = &fakeGroups{startErr: errors.New("cannot move Git processes into the group")}
	err := runner.Run(ForScope(context.Background(), "scope-a"), "", nil, io.Discard, nil, "version")
	require.EqualError(t, err, "cannot move Git processes into the group")
}

func TestEnableCgroupsRequiresAWorkingPlacement(t *testing.T) {
	runner := scriptRunner(t, 0, nil)
	require.Equal(t, cgroup.Status{}, runner.Cgroups(), "a runner without control groups reports none")
	// A runner whose placement failed confines nothing.
	require.ErrorIs(t, runner.EnableCgroups(context.Background(), &fakeGroups{probeErr: cgroup.ErrUnsupported}), cgroup.ErrUnsupported)
	require.Equal(t, cgroup.Status{}, runner.Cgroups())
	require.NoError(t, runner.EnableCgroups(context.Background(), &fakeGroups{}))
	require.Equal(t, 4, runner.Cgroups().Buckets)
	require.NoError(t, runner.Close())
}
