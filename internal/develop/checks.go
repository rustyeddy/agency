package develop

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/rustyeddy/agency/internal/proc"
)

const (
	defaultCheckTimeout = 10 * time.Minute
	checkTailLimit      = 2 << 10

	// boxGoCache is where a check's container has its Go build cache.
	boxGoCache = "/var/cache/agency/go-build"
)

// Check is one command to run against a worktree. It is run without a shell.
type Check struct {
	// Argv is the executable, a name looked up on PATH (the image's, or the
	// host's in Host mode) or an absolute path, followed by its arguments.
	Argv    []string
	Timeout time.Duration // Zero means CheckOptions.Timeout.
}

// ErrCheckNotRun is wrapped by RunChecks' error when podman exits 125, which
// says podman itself failed: it is not the check's verdict. The check still
// counts as failed. A check that itself exits 125 cannot be told apart.
var ErrCheckNotRun = errors.New("podman failed, so the check may not have run")

// errCheckNotStarted is wrapped by the error of a check whose process was never
// started, such as one naming no executable.
var errCheckNotStarted = errors.New("the check was not started")

// CheckOptions says where RunChecks runs checks.
type CheckOptions struct {
	// Image is a local container image to run each check in; it is never
	// pulled. Required unless Host is true.
	Image string
	// Timeout is for a check that names none. Zero means 10 minutes.
	Timeout time.Duration
	// Host runs checks directly on the host, with NO isolation: as the
	// operator, with the operator's HOME, files, network and stored
	// credentials (gh, git credential helpers, ~/.ssh). Image and PodmanPath
	// are then ignored. Only for repositories the operator marked
	// trust_host_checks.
	Host bool
	// PodmanPath is the podman executable; empty means "podman" on PATH.
	PodmanPath string
	// GoCache is the host directory that keeps the Go build cache of
	// containerized checks. Empty means agency/check-gocache under
	// os.UserCacheDir, and it may only name that directory or one below it. It is
	// created with mode 0700 if missing. Host builds must never use it: a check
	// can write anything there. Refused are a path with a symlink at or below
	// "agency" (or, if outside, one that is not lexically under the cache
	// directory), a directory there that the operator does not own or that group
	// or others can write to, and one that is, holds or is inside the host's
	// GOCACHE, with the symlinks of as much of each path as exists resolved.
	// os.UserCacheDir and the directories above it are trusted and not checked.
	// Not used in Host mode.
	GoCache string

	// beforeEach, if set, is called just before each check is run, and ran once
	// its result is known, before afterEach.
	beforeEach func(Check)
	ran        func(Check, CheckResult)

	// afterEach, if set, is called after each check that ran, failed ones
	// included. An error stops the run of checks.
	afterEach func(Check) error
}

// CheckResult is what one check did, as observed by this package.
type CheckResult struct {
	Argv []string `json:"argv"`
	// ExitCode is, in Host mode, -1 if the command did not start or was killed
	// by a signal. In a container it is what podman reports: 128 plus the signal
	// number if the command was killed by one, 125 if podman itself failed (see
	// ErrCheckNotRun), 126 or 127 if the command could not be run (or itself
	// exited so), 255 at podman's own --timeout; -1 only if the podman client
	// did not start or was itself killed.
	ExitCode int `json:"exit_code"`
	// Commit is HEAD of the worktree just before this check ran. It does not
	// say the tree was clean: uncommitted changes are checked too.
	Commit     string `json:"commit"`
	StdoutTail string `json:"stdout_tail"` // The last 2 KiB.
	StderrTail string `json:"stderr_tail"` // The last 2 KiB.
	Err        string `json:"error"`       // Empty means the check passed.
}

// RunChecks runs checks in order in the worktree at dir and stops at the first
// that fails. dir must be the root of a linked git worktree and checks must not
// be empty.
//
// The results cover the checks that ran, a failing one last. The error is
// non-nil if any check failed, ctx was cancelled, or the checks could not be
// run at all; only a nil error means every check passed.
//
// A check during which HEAD changes fails. HEAD is compared only before and
// after, so a check that moves it and moves it back is not detected.
//
// Unless opts.Host is set, each check runs in its own rootless Podman container
// (see "Podman" at ClaudeCoder for what is required of the host) made from
// opts.Image and removed afterwards. The image is looked for before the first
// check: if it is not in podman's local storage, there are no results. A
// container has no network, a read-only
// root, a private /tmp (also its HOME), limits on processes, memory and CPU,
// and none of the host's environment. Of the host's files it sees only these,
// at their host paths:
//
//   - the worktree, writable, except its .git file;
//   - the repository's git common directory, read-only: all of its history and
//     its configuration, including anything secret stored there, such as a
//     token in a remote URL;
//   - the Go module cache, read-only, when it exists on the host;
//
// and, not at its host path, a Go build cache kept for checks alone (see
// CheckOptions.GoCache), writable, as the container's GOCACHE. The host's own
// build cache is never mounted.
//
// Its /etc/hosts names only localhost.
//
// What this does not isolate. The kernel is shared with the host. Whatever a
// check writes to the worktree stays, and host tools run there later may act on
// it (a Makefile, a nested .git). The checks' build cache persists and is shared
// by all runs that name it, whatever the repository: a hostile check can plant
// entries in it that later checks trust, and so falsify their results. A check's
// output is returned to the caller.
//
// The host's GOCACHE and agency's own directories (under os.UserCacheDir) must
// not be inside the worktree, which is mounted writable.
//
// RunChecks itself writes nothing to the worktree or to git. In Host mode each
// check inherits only PATH and HOME and nothing else is restricted.
func RunChecks(ctx context.Context, dir string, checks []Check, opts CheckOptions) ([]CheckResult, error) {
	if len(checks) == 0 {
		return nil, errors.New("run checks: no checks to run")
	}
	if !opts.Host && opts.Image == "" {
		return nil, errors.New("run checks: an image is required unless host execution is asked for")
	}
	if err := requireWorktree(ctx, dir); err != nil {
		return nil, fmt.Errorf("run checks: %w", err)
	}
	var box *checkBox
	if !opts.Host {
		var err error
		if box, err = newCheckBox(ctx, dir, opts); err != nil {
			return nil, fmt.Errorf("run checks: %w", err)
		}
	}
	var results []CheckResult
	for i, c := range checks {
		if err := ctx.Err(); err != nil {
			return results, fmt.Errorf("run checks: %w", err)
		}
		head, err := git(ctx, dir, "rev-parse", "--verify", "HEAD")
		if err != nil {
			return results, fmt.Errorf("run checks: %w", err)
		}
		res := CheckResult{Argv: slices.Clone(c.Argv), ExitCode: -1, Commit: head}
		if c.Timeout == 0 {
			c.Timeout = opts.Timeout
		}
		if opts.beforeEach != nil {
			opts.beforeEach(c)
		}
		err = runCheck(ctx, dir, box, c, &res)
		// Looked at even when ctx was cancelled during the check.
		hctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), headTimeout)
		after, herr := git(hctx, dir, "rev-parse", "--verify", "HEAD")
		cancel()
		switch {
		case herr != nil:
			err = errors.Join(fmt.Errorf("HEAD could not be read after the check (was %s): %w", head, herr), err)
		case after != head:
			// Marked here: a cancelled ctx can keep Deliver from looking again.
			moved := final(fmt.Errorf("HEAD moved from %s to %s", head, after))
			if err != nil {
				moved = fmt.Errorf("%w: %w", moved, err)
			}
			err = moved
		}
		if err != nil {
			res.Err = err.Error()
		}
		results = append(results, res)
		if opts.ran != nil {
			opts.ran(c, res)
		}
		if opts.afterEach != nil {
			if aerr := opts.afterEach(c); aerr != nil {
				return results, fmt.Errorf("run checks: %w", errors.Join(aerr, err))
			}
		}
		if err != nil {
			return results, fmt.Errorf("run checks: check %d %q failed: %w", i+1, c.Argv, err)
		}
	}
	return results, nil
}

// headTimeout bounds reading HEAD after a check, which ignores the caller's
// cancellation. A variable for tests.
var headTimeout = 10 * time.Second

// checkBox is what every containerized check of one run shares.
type checkBox struct {
	podman podmanSetup
	image  string
	args   []string // Mounts, working directory and environment.
}

func newCheckBox(ctx context.Context, dir string, opts CheckOptions) (*checkBox, error) {
	if err := checkImage(opts.Image); err != nil {
		return nil, err
	}
	exe, err := lookPodman(opts.PodmanPath, os.Getenv("PATH"))
	if err != nil {
		return nil, err
	}
	podman, err := preparePodman(ctx, exe)
	if err != nil {
		return nil, err
	}
	if err := requireImage(ctx, podman, opts.Image); err != nil {
		return nil, err
	}
	tree, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return nil, fmt.Errorf("worktree directory: %w", err)
	}
	common, err := git(ctx, tree, "rev-parse", "--git-common-dir")
	if err != nil {
		return nil, err
	}
	if !filepath.IsAbs(common) {
		common = filepath.Join(tree, common)
	}
	if common, err = filepath.EvalSymlinks(common); err != nil {
		return nil, fmt.Errorf("git common directory: %w", err)
	}
	modCache, hostBuildCache, err := goCaches(ctx)
	if err != nil {
		return nil, err
	}
	buildCache, err := checkGoCache(opts.GoCache, hostBuildCache)
	if err != nil {
		return nil, err
	}
	args, err := worktreeMounts(tree)
	if err != nil {
		return nil, err
	}
	env := []string{"HOME=/tmp", "GOPROXY=off", "GOTOOLCHAIN=local", "GOFLAGS=-mod=readonly",
		"PATH=/usr/local/go/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"}
	for _, m := range []struct{ src, dst, mode, env string }{
		{common, common, "ro", ""}, {modCache, modCache, "ro", "GOMODCACHE"},
		{buildCache, boxGoCache, "rw", "GOCACHE"},
	} {
		if m.src == "" {
			continue
		}
		v, err := volume(m.src, m.dst, m.mode)
		if err != nil {
			return nil, err
		}
		args = append(args, "-v", v)
		if m.env != "" {
			env = append(env, m.env+"="+m.dst)
		}
	}
	for _, e := range env {
		args = append(args, "--env", e)
	}
	return &checkBox{podman: podman, image: opts.Image, args: args}, nil
}

// checkGoCache returns the build cache directory for containerized checks, path
// or the default, made if missing. It must be the default or below it (see
// privateDir), and not overlap hostCache, the host's GOCACHE.
func checkGoCache(path, hostCache string) (string, error) {
	base, err := os.UserCacheDir()
	if err != nil {
		return "", fmt.Errorf("check build cache: %w", err)
	}
	parts := []string{"agency", "check-gocache"}
	root, err := privateDir(base, parts...)
	if err != nil {
		return "", fmt.Errorf("check build cache: %w", err)
	}
	real := root
	if path != "" {
		if !filepath.IsAbs(path) {
			return "", fmt.Errorf("check build cache %q must be an absolute path", path)
		}
		if _, err := resolvePath(path); err != nil {
			return "", fmt.Errorf("check build cache: %w", err)
		}
		// Under the root as configured, or as resolved.
		rel, err := filepath.Rel(filepath.Join(base, parts[0], parts[1]), path)
		if err != nil || !filepath.IsLocal(rel) {
			rel, err = filepath.Rel(root, path)
		}
		if err != nil || !filepath.IsLocal(rel) {
			return "", fmt.Errorf("check build cache %s is not under %s", path, root)
		}
		if rel != "." {
			parts = append(parts, strings.Split(rel, string(filepath.Separator))...)
			if real, err = privateDir(base, parts...); err != nil {
				return "", fmt.Errorf("check build cache: %w", err)
			}
		}
		// What was asked for, followed as the system would, is what is mounted.
		resolved, err := resolvePath(path)
		if err != nil {
			return "", fmt.Errorf("check build cache: %w", err)
		}
		if resolved != real {
			return "", fmt.Errorf("check build cache %s resolves to %s, not to %s", path, resolved, real)
		}
	}
	if hostCache == "" {
		return real, nil
	}
	host, err := resolvePath(hostCache) // It need not be made yet.
	if err != nil {
		return "", fmt.Errorf("check build cache: the host's GOCACHE cannot be resolved: %w", err)
	}
	for _, pair := range [][2]string{{host, real}, {real, host}} {
		if rel, err := filepath.Rel(pair[0], pair[1]); err == nil && filepath.IsLocal(rel) {
			return "", fmt.Errorf("check build cache %s overlaps the host's GOCACHE %s", real, hostCache)
		}
	}
	return real, nil
}

// command is the podman argument list that runs argv in the container name.
func (b *checkBox) command(name string, timeout time.Duration, argv []string) []string {
	args := append(b.podman.run(name, timeout), "--network=none", "--tmpfs", "/tmp")
	args = append(append(args, b.args...), b.image)
	return append(args, argv...)
}

// runCheck runs c, in box or if that is nil on the host, and fills in what it
// did. It does not use proc.Run, which keeps the start of the output and not its
// end.
func runCheck(ctx context.Context, dir string, box *checkBox, c Check, res *CheckResult) error {
	if len(c.Argv) == 0 {
		return fmt.Errorf("%w: check has no command", errCheckNotStarted)
	}
	timeout := c.Timeout
	if timeout == 0 {
		timeout = defaultCheckTimeout
	}
	var exe, name string
	var args, env []string
	var err error
	if box == nil {
		if exe, err = proc.LookPath(c.Argv[0], os.Getenv("PATH")); err != nil {
			return fmt.Errorf("%w: %w", errCheckNotStarted, err)
		}
		args, env = c.Argv[1:], proc.Env(os.Getenv, []string{"PATH", "HOME"})
	} else {
		if name, err = containerName("agency-check-"); err != nil {
			return fmt.Errorf("%w: %w", errCheckNotStarted, err)
		}
		exe, args, env = box.podman.path, box.command(name, timeout, c.Argv), box.podman.env
		if err := box.podman.preStart(); err != nil {
			return fmt.Errorf("%w: %w", errCheckNotStarted, err)
		}
	}
	tctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(tctx, exe, args...)
	cmd.Dir, cmd.Env, cmd.WaitDelay = dir, env, proc.WaitDelay
	stdout, stderr := &tail{}, &tail{}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	proc.Isolate(cmd)
	err = cmd.Run()
	proc.KillGroup(cmd)
	res.StdoutTail, res.StderrTail = string(stdout.buf), string(stderr.buf)
	if cmd.ProcessState != nil {
		res.ExitCode = cmd.ProcessState.ExitCode()
	}
	// Whether the command ended by itself, not by a signal. Windows cannot tell
	// a killed process from one that exited.
	exited := cmd.ProcessState != nil && cmd.ProcessState.Exited() && runtime.GOOS != "windows"
	var killErr error
	if box != nil && cmd.Process != nil && (!exited || errors.Is(err, exec.ErrWaitDelay)) {
		killErr = killContainer(ctx, box.podman, name)
	}
	switch {
	case ctx.Err() != nil:
		return errors.Join(ctx.Err(), killErr)
	case tctx.Err() != nil && !exited:
		return errors.Join(fmt.Errorf("%w after %s and was killed", proc.ErrTimeout, timeout), killErr)
	case err != nil && cmd.ProcessState == nil:
		return errors.Join(fmt.Errorf("%w: %w", errCheckNotStarted, err), killErr)
	case errors.Is(err, exec.ErrWaitDelay):
		held := "command left a process holding its output open; killed"
		if killErr != nil {
			held = "command left a process holding its output open"
		}
		return errors.Join(errors.New(held), killErr)
	case exited && cmd.ProcessState.Success() && errors.Is(err, context.DeadlineExceeded):
		return nil // It finished just as the deadline passed.
	case err != nil && box != nil && res.ExitCode == 125:
		return errors.Join(fmt.Errorf("%w: %w", ErrCheckNotRun, err), killErr)
	case err != nil && box != nil && (res.ExitCode == 126 || res.ExitCode == 127):
		return errors.Join(fmt.Errorf("%w: the command may not have started (a shell returns this status too)", err), killErr)
	case err != nil:
		return errors.Join(err, killErr)
	}
	return nil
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
