//go:build linux

package cgroup

import (
	"bufio"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
)

// cgroup2SuperMagic is the filesystem type statfs reports for cgroup v2.
const cgroup2SuperMagic = 0x63677270

// Setup builds the repository groups of cfg and returns their manager.
// The service user must be able to manage the parent: the kernel lets a
// process move one into a control group only when the cgroup.procs of the
// two groups' common ancestor is writable, so the parent has to lie inside
// the subtree delegated to the service.
func Setup(cfg Config) (*Manager, error) {
	if cfg.Count < 1 {
		return nil, errors.New("control group count must be positive")
	}
	for _, limit := range []struct {
		name  string
		value int64
	}{{"memory bytes", cfg.MemoryBytes}, {"CPU quota", cfg.CPUQuotaUS}, {"total memory bytes", cfg.TotalMemoryBytes}, {"total CPU quota", cfg.TotalCPUQuotaUS}} {
		if limit.value < 0 {
			return nil, fmt.Errorf("%s must not be negative", limit.name)
		}
	}
	mount, own, err := ownCgroup()
	if err != nil {
		return nil, err
	}
	parent := filepath.Clean(cfg.Parent)
	if cfg.Parent == "" {
		parent = filepath.Join(mount, own)
	}
	if !strings.HasPrefix(parent, "/") {
		return nil, fmt.Errorf("git_cgroup_parent %s is not an absolute path", cfg.Parent)
	}
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return nil, writeError(err, parent)
	}
	var stat syscall.Statfs_t
	if err := syscall.Statfs(parent, &stat); err != nil {
		return nil, writeError(err, parent)
	}
	if stat.Type != cgroup2SuperMagic {
		return nil, fmt.Errorf("git_cgroup_parent %s is not on the cgroup v2 filesystem: %w", cfg.Parent, ErrUnsupported)
	}
	m := &Manager{parent: parent, memory: cfg.MemoryBytes, quota: cfg.CPUQuotaUS,
		watchMemory: cfg.MemoryBytes > 0 || cfg.TotalMemoryBytes > 0, placement: Fork}
	// A cgroup hands the cpu and memory controllers down only while it
	// holds no process. A service that starts in the parent moves into a
	// child of it; a parent that holds anything else cannot be used.
	if missing, _ := missingControllers(parent); len(missing) > 0 {
		if parent == filepath.Join(mount, own) {
			if err := leaveToChild(parent); err != nil {
				return nil, err
			}
		}
		if others := processesIn(parent); len(others) > 0 {
			return nil, fmt.Errorf("cannot give the %s controller to the children of %s: %d other processes still run there; git_cgroup_parent must be a control group the service manages alone",
				missing[0], parent, len(others))
		}
	}
	if err := build(parent, cfg); err != nil {
		return nil, err
	}
	m.groups = make([]*bucket, cfg.Count+1)
	for i, name := range groupNames(cfg.Count) {
		path := filepath.Join(parent, gitGroup, name)
		fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_CLOEXEC|syscall.O_DIRECTORY, 0)
		if err != nil {
			m.Close()
			return nil, fmt.Errorf("cannot open control group %s: %w", path, err)
		}
		b := &bucket{manager: m, path: path, fd: fd}
		if m.watchMemory {
			// Kills of an earlier run are not this run's.
			b.oom.Store(max(memoryKills(path), 0))
		}
		m.groups[i] = b
	}
	return m, nil
}

// Start starts cmd inside the group. With Fork the kernel creates the
// process there; otherwise it starts where the service runs and is moved in
// at once. A process that cannot be moved is killed: none of them runs on
// outside its group.
func (g *group) Start(cmd *exec.Cmd) error {
	if g.bucket.manager.placement == Fork && g.bucket.fd >= 0 {
		if cmd.SysProcAttr == nil {
			cmd.SysProcAttr = &syscall.SysProcAttr{}
		}
		cmd.SysProcAttr.UseCgroupFD = true
		cmd.SysProcAttr.CgroupFD = g.bucket.fd
		if err := cmd.Start(); err != nil {
			if errors.Is(err, fs.ErrPermission) {
				return fmt.Errorf("cannot create Git processes in %s: the kernel lets this user do that only inside the control group subtree delegated to it: %w", g.bucket.path, err)
			}
			return err
		}
		return nil
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	if err := moveTo(g.bucket.path, cmd.Process.Pid); err != nil {
		cmd.Process.Kill()
		cmd.Wait()
		return err
	}
	return nil
}

// moveTo moves pid into the control group at dir. A process that has
// already exited is left alone: it cannot run outside its group any more.
func moveTo(dir string, pid int) error {
	file := filepath.Join(dir, "cgroup.procs")
	err := os.WriteFile(file, []byte(strconv.Itoa(pid)+"\n"), 0o644)
	switch {
	case err == nil, errors.Is(err, syscall.ESRCH):
		return nil
	case errors.Is(err, fs.ErrPermission):
		return fmt.Errorf("cannot move Git processes into %s: the kernel lets this user do that only inside the control group subtree delegated to it: %w", dir, err)
	}
	return writeError(err, file)
}

// forkPlacementUnsupported reports whether the kernel refused to create a
// process in its group — no clone3 with CLONE_INTO_CGROUP, or a seccomp
// filter that blocks it — which leaves moving the process in after fork.
func forkPlacementUnsupported(err error) bool {
	return errors.Is(err, syscall.ENOSYS) || errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EINVAL)
}

func writeHint(err error, name string) string {
	switch {
	case errors.Is(err, syscall.EBUSY):
		if name == "cgroup.procs" {
			return "the group hands the cpu and memory controllers to its children, so it takes no process"
		}
		return "processes still run in it"
	case errors.Is(err, syscall.EROFS):
		return "the cgroup filesystem is read-only"
	case errors.Is(err, syscall.ENOENT) && name == "cgroup.subtree_control":
		return "the controller is not available here"
	case errors.Is(err, fs.ErrPermission):
		return "the cgroup is not writable by this user"
	}
	return ""
}

func closeDir(fd int) error { return syscall.Close(fd) }

// removeGroup removes the control group at dir. The kernel refuses one that
// still holds processes, which leaves it for a later start. Off cgroupfs
// the group is a stand-in that holds ordinary files.
func removeGroup(dir string) error {
	if err := syscall.Rmdir(dir); err == nil || !errors.Is(err, syscall.ENOTEMPTY) {
		return err
	}
	return os.RemoveAll(dir)
}

// ownCgroup returns the mount point of the cgroup v2 filesystem and the
// service's own control group below it.
func ownCgroup() (mount, own string, err error) {
	mount, err = cgroup2Mount()
	if err != nil {
		return "", "", err
	}
	data, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return "", "", err
	}
	for line := range strings.Lines(string(data)) {
		// Each line keeps its terminating newline.
		if path, ok := strings.CutSuffix(line, "\n"); ok {
			line = path
		}
		if path, ok := strings.CutPrefix(line, "0::"); ok {
			return mount, path, nil
		}
	}
	return "", "", errors.New("cgroup v2 is not in use: the cpu and memory controllers are attached to a v1 hierarchy")
}

// cgroup2Mount returns the mount point of the cgroup v2 filesystem. The
// mount that shows this process's own subtree is rooted at /. It may be
// read-only, which every write then reports.
func cgroup2Mount() (string, error) {
	mounts, err := os.Open("/proc/self/mountinfo")
	if err != nil {
		return "", err
	}
	defer mounts.Close()
	var found string
	scanner := bufio.NewScanner(mounts)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		// id parent major:minor root mount options [optional ...] - type source super-options
		separator := slices.Index(fields, "-")
		if len(fields) < 9 || separator < 0 || separator+3 >= len(fields) || fields[separator+1] != "cgroup2" || fields[3] != "/" {
			continue
		}
		mount := unescapeMount(fields[4])
		if slices.Contains(strings.Split(fields[6], ","), "rw") && slices.Contains(fields[separator+3:], "rw") {
			return mount, nil
		}
		found = mount
	}
	if err := scanner.Err(); err != nil {
		return "", err
	}
	if found != "" {
		return found, nil
	}
	return "", ErrUnsupported
}

// daemonGroup takes the service process when it starts in the parent: a
// control group that hands the cpu and memory controllers down to its
// children cannot hold processes of its own.
const daemonGroup = "daemon"

// leaveToChild moves the service out of the parent into a child of it, so
// that the parent holds no process of this service.
func leaveToChild(parent string) error {
	dir := filepath.Join(parent, daemonGroup)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return writeError(err, dir)
	}
	if err := moveTo(dir, os.Getpid()); err != nil {
		return fmt.Errorf("cannot move this service out of %s: %w", parent, err)
	}
	return nil
}

// missingControllers names the controllers the children of dir lack.
func missingControllers(dir string) ([]string, error) {
	have, err := enabledControllers(dir)
	if err != nil {
		return nil, err
	}
	var missing []string
	for _, controller := range controllers {
		if !have[controller] {
			missing = append(missing, controller)
		}
	}
	return missing, nil
}

// processesIn lists the processes that run in the control group at dir.
func processesIn(dir string) []string {
	data, err := os.ReadFile(filepath.Join(dir, "cgroup.procs"))
	if err != nil {
		return nil
	}
	return strings.Fields(string(data))
}
