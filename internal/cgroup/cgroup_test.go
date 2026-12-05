package cgroup

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// fakeCgroup makes a directory stand in for a control group: the file the
// layout writes exists, and starts with the given controllers.
func fakeCgroup(t *testing.T, dir, subtree string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "cgroup.subtree_control"), []byte(subtree), 0o644))
}

func readGroupFile(t *testing.T, dir, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, name))
	require.NoError(t, err)
	return string(data)
}

func TestBuildWritesTheLayout(t *testing.T) {
	parent := filepath.Join(t.TempDir(), "parent")
	fakeCgroup(t, parent, "")
	fakeCgroup(t, filepath.Join(parent, gitGroup), "")
	err := build(parent, Config{Count: 3, MemoryBytes: 2 << 30, CPUQuotaUS: 150000, TotalMemoryBytes: 8 << 30, TotalCPUQuotaUS: 400000})
	require.NoError(t, err)
	git := filepath.Join(parent, "git")
	for _, name := range []string{"0", "1", "2", "unscoped"} {
		require.Equal(t, "2147483648\n", readGroupFile(t, filepath.Join(git, name), "memory.max"), "memory limit of group %s", name)
		require.Equal(t, "150000 100000\n", readGroupFile(t, filepath.Join(git, name), "cpu.max"), "CPU quota of group %s", name)
		// A limited group cannot swap: over the limit a process dies
		// instead of thrashing.
		require.Equal(t, "0\n", readGroupFile(t, filepath.Join(git, name), "memory.swap.max"), "swap of group %s", name)
	}
	require.Equal(t, "8589934592\n", readGroupFile(t, git, "memory.max"), "the total memory limit belongs above the groups")
	require.Equal(t, "400000 100000\n", readGroupFile(t, git, "cpu.max"))
	require.Equal(t, "0\n", readGroupFile(t, git, "memory.swap.max"))

	// A smaller count drops the groups it no longer names and keeps the
	// rest; a limit removed from the configuration is removed from a group
	// that already existed.
	require.NoError(t, build(parent, Config{Count: 1}))
	for _, name := range []string{"1", "2"} {
		require.NoDirExists(t, filepath.Join(git, name), "group %s is no longer named by the count", name)
	}
	for _, dir := range []string{filepath.Join(git, "0"), filepath.Join(git, "unscoped")} {
		require.Equal(t, "max\n", readGroupFile(t, dir, "memory.max"))
		require.Equal(t, "max\n", readGroupFile(t, dir, "memory.swap.max"))
		require.Equal(t, "max 100000\n", readGroupFile(t, dir, "cpu.max"))
	}
	require.Equal(t, "max\n", readGroupFile(t, git, "memory.max"))
	require.Equal(t, "max 100000\n", readGroupFile(t, git, "cpu.max"))
}

func TestEnableControllersLeavesTheOnesPresent(t *testing.T) {
	dir := t.TempDir()
	fakeCgroup(t, dir, "+cpuset +cpu +io +memory +pids\n")
	require.NoError(t, enableControllers(dir))
	require.Equal(t, "+cpuset +cpu +io +memory +pids\n", readGroupFile(t, dir, "cgroup.subtree_control"), "a controller the children already have was written again")
}

func TestScopesLandInStableGroups(t *testing.T) {
	m := &Manager{}
	for range 5 {
		m.groups = append(m.groups, &bucket{manager: m, fd: -1})
	}
	used := map[*bucket]bool{}
	for i := range 500 {
		key := fmt.Sprintf("scope-%d", i)
		first, _ := m.Group(key).(*group)
		again, _ := m.Group(key).(*group)
		require.Same(t, first.bucket, again.bucket, "scope %s moved between groups", key)
		require.NotSame(t, m.groups[4], first.bucket, "a scope landed in the group of unscoped commands")
		used[first.bucket] = true
	}
	require.Len(t, used, 4, "some repository group received no scope")
	unscoped, _ := m.Group("").(*group)
	require.Same(t, m.groups[4], unscoped.bucket)
}

func TestMemoryKillsAreReadFromEvents(t *testing.T) {
	dir := t.TempDir()
	require.EqualValues(t, -1, memoryKills(dir), "a group without memory events")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "memory.events"), []byte("low 0\nhigh 0\nmax 4\noom 2\noom_kill 3\noom_group_kill 0\n"), 0o644))
	require.EqualValues(t, 3, memoryKills(dir))
}

func TestUnescapeMount(t *testing.T) {
	require.Equal(t, "/mnt/my dir", unescapeMount(`/mnt/my\040dir`))
	require.Equal(t, "/sys/fs/cgroup", unescapeMount("/sys/fs/cgroup"))
	require.Equal(t, `/odd\`, unescapeMount(`/odd\`))
}

func TestRemoveStaleKeepsEveryNamedGroup(t *testing.T) {
	git := t.TempDir()
	for _, name := range []string{"0", "1", "2", "10", "unscoped", "daemon", "01"} {
		require.NoError(t, os.Mkdir(filepath.Join(git, name), 0o755))
	}
	removeStale(git, 2)
	for _, name := range []string{"0", "1", "unscoped", "daemon", "01"} {
		require.DirExists(t, filepath.Join(git, name), "group %s was removed", name)
	}
	for _, name := range []string{"2", "10"} {
		require.NoDirExists(t, filepath.Join(git, name), "group %s is not named by the count", name)
	}
}
