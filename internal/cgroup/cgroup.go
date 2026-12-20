// Package cgroup confines the service's Git processes to per-repository
// control groups on Linux, so that the pack generation or maintenance of one
// large repository cannot take the memory and CPU every other repository
// needs.
package cgroup

import (
	"errors"
	"fmt"
	"hash/crc32"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
)

// The control groups the service keeps below its parent. The group the
// service itself moves into is named where that happens, on Linux.
const (
	// gitGroup holds every Git process, so its limits bound them as a
	// whole, and the repository groups below it.
	gitGroup = "git"
	// unscopedGroup holds the commands that belong to no repository.
	unscopedGroup = "unscoped"
)

// cpuPeriodUS is the period a CPU quota is measured over, the kernel's
// default of 100 ms: a quota of 100000 is one full core.
const cpuPeriodUS = 100000

// controllers are the ones the repository limits are written through.
var controllers = []string{"cpu", "memory"}

// ErrUnsupported reports a host that cannot confine processes.
var ErrUnsupported = errors.New("control groups need Linux with the unified hierarchy (cgroup v2)")

// Config describes the confinement.
type Config struct {
	// Parent is the cgroup the service builds its groups below, as a path
	// from the root of the cgroup v2 filesystem. Empty names the service's
	// own cgroup.
	Parent string
	// Count is the number of repository groups.
	Count int
	// MemoryBytes and CPUQuotaUS bound each repository group;
	// TotalMemoryBytes and TotalCPUQuotaUS bound all Git processes
	// together. A zero limit leaves the kernel default.
	MemoryBytes      int64
	CPUQuotaUS       int64
	TotalMemoryBytes int64
	TotalCPUQuotaUS  int64
}

// Placement names how a Git process gets into its group.
type Placement string

const (
	// Fork has the kernel create the process in its group.
	Fork Placement = "fork"
	// Write starts the process where the service runs and moves it into
	// its group at once.
	Write Placement = "write"
)

// Status describes the confinement as it runs.
type Status struct {
	Enabled     bool      `json:"enabled"`
	Parent      string    `json:"parent"`
	Buckets     int       `json:"buckets"`
	Placement   Placement `json:"placement"`
	MemoryBytes int64     `json:"memory_bytes"`
	CPUQuotaUS  int64     `json:"cpu_quota_us"`
	MemoryKills uint64    `json:"memory_kills"`
}

// Group is the control group one Git process runs in.
type Group interface {
	// Start starts cmd inside the group.
	Start(cmd *exec.Cmd) error
	// Killed reports whether err is the failure of a command the group's
	// memory limit caused, and counts it.
	Killed(err error) bool
	Path() string
}

// Confiner sorts Git processes into groups.
type Confiner interface {
	// Group returns the group of the repository scope key, or of the
	// commands without a scope when key is empty.
	Group(key string) Group
	// Probe runs one short command through the placement every later Git
	// process takes, and fails when the service cannot use it.
	Probe(newCommand func() *exec.Cmd) error
	Kills() uint64
	Status() Status
	Close() error
}

// Manager owns the groups below one parent cgroup.
type Manager struct {
	parent string
	memory int64
	quota  int64
	// watchMemory is set when a memory limit can kill a Git process: the
	// group's limit, or the one above all groups.
	watchMemory bool
	placement   Placement
	groups      []*bucket
	kills       atomic.Uint64
}

// bucket is one repository group. Repository scopes share buckets: a scope
// always lands in the same one, so its commands are accounted together with
// the few scopes that hash to the same bucket.
type bucket struct {
	manager *Manager
	path    string
	// fd is the directory a process is created in; negative without one.
	fd int
	// oom is the number of memory kills last accounted in the bucket.
	oom atomic.Int64
}

// group is a bucket seen by one command. It remembers the memory kills the
// bucket had when the command started: two commands the same event killed
// are both the event's, and the event is counted once.
type group struct {
	bucket *bucket
	oom    int64
}

// Group returns the group a Git process of the repository scope key runs
// in. Every call returns a group for one process. The sum stays unsigned:
// on a 32-bit platform a checksum past the sign bit would hash to a
// negative group.
func (m *Manager) Group(key string) Group {
	last := len(m.groups) - 1
	if key == "" {
		return m.join(last)
	}
	return m.join(int(crc32.ChecksumIEEE([]byte(key)) % uint32(last)))
}

func (m *Manager) join(index int) *group {
	g := &group{bucket: m.groups[index], oom: -1}
	if m.watchMemory {
		g.oom = memoryKills(g.bucket.path)
	}
	return g
}

// Path is the control group's location under the cgroup v2 mount point.
func (g *group) Path() string { return g.bucket.path }

// Killed reports whether err is the failure of a command the group's memory
// limit caused, and counts the kill. The kernel's count of kills in the
// bucket decides: it picks the largest process of the bucket, which is
// often one the command started — a fetch loses its index-pack — so the
// command itself fails with an exit code, not with a signal. A kill during
// a command that succeeded belongs to another command of the bucket.
func (g *group) Killed(err error) bool {
	if g.oom < 0 || err == nil {
		return false
	}
	current := memoryKills(g.bucket.path)
	if current <= g.oom {
		return false
	}
	// The bucket keeps a watermark: each kill is counted by the first
	// command that sees it.
	for {
		last := g.bucket.oom.Load()
		if current <= last {
			return true
		}
		if g.bucket.oom.CompareAndSwap(last, current) {
			g.bucket.manager.kills.Add(uint64(current - last))
			return true
		}
	}
}

// Probe runs one short command through the placement every later Git
// process takes. It settles which placement the kernel gives this service,
// and proves the service may move a process into a group: the kernel
// allows that only inside the subtree delegated to the service user, so a
// service outside one fails here, at start, instead of with its first
// request.
func (m *Manager) Probe(newCommand func() *exec.Cmd) error {
	m.placement = Fork
	cmd := newCommand()
	err := m.Group("").Start(cmd)
	if err == nil {
		return cmd.Wait()
	}
	if !forkPlacementUnsupported(err) {
		return err
	}
	m.placement = Write
	cmd = newCommand()
	if err := m.Group("").Start(cmd); err != nil {
		return err
	}
	return cmd.Wait()
}

// Kills reports how many Git processes the kernel killed for the memory
// limit of their group.
func (m *Manager) Kills() uint64 { return m.kills.Load() }

func (m *Manager) Status() Status {
	return Status{Enabled: true, Parent: m.parent, Buckets: len(m.groups) - 1, Placement: m.placement,
		MemoryBytes: m.memory, CPUQuotaUS: m.quota, MemoryKills: m.Kills()}
}

func (m *Manager) Close() error {
	var first error
	for _, b := range m.groups {
		if b.fd < 0 {
			continue
		}
		if err := closeDir(b.fd); err != nil && first == nil {
			first = err
		}
		b.fd = -1
	}
	return first
}

// groupNames lists the repository groups and the one for unscoped commands.
func groupNames(count int) []string {
	names := make([]string, count+1)
	for i := range count {
		names[i] = strconv.Itoa(i)
	}
	names[count] = unscopedGroup
	return names
}

// build creates the groups below parent and writes their limits. Nothing in
// it needs the kernel: parent is a cgroup by the time Setup calls this, and
// the rest is file work, which keeps the layout testable anywhere.
func build(parent string, cfg Config) error {
	git := filepath.Join(parent, gitGroup)
	for _, dir := range []string{parent, git} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return writeError(err, dir)
		}
		if err := enableControllers(dir); err != nil {
			return err
		}
	}
	for _, name := range groupNames(cfg.Count) {
		dir := filepath.Join(git, name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return writeError(err, dir)
		}
		if err := setLimits(dir, cfg.MemoryBytes, cfg.CPUQuotaUS); err != nil {
			return err
		}
	}
	if err := setLimits(git, cfg.TotalMemoryBytes, cfg.TotalCPUQuotaUS); err != nil {
		return err
	}
	removeStale(git, cfg.Count)
	return nil
}

// enabledControllers reads cgroup.subtree_control of dir and reports
// which controllers its children have.
func enabledControllers(dir string) (map[string]bool, error) {
	current, err := os.ReadFile(filepath.Join(dir, "cgroup.subtree_control"))
	if err != nil {
		return nil, err
	}
	have := map[string]bool{}
	for _, name := range strings.Fields(string(current)) {
		have[strings.TrimPrefix(name, "+")] = true
	}
	return have, nil
}

// enableControllers hands the cpu and memory controllers to the children
// of dir. A controller is left alone when the children already have it.
func enableControllers(dir string) error {
	control := filepath.Join(dir, "cgroup.subtree_control")
	have, err := enabledControllers(dir)
	if err != nil {
		return writeError(err, control)
	}
	for _, controller := range controllers {
		if have[controller] {
			continue
		}
		if err := os.WriteFile(control, []byte("+"+controller+"\n"), 0o644); err != nil {
			return writeError(err, control)
		}
	}
	return nil
}

// setLimits writes the memory and CPU limits of dir. A zero limit writes
// the kernel default, so a limit removed from the configuration does not
// survive a restart in a group that already existed.
//
// A memory limit bars the group from swap as well. Without that a Git
// process over the limit is not killed on a host with swap: its pages are
// swapped out and it thrashes on, slow, for as long as the swap lasts.
func setLimits(dir string, memory, quota int64) error {
	memoryMax, swapMax := "max\n", "max\n"
	if memory > 0 {
		memoryMax, swapMax = strconv.FormatInt(memory, 10)+"\n", "0\n"
	}
	// A kernel without swap accounting has no file to write.
	if err := writeValue(dir, "memory.swap.max", swapMax); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := writeValue(dir, "memory.max", memoryMax); err != nil {
		return err
	}
	cpuMax := fmt.Sprintf("max %d\n", cpuPeriodUS)
	if quota > 0 {
		cpuMax = fmt.Sprintf("%d %d\n", quota, cpuPeriodUS)
	}
	return writeValue(dir, "cpu.max", cpuMax)
}

// writeValue writes a control group file. The mode only matters where the
// file does not exist yet, which off cgroupfs is the case in tests alone.
func writeValue(dir, name, value string) error {
	file := filepath.Join(dir, name)
	if err := os.WriteFile(file, []byte(value), 0o644); err != nil {
		return writeError(err, file)
	}
	return nil
}

// removeStale deletes the repository groups a smaller count no longer
// names. A group that still holds processes is left alone: the kernel
// refuses to remove it.
func removeStale(git string, count int) {
	entries, err := os.ReadDir(git)
	if err != nil {
		return
	}
	for _, entry := range entries {
		n, err := strconv.Atoi(entry.Name())
		if err != nil || n < count || strconv.Itoa(n) != entry.Name() {
			continue
		}
		removeGroup(filepath.Join(git, entry.Name()))
	}
}

// memoryKills reads the oom_kill count of a control group, or -1 when it
// has none.
func memoryKills(dir string) int64 {
	data, err := os.ReadFile(filepath.Join(dir, "memory.events"))
	if err != nil {
		return -1
	}
	for line := range strings.Lines(string(data)) {
		name, value, ok := strings.Cut(line, " ")
		if !ok || name != "oom_kill" {
			continue
		}
		if n, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64); err == nil {
			return n
		}
	}
	return -1
}

// writeError names the file a write failed on and, where its errno tells,
// why.
func writeError(err error, file string) error {
	if hint := writeHint(err, filepath.Base(file)); hint != "" {
		return fmt.Errorf("cannot write %s: %s: %w", file, hint, err)
	}
	return fmt.Errorf("cannot write %s: %w", file, err)
}

// unescapeMount decodes the octal escapes of a mountinfo field: the kernel
// writes a space as \040.
func unescapeMount(field string) string {
	var out strings.Builder
	for i := 0; i < len(field); {
		if field[i] == '\\' && i+3 < len(field) {
			if value, err := strconv.ParseUint(field[i+1:i+4], 8, 8); err == nil {
				out.WriteByte(byte(value))
				i += 4
				continue
			}
		}
		out.WriteByte(field[i])
		i++
	}
	return out.String()
}
