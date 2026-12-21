package nativegit

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"gitlab.com/banyan-vcs/git-cdn/internal/cgroup"
	"gitlab.com/banyan-vcs/git-cdn/internal/histogram"
	"gitlab.com/banyan-vcs/git-cdn/internal/logging"
)

type Runner struct {
	Binary string
	slots  *slots
	logger *slog.Logger
	// groups confines the Git processes to control groups; nil leaves
	// them where the service runs.
	groups cgroup.Confiner
	// queueWait is how long commands waited for a slot, bulk and short
	// apart.
	queueWait histogram.Group
}

type Option func(*Runner)

func WithLogger(logger *slog.Logger) Option {
	return func(r *Runner) { r.logger = logger }
}

func (r *Runner) Logger() *slog.Logger {
	if r == nil || r.logger == nil {
		return slog.Default()
	}
	return r.logger
}

// QueueWait is how long Git commands waited for a process slot, "bulk" and
// "short" apart: the classes of bulkCommand.
func (r *Runner) QueueWait() *histogram.Group {
	if r == nil {
		return nil
	}
	return &r.queueWait
}

// commandClass names a command's class for the queue-wait histogram.
func commandClass(bulk bool) string {
	if bulk {
		return "bulk"
	}
	return "short"
}

func New(binary string, concurrency int, options ...Option) (*Runner, error) {
	path, err := exec.LookPath(binary)
	if err != nil {
		return nil, err
	}
	path, err = filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	r := &Runner{Binary: path, slots: newSlots(concurrency)}
	for _, option := range options {
		option(r)
	}
	return r, nil
}

// baseEnvironment filters the process environment once; every spawned git
// inherits the same stable prefix, so a process-heavy request path does not
// re-walk os.Environ per invocation.
var (
	baseEnvOnce sync.Once
	baseEnv     []string
)

func baseEnvironment() []string {
	baseEnvOnce.Do(func() {
		for _, v := range os.Environ() {
			name, _, _ := strings.Cut(v, "=")
			if strings.HasPrefix(name, "GIT_") || strings.HasPrefix(name, "SSH_") || name == "LANG" || name == "LC_ALL" || strings.EqualFold(name, "http_proxy") || strings.EqualFold(name, "https_proxy") || strings.EqualFold(name, "all_proxy") || strings.EqualFold(name, "no_proxy") {
				continue
			}
			baseEnv = append(baseEnv, v)
		}
	})
	return baseEnv
}

func Environment(extra map[string]string) []string {
	env := append([]string{}, baseEnvironment()...)
	defaults := map[string]string{
		"GIT_CONFIG_NOSYSTEM": "1", "GIT_CONFIG_GLOBAL": os.DevNull,
		"GIT_TERMINAL_PROMPT": "0", "GIT_NO_LAZY_FETCH": "1",
		"GIT_ATTR_NOSYSTEM": "1", "LANG": "C", "LC_ALL": "C", "NO_PROXY": "*",
		// Internal ref transactions must not derive an email through hostname/DNS lookup.
		"GIT_COMMITTER_NAME": "Git CDN", "GIT_COMMITTER_EMAIL": "git-cdn@example.invalid",
	}
	for k, v := range extra {
		defaults[k] = v
	}
	for k, v := range defaults {
		env = append(env, k+"="+v)
	}
	return env
}

func ConfigEnvironment(pairs [][2]string) map[string]string {
	env := map[string]string{"GIT_CONFIG_COUNT": strconv.Itoa(len(pairs))}
	for i, pair := range pairs {
		env["GIT_CONFIG_KEY_"+strconv.Itoa(i)] = pair[0]
		env["GIT_CONFIG_VALUE_"+strconv.Itoa(i)] = pair[1]
	}
	return env
}

type cancellingWriter struct {
	w      io.Writer
	cancel context.CancelFunc
	err    error
}

func (w *cancellingWriter) Write(p []byte) (int, error) {
	n, err := w.w.Write(p)
	if err != nil {
		w.err = err
		w.cancel()
	}
	return n, err
}

func (r *Runner) Run(ctx context.Context, dir string, stdin io.Reader, stdout io.Writer, env map[string]string, args ...string) (err error) {
	started := time.Now()
	var queueTime time.Duration
	defer func() {
		attrs := []slog.Attr{slog.String("command", commandName(args)), slog.Int64("duration_ms", time.Since(started).Milliseconds()),
			slog.Int64("queue_wait_ms", queueTime.Milliseconds()), slog.Bool("success", err == nil)}
		attrs = append(attrs, logging.ErrorAttrs(err)...)
		logging.Logger(ctx, r.Logger()).LogAttrs(ctx, slog.LevelDebug, "native Git command completed", attrs...)
	}()
	if err := ctx.Err(); err != nil {
		return err
	}
	bulk := bulkCommand(args)
	release, err := r.slots.acquire(ctx, bulk)
	if err != nil {
		return err
	}
	queueTime = time.Since(started)
	r.queueWait.Observe(queueTime, commandClass(bulk))
	defer release()
	childCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(childCtx, r.Binary, args...)
	output := &cancellingWriter{w: stdout, cancel: cancel}
	// Git's stderr can contain upstream-provided text or authentication
	// data: it is kept only to classify a failure and never leaves Run.
	problems := &stderrTail{}
	cmd.Dir, cmd.Stdin, cmd.Stdout, cmd.Stderr = dir, stdin, output, problems
	cmd.Env = Environment(env)
	configureProcess(cmd)
	// The time a terminated Git process gets to exit, and its children to
	// let go of the pipes, before it is killed and the pipes are closed.
	cmd.WaitDelay = 2 * time.Second
	var group cgroup.Group
	if r.groups != nil {
		group = r.groups.Group(scopeFrom(ctx))
	}
	// err is the named result on purpose: the deferred event reports it,
	// and a shadowed one would report every failure as a success. A
	// process that did not start has nothing of Git's to classify, so its
	// error is returned as it is.
	err = start(cmd, group)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	if err = cmd.Wait(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if output.err != nil {
			return fmt.Errorf("git output failed: %w", output.err)
		}
		if group != nil && group.Killed(err) {
			logging.Logger(ctx, r.Logger()).WarnContext(ctx, "Git process killed by its memory limit", "command", commandName(args), "cgroup", group.Path())
			return &Error{Kind: FailureMemoryKilled, Err: err}
		}
		return &Error{Kind: failureKind(problems.bytes()), Err: err}
	}
	return nil
}

// start runs cmd inside its control group. Without one it runs where the
// service does.
func start(cmd *exec.Cmd, group cgroup.Group) error {
	if group == nil {
		return cmd.Start()
	}
	return group.Start(cmd)
}

func commandName(args []string) string {
	for _, arg := range args {
		switch arg {
		case "init", "fetch", "upload-pack", "receive-pack", "index-pack", "rev-list", "update-ref", "for-each-ref", "cat-file", "merge-base", "repack", "prune", "commit-graph", "multi-pack-index", "symbolic-ref", "rev-parse":
			return arg
		}
	}
	return "other"
}

// MetadataOutputLimit bounds what one metadata command may return in
// memory. Tests lower it to exercise callers' handling of oversized output.
var MetadataOutputLimit = 16 << 20

func (r *Runner) Output(ctx context.Context, dir string, input string, args ...string) ([]byte, error) {
	var b bytes.Buffer
	err := r.Run(ctx, dir, strings.NewReader(input), &boundedOutput{buffer: &b, left: MetadataOutputLimit}, nil, args...)
	return b.Bytes(), err
}

// ErrOutputLimit is returned when a metadata command prints more than the
// in-memory output bound. Callers that ask for an open-ended listing use it
// to tell an oversized answer from a failed command.
var ErrOutputLimit = errors.New("git metadata output exceeds limit")

type boundedOutput struct {
	buffer *bytes.Buffer
	left   int
}

func (w *boundedOutput) Write(p []byte) (int, error) {
	if len(p) > w.left {
		return 0, ErrOutputLimit
	}
	w.left -= len(p)
	return w.buffer.Write(p)
}
