package nativegit

import (
	"context"
	"os/exec"

	"gitlab.com/banyan-vcs/git-cdn/internal/cgroup"
)

// scopeKey carries the repository scope the Git processes of a context
// belong to.
type scopeKey struct{}

// ForScope returns a context whose Git processes run in the control group
// of the repository scope key. It changes nothing without control groups.
func ForScope(ctx context.Context, key string) context.Context {
	return context.WithValue(ctx, scopeKey{}, key)
}

func scopeFrom(ctx context.Context) string {
	key, _ := ctx.Value(scopeKey{}).(string)
	return key
}

// EnableCgroups confines every Git process the runner starts to the control
// group of its repository scope. The probe runs one short command through
// the placement every later process takes, so a service that cannot move
// processes into its groups fails here, at start, with the reason.
func (r *Runner) EnableCgroups(ctx context.Context, groups cgroup.Confiner) error {
	if err := groups.Probe(func() *exec.Cmd {
		cmd := exec.CommandContext(ctx, r.Binary, "--version")
		cmd.Env = Environment(nil)
		configureProcess(cmd)
		return cmd
	}); err != nil {
		return err
	}
	r.groups = groups
	return nil
}

// MemoryKills reports how many Git processes the kernel killed for the
// memory limit of their control group.
func (r *Runner) MemoryKills() uint64 {
	if r.groups == nil {
		return 0
	}
	return r.groups.Kills()
}

// Cgroups describes the control groups of the Git processes.
func (r *Runner) Cgroups() cgroup.Status {
	if r.groups == nil {
		return cgroup.Status{}
	}
	return r.groups.Status()
}

// Confined reports whether Git processes run in control groups.
func (r *Runner) Confined() bool { return r.groups != nil }

// Close releases what the control groups hold. Every Git process has
// finished by then.
func (r *Runner) Close() error {
	if r.groups == nil {
		return nil
	}
	return r.groups.Close()
}
