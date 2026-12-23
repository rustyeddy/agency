package develop

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"time"

	"github.com/rustyeddy/agency/internal/proc"
)

const (
	defaultCheckTimeout = 10 * time.Minute
	checkTailLimit      = 2 << 10
)

// Check is one command to run against a worktree. It is run without a shell.
type Check struct {
	// Argv is the executable, a name looked up on PATH or an absolute path,
	// followed by its arguments.
	Argv    []string
	Timeout time.Duration // Zero means 10 minutes.
}

// CheckResult is what one check did, as observed by this package.
type CheckResult struct {
	Argv []string
	// ExitCode is -1 if the command did not start or was killed by a signal.
	ExitCode int
	// Commit is HEAD of the worktree before the first check ran. It does not
	// say the tree was clean: uncommitted changes are checked too.
	Commit     string
	StdoutTail string // The last 2 KiB.
	StderrTail string // The last 2 KiB.
	Err        string // Empty means the check passed.
}

// RunChecks runs checks in order in the worktree at dir and stops at the first
// that fails. Each gets only PATH and HOME.
//
// The results cover the checks that ran, a failing one last. The error is
// non-nil if any check failed, ctx was cancelled, or the checks could not be
// run at all; only a nil error means every check passed.
//
// RunChecks itself writes nothing to the worktree or to git. The checks are not
// confined: whatever they write stays.
func RunChecks(ctx context.Context, dir string, checks []Check) ([]CheckResult, error) {
	if err := requireWorktree(dir); err != nil {
		return nil, fmt.Errorf("run checks: %w", err)
	}
	head, err := git(ctx, dir, "rev-parse", "--verify", "HEAD")
	if err != nil {
		return nil, fmt.Errorf("run checks: %w", err)
	}
	var results []CheckResult
	for i, c := range checks {
		if err := ctx.Err(); err != nil {
			return results, fmt.Errorf("run checks: %w", err)
		}
		res := CheckResult{Argv: slices.Clone(c.Argv), ExitCode: -1, Commit: head}
		err := runCheck(ctx, dir, c, &res)
		if err != nil {
			res.Err = err.Error()
		}
		results = append(results, res)
		if err != nil {
			return results, fmt.Errorf("run checks: check %d %q failed: %w", i+1, c.Argv, err)
		}
	}
	return results, nil
}

// runCheck runs c and fills in what it did. It does not use proc.Run, which
// keeps the start of the output and not its end.
func runCheck(ctx context.Context, dir string, c Check, res *CheckResult) error {
	if len(c.Argv) == 0 {
		return errors.New("check has no command")
	}
	exe, err := proc.LookPath(c.Argv[0], os.Getenv("PATH"))
	if err != nil {
		return err
	}
	timeout := c.Timeout
	if timeout == 0 {
		timeout = defaultCheckTimeout
	}
	tctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(tctx, exe, c.Argv[1:]...)
	cmd.Dir, cmd.WaitDelay = dir, proc.WaitDelay
	cmd.Env = proc.Env(os.Getenv, []string{"PATH", "HOME"})
	stdout, stderr := &tail{}, &tail{}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	proc.Isolate(cmd)
	err = cmd.Run()
	proc.KillGroup(cmd)
	res.StdoutTail, res.StderrTail = string(stdout.buf), string(stderr.buf)
	if cmd.ProcessState != nil {
		res.ExitCode = cmd.ProcessState.ExitCode()
	}
	switch {
	case ctx.Err() != nil:
		return ctx.Err()
	case tctx.Err() != nil:
		return fmt.Errorf("%w after %s and was killed", proc.ErrTimeout, timeout)
	case errors.Is(err, exec.ErrWaitDelay):
		return errors.New("command left a process holding its output open; killed")
	}
	return err
}

// tail keeps the last checkTailLimit bytes written to it.
type tail struct{ buf []byte }

func (t *tail) Write(p []byte) (int, error) {
	n := len(p)
	if len(p) > checkTailLimit {
		p = p[len(p)-checkTailLimit:]
	}
	if over := len(t.buf) + len(p) - checkTailLimit; over > 0 {
		t.buf = t.buf[:copy(t.buf, t.buf[over:])]
	}
	t.buf = append(t.buf, p...)
	return n, nil
}
