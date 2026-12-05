//go:build linux

package cgroup

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// setupResult is what the helper's control group setup came to.
type setupResult struct {
	Error  string `json:"error"`
	Self   string `json:"self"`
	Parent string `json:"parent"`
}

// TestHelperProcess is the test binary started again by a test: it reports
// its control group, allocates, spins, or sets up groups as told.
func TestHelperProcess(t *testing.T) {
	mode := os.Getenv("GIT_CDN_CGROUP_HELPER")
	if mode == "" {
		t.Skip("started by go test, not by another test")
	}
	// The test says go once the process is where it belongs. A process that
	// read its group at once could be gone before the Write placement
	// reached it, and one that allocated at once did so before it was
	// under its limit.
	var start string
	fmt.Fscan(os.Stdin, &start)
	switch mode {
	case "cgroup":
		fmt.Println(cgroupPath())
	case "alloc":
		// Pages are written, not only reserved: the kernel charges memory
		// as it is used. Surviving this is the failure the test reports.
		var held [][]byte
		for range 64 {
			block := make([]byte, 8<<20)
			for i := range block {
				block[i] = byte(i)
			}
			held = append(held, block)
		}
	case "spin":
		until := time.Now().Add(500 * time.Millisecond)
		for time.Now().Before(until) {
		}
	case "setup":
		result := setupResult{}
		m, err := Setup(Config{Parent: os.Getenv("GIT_CDN_CGROUP_PARENT"), Count: 2, MemoryBytes: 1 << 30})
		if err == nil {
			err = m.Probe(func() *exec.Cmd { return exec.Command("/bin/true") })
		}
		if err != nil {
			result.Error = err.Error()
		} else {
			result.Self, result.Parent = cgroupPath(), m.Status().Parent
		}
		json.NewEncoder(os.Stdout).Encode(result)
	}
	os.Exit(0)
}

func helperCommand(t *testing.T, mode string, user *syscall.Credential, extraEnv ...string) *exec.Cmd {
	t.Helper()
	binary := os.Args[0]
	if user != nil {
		binary = helperBinary(t)
	}
	cmd := exec.Command(binary, "-test.run=^TestHelperProcess$")
	cmd.Env = append(os.Environ(), "GIT_CDN_CGROUP_HELPER="+mode, "HOME=/tmp", "TMPDIR=/tmp")
	cmd.Env = append(cmd.Env, extraEnv...)
	cmd.SysProcAttr = &syscall.SysProcAttr{}
	if user != nil {
		cmd.SysProcAttr.Credential = &syscall.Credential{Uid: user.Uid, Gid: user.Gid}
	}
	return cmd
}

// helperBinary copies the test binary to a place another user may run it:
// the one go test built is private to the user that built it.
func helperBinary(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(os.Args[0])
	require.NoError(t, err)
	dir, err := os.MkdirTemp("/tmp", "git-cdn-helper-")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	require.NoError(t, os.Chmod(dir, 0o755))
	binary := filepath.Join(dir, "helper")
	require.NoError(t, os.WriteFile(binary, data, 0o755))
	return binary
}

// runHelper starts the helper in mode inside g, lets it go and returns what
// it printed with the error it died of.
func runHelper(t *testing.T, g *group, mode string) (string, error) {
	t.Helper()
	cmd := helperCommand(t, mode, nil)
	stdin, err := cmd.StdinPipe()
	require.NoError(t, err)
	var out bytes.Buffer
	cmd.Stdout = &out
	require.NoError(t, g.Start(cmd))
	_, err = fmt.Fprintln(stdin, "go")
	require.NoError(t, err)
	require.NoError(t, stdin.Close())
	// Waited before read: the copy goroutine writes the buffer until then.
	err = cmd.Wait()
	return out.String(), err
}

func cgroupPath() string {
	data, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(strings.TrimPrefix(string(data), "0::"))
}

// newGroup creates a control group the test may manage, or skips when the
// test process has no delegated subtree to create it in.
//
// A cgroup that hands the cpu and memory controllers down holds no process,
// so the group cannot go below the test process's own cgroup: it goes below
// the nearest ancestor that takes a new group with both controllers, which
// is where the service's parent lies as well.
func newGroup(t *testing.T, prefix string) string {
	t.Helper()
	mount, own, err := ownCgroup()
	if err != nil {
		skipUnlessRequired(t, err)
	}
	for dir := own; ; dir = filepath.Dir(dir) {
		candidate := filepath.Join(mount, dir)
		group, err := os.MkdirTemp(candidate, prefix)
		if err == nil {
			if hasControllers(group) {
				// Traversable by another user the test hands a group to.
				require.NoError(t, os.Chmod(group, 0o755))
				t.Cleanup(func() { os.Remove(group) })
				return group
			}
			os.Remove(group)
			err = fmt.Errorf("a new group below %s does not receive the cpu and memory controllers", candidate)
		}
		if dir == "/" {
			skipUnlessRequired(t, err)
		}
	}
}

func delegatedParent(t *testing.T) string {
	t.Helper()
	return newGroup(t, "git-cdn-test-")
}

// hasControllers reports whether the control group at dir has the cpu and
// the memory controller.
func hasControllers(dir string) bool {
	data, err := os.ReadFile(filepath.Join(dir, "cgroup.controllers"))
	if err != nil {
		return false
	}
	have := " " + strings.Join(strings.Fields(string(data)), " ") + " "
	for _, controller := range controllers {
		if !strings.Contains(have, " "+controller+" ") {
			return false
		}
	}
	return true
}

// skipUnlessRequired skips a test that found no delegated subtree, unless
// the CI asked for one: then the missing subtree is a failure, not a pass.
func skipUnlessRequired(t *testing.T, reason error) {
	t.Helper()
	if os.Getenv("GIT_CDN_TEST_DELEGATED_CGROUP") != "" {
		t.Fatalf("the tests need a delegated control group subtree: %v", reason)
	}
	t.Skipf("no delegated control group subtree: %v", reason)
}

func ownChild(t *testing.T, key string, m *Manager) *group {
	t.Helper()
	g, _ := m.Group(key).(*group)
	return g
}

func TestDelegatedGroupsConfineChildProcesses(t *testing.T) {
	parent := delegatedParent(t)
	mount, _, err := ownCgroup()
	require.NoError(t, err)
	for _, placement := range []Placement{Fork, Write} {
		t.Run(string(placement), func(t *testing.T) {
			m, err := Setup(Config{Parent: parent, Count: 4})
			require.NoError(t, err)
			defer m.Close()
			m.placement = placement
			for _, key := range []string{"", "scope-a", "scope-b", "scope-a"} {
				g := ownChild(t, key, m)
				out, err := runHelper(t, g, "cgroup")
				require.NoError(t, err)
				require.Equal(t, g.Path(), filepath.Join(mount, strings.TrimSpace(out)), "a command of scope %q ran outside its group", key)
			}
		})
	}
}

// A canceled Git command is signalled through its process group, so a
// process has to lead one of its own however it was placed.
func TestDelegatedPlacementKeepsTheProcessGroup(t *testing.T) {
	parent := delegatedParent(t)
	m, err := Setup(Config{Parent: parent, Count: 1})
	require.NoError(t, err)
	defer m.Close()
	for _, placement := range []Placement{Fork, Write} {
		m.placement = placement
		cmd := exec.Command("/bin/sleep", "30")
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		require.NoError(t, m.Group("").Start(cmd))
		pgid, err := syscall.Getpgid(cmd.Process.Pid)
		require.NoError(t, cmd.Process.Kill())
		_, _ = cmd.Process.Wait()
		require.NoError(t, err)
		require.Equal(t, cmd.Process.Pid, pgid, "a process placed by %s does not lead its process group", placement)
	}
}

func TestDelegatedMemoryLimitKillsAndIsCounted(t *testing.T) {
	parent := delegatedParent(t)
	m, err := Setup(Config{Parent: parent, Count: 2, MemoryBytes: 96 << 20})
	require.NoError(t, err)
	defer m.Close()
	for i, placement := range []Placement{Fork, Write} {
		m.placement = placement
		g := ownChild(t, "hungry", m)
		require.Equal(t, "0\n", readGroupFile(t, g.Path(), "memory.swap.max"), "a limited group may swap, which turns the limit into thrashing")
		_, err := runHelper(t, g, "alloc")
		require.Error(t, err, "a command that used five times the memory limit survived")
		require.True(t, g.Killed(err), "a command killed for the memory limit was not recognised: %v", err)
		require.EqualValues(t, uint64(i+1), m.Kills())
		require.GreaterOrEqual(t, memoryKills(g.Path()), int64(1))
	}
	// The kernel picks the largest process of the group, which is often
	// one the command started: a fetch loses its index-pack. The command
	// then fails with an exit code, and is still the limit's doing.
	m.placement = Fork
	g := ownChild(t, "hungry", m)
	err = runHelperUnderShell(t, g, "alloc")
	require.Error(t, err)
	var exit *exec.ExitError
	require.ErrorAs(t, err, &exit)
	require.False(t, exit.Sys().(syscall.WaitStatus).Signaled(), "the fixture was meant to fail with an exit code, not a signal: %v", err)
	require.True(t, g.Killed(err), "a command whose child was killed for the memory limit was not recognised: %v", err)
	require.EqualValues(t, uint64(3), m.Kills())
	// A failure without a kill is not the limit's doing.
	g = ownChild(t, "hungry", m)
	require.False(t, g.Killed(failedChild(t)))
	require.EqualValues(t, uint64(3), m.Kills())
}

// runHelperUnderShell runs the helper below a shell inside g, so that the
// process the kernel kills is one the command started. The shell leaves
// the helper's exit status as its own.
func runHelperUnderShell(t *testing.T, g *group, mode string) error {
	t.Helper()
	cmd := exec.Command("/bin/sh", "-c", `read go; "$0" -test.run=^TestHelperProcess$; exit $?`, os.Args[0])
	cmd.Env = append(os.Environ(), "GIT_CDN_CGROUP_HELPER="+mode, "HOME=/tmp", "TMPDIR=/tmp")
	stdin, err := cmd.StdinPipe()
	require.NoError(t, err)
	require.NoError(t, g.Start(cmd))
	// One line for the shell, one for the helper.
	_, err = io.WriteString(stdin, "go\ngo\n")
	require.NoError(t, err)
	require.NoError(t, stdin.Close())
	return cmd.Wait()
}

func TestDelegatedCPUQuotaThrottles(t *testing.T) {
	parent := delegatedParent(t)
	// One percent of a core: a command that spins for half a second cannot
	// get the CPU time it asks for.
	m, err := Setup(Config{Parent: parent, Count: 1, CPUQuotaUS: 1000})
	require.NoError(t, err)
	defer m.Close()
	g := ownChild(t, "busy", m)
	_, err = runHelper(t, g, "spin")
	require.NoError(t, err)
	require.Equal(t, "1000 100000\n", readGroupFile(t, g.Path(), "cpu.max"))
	require.Greater(t, cpuStat(t, g.Path(), "nr_throttled"), int64(0), "the CPU quota did not throttle the command")
}

func TestDelegatedDefaultParentMovesTheServiceIntoAChild(t *testing.T) {
	mount, _, err := ownCgroup()
	require.NoError(t, err)
	// The service has to be alone in the group it manages. This test
	// process moves into one of its own first: the go test that started it
	// stays behind.
	lone := newGroup(t, "git-cdn-lone-")
	require.NoError(t, moveTo(lone, os.Getpid()))
	m, err := Setup(Config{Count: 2, MemoryBytes: 1 << 30})
	require.NoError(t, err)
	defer m.Close()
	require.Equal(t, filepath.Join(lone, daemonGroup), filepath.Join(mount, cgroupPath()), "the service stayed in the parent it hands the controllers down from")
	require.Equal(t, lone, m.Status().Parent)
	require.Equal(t, 2, m.Status().Buckets)
	require.Equal(t, "1073741824\n", readGroupFile(t, filepath.Join(lone, gitGroup, "1"), "memory.max"))
	require.NoError(t, m.Probe(func() *exec.Cmd { return exec.Command("/bin/true") }))
}

func TestDelegatedUnprivilegedService(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("hands a subtree to another user, which needs root")
	}
	const uid, gid = 10001, 10001
	// A service inside the subtree delegated to its user manages groups
	// and moves processes into them.
	home := delegatedParent(t)
	require.NoError(t, exec.Command("chown", "-R", fmt.Sprintf("%d:%d", uid, gid), home).Run())
	inside := runSetupHelper(t, home, uid, gid, "")
	require.Empty(t, inside.Error)
	require.True(t, strings.HasSuffix(inside.Self, "/"+daemonGroup), "the service was not moved out of its parent: %s", inside.Self)
	// The same user outside that subtree cannot: the parent of the groups
	// is writable, but moving a process there is not allowed. The second
	// service needs a home of its own: the first service's setup made
	// its group hand the controllers down, and such a group takes no
	// process any more.
	other := delegatedParent(t)
	require.NoError(t, exec.Command("chown", "-R", fmt.Sprintf("%d:%d", uid, gid), other).Run())
	outside := newGroup(t, "git-cdn-outside-")
	require.NoError(t, exec.Command("chown", "-R", fmt.Sprintf("%d:%d", uid, gid), outside).Run())
	foreign := runSetupHelper(t, other, uid, gid, outside)
	require.Contains(t, foreign.Error, "delegated to it", "a service outside the delegated subtree moved a process into a group")
}

// A group that hands the controllers to its children takes no process from
// then on: a process can only be born into it. This is why the service
// moves out of its parent before the parent hands the controllers down,
// and why a supervisor that moves a restarted service into its group needs
// a group that is created afresh.
func TestDelegatedEnabledParentTakesNoProcess(t *testing.T) {
	parent := delegatedParent(t)
	m, err := Setup(Config{Parent: parent, Count: 1})
	require.NoError(t, err)
	defer m.Close()
	cmd := helperCommand(t, "spin", nil)
	require.NoError(t, cmd.Start())
	defer func() { cmd.Process.Kill(); cmd.Wait() }()
	err = moveTo(parent, cmd.Process.Pid)
	require.Error(t, err, "a process moved into a group that hands the controllers down")
	require.Contains(t, err.Error(), "takes no process")
}

// runSetupHelper starts the helper as the given user inside group, moves it
// there before it starts, and returns what its setup came to.
func runSetupHelper(t *testing.T, group string, uid, gid uint32, parent string) setupResult {
	t.Helper()
	cmd := helperCommand(t, "setup", &syscall.Credential{Uid: uid, Gid: gid}, "GIT_CDN_CGROUP_PARENT="+parent)
	stdin, err := cmd.StdinPipe()
	require.NoError(t, err)
	var out bytes.Buffer
	cmd.Stdout = &out
	require.NoError(t, cmd.Start())
	require.NoError(t, moveTo(group, cmd.Process.Pid))
	_, err = fmt.Fprintln(stdin, "go")
	require.NoError(t, err)
	require.NoError(t, cmd.Wait())
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	var result setupResult
	require.NoError(t, json.Unmarshal([]byte(lines[len(lines)-1]), &result), "helper said %q", out.String())
	return result
}

func TestDelegatedParentOutsideTheSubtreeIsRefused(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root may write every control group")
	}
	delegatedParent(t)
	mount, _, err := ownCgroup()
	require.NoError(t, err)
	_, err = Setup(Config{Parent: filepath.Join(mount, fmt.Sprintf("git-cdn-test-foreign-%d", os.Getpid())), Count: 1})
	require.Error(t, err)
	require.Contains(t, err.Error(), "not writable")
}

func TestKilledCountsEachMemoryKillOnce(t *testing.T) {
	dir := t.TempDir()
	events := filepath.Join(dir, "memory.events")
	write := func(kills int) {
		require.NoError(t, os.WriteFile(events, []byte(fmt.Sprintf("max 1\noom 1\noom_kill %d\n", kills)), 0o644))
	}
	write(5)
	m := &Manager{watchMemory: true}
	// One repository group and the one for unscoped commands, accounting
	// from the kills the group already has, as Setup leaves them.
	m.groups = []*bucket{{manager: m, path: dir, fd: -1}, {manager: m, path: dir, fd: -1}}
	m.groups[0].oom.Store(5)
	m.groups[1].oom.Store(5)
	// Two commands running when the same event kills both: each is the
	// event's, and it is counted once.
	first, second := m.Group("a").(*group), m.Group("a").(*group)
	write(7)
	for _, g := range []*group{first, second} {
		require.True(t, g.Killed(failedChild(t)))
	}
	require.EqualValues(t, 2, m.Kills())
	// A later command the kernel kills without a new event is not the
	// limit's doing.
	require.False(t, m.Group("a").Killed(failedChild(t)))
	require.EqualValues(t, 2, m.Kills())
	// Without a memory limit nothing is attributed to one.
	m.watchMemory = false
	write(9)
	require.False(t, m.Group("a").Killed(failedChild(t)))
	require.EqualValues(t, 2, m.Kills())
}

func TestKilledIgnoresOtherFailures(t *testing.T) {
	dir := t.TempDir()
	m := &Manager{watchMemory: true}
	m.groups = []*bucket{{manager: m, path: dir, fd: -1}, {manager: m, path: dir, fd: -1}}
	for _, err := range []error{nil, os.ErrNotExist, exec.Command("/bin/false").Run()} {
		require.False(t, m.Group("a").Killed(err))
	}
}

func TestSetupRefusesAnOrdinaryDirectory(t *testing.T) {
	_, err := Setup(Config{Parent: t.TempDir(), Count: 1})
	require.Error(t, err)
	require.ErrorIs(t, err, ErrUnsupported)
}

func TestSetupRejectsInvalidLimits(t *testing.T) {
	for _, cfg := range []Config{
		{Count: 1, MemoryBytes: -1},
		{Count: 1, CPUQuotaUS: -1},
		{Count: 1, TotalMemoryBytes: -1},
		{Count: 1, TotalCPUQuotaUS: -1},
	} {
		_, err := Setup(cfg)
		require.ErrorContains(t, err, "must not be negative")
	}
	_, err := Setup(Config{Count: 0})
	require.ErrorContains(t, err, "must be positive")
	_, err = Setup(Config{Count: 1, Parent: "relative/path"})
	require.ErrorContains(t, err, "absolute path")
}

func TestCgroup2Mount(t *testing.T) {
	mount, err := cgroup2Mount()
	require.NoError(t, err)
	require.True(t, filepath.IsAbs(mount))
	_, own, err := ownCgroup()
	require.NoError(t, err)
	// The path is what the groups are built below: absolute, and without
	// the line ending it was read with.
	require.True(t, filepath.IsAbs(own), "own control group %q is not absolute", own)
	require.Equal(t, cgroupPath(), own)
}

func cpuStat(t *testing.T, dir, name string) int64 {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "cpu.stat"))
	require.NoError(t, err)
	for line := range strings.Lines(string(data)) {
		if key, value, ok := strings.Cut(line, " "); ok && key == name {
			// The line keeps its terminating newline.
			n, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
			require.NoError(t, err)
			return n
		}
	}
	t.Fatalf("%s has no %s", filepath.Join(dir, "cpu.stat"), name)
	return 0
}

// failedChild is the error of a child that failed with an exit status.
func failedChild(t *testing.T) error {
	t.Helper()
	err := exec.Command("/bin/false").Run()
	require.Error(t, err)
	return err
}
