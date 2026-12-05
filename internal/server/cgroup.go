package server

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"gitlab.com/banyan-vcs/git-cdn/internal/cgroup"
	"gitlab.com/banyan-vcs/git-cdn/internal/config"
	"gitlab.com/banyan-vcs/git-cdn/internal/nativegit"
)

// confineGit builds the control groups of the Git processes and hands them
// to the runner. From here on every Git process runs in the group of its
// repository scope. A service that configured groups and cannot use them
// does not start: running on unconfined would look isolated and not be.
func confineGit(c config.Config, git *nativegit.Runner, logger *slog.Logger) error {
	groups, err := cgroup.Setup(cgroup.Config{
		Parent: c.GitCgroupParent, Count: c.GitCgroupCount,
		MemoryBytes: c.GitCgroupMemoryBytes, CPUQuotaUS: c.GitCgroupCPUQuotaUS,
		TotalMemoryBytes: c.GitCgroupTotalMemoryBytes, TotalCPUQuotaUS: c.GitCgroupTotalCPUQuotaUS,
	})
	if err != nil {
		return fmt.Errorf("cannot confine Git processes to control groups: %w", err)
	}
	probe, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := git.EnableCgroups(probe, groups); err != nil {
		groups.Close()
		return fmt.Errorf("cannot confine Git processes to control groups: %w", err)
	}
	status := git.Cgroups()
	logger.Info("Git cgroups ready", "parent", status.Parent, "buckets", status.Buckets, "placement", status.Placement,
		"memory_bytes", status.MemoryBytes, "cpu_quota_us", status.CPUQuotaUS)
	return nil
}
