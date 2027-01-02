package develop

// A trial merge of two commits and the checks of the result, without touching a
// ref, a branch or the checkout's working tree.

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Trial is a merge of Commit into Tip to be checked.
type Trial struct {
	Checkout    string // The root of the checkout, which has both commits.
	Tip, Commit string // Full SHAs.
	// Dir is where the worktree of the result is made, and removed again. It must
	// be absolute, clean, outside the checkout and not exist.
	Dir string
}

// ConflictError says that the two commits of a trial do not merge.
type ConflictError struct {
	Commit, Tip string
	Paths       []string
}

func (e *ConflictError) Error() string {
	return fmt.Sprintf("commit %s conflicts with %s in %s", e.Commit, e.Tip, names(e.Paths))
}

// trialRemoveTimeout bounds removing the worktree of a trial, which ignores the
// caller's cancellation, as reading its status after a check does.
const trialRemoveTimeout = time.Minute

var trialSHA = regexp.MustCompile(`^[0-9a-f]{40}$`)

// RunTrial merges t.Commit into t.Tip and runs checks on the result, in a
// worktree at t.Dir that it removes again in every case. It returns the merged
// tree and the results, as RunChecks does. Conflicts are a *ConflictError. A
// check that leaves HEAD moved, or a file changed or untracked, fails. progress,
// if not nil, is told of the checks, with round 0.
//
// A configuration that names a merge driver is refused: a driver is a command,
// and GitHub does not run it. A failure to remove the worktree is an error,
// which names the directory that was left.
func RunTrial(ctx context.Context, t Trial, checks []Check, opts CheckOptions, progress func(Event)) (tree string, results []CheckResult, err error) {
	if len(checks) == 0 {
		return "", nil, errors.New("trial merge: no checks to run")
	}
	if !trialSHA.MatchString(t.Tip) || !trialSHA.MatchString(t.Commit) {
		return "", nil, fmt.Errorf("trial merge: %q and %q must be full commit SHAs", t.Tip, t.Commit)
	}
	root, err := filepath.EvalSymlinks(t.Checkout)
	if err != nil {
		return "", nil, fmt.Errorf("trial merge: checkout %s: %w", t.Checkout, err)
	}
	dir := t.Dir
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir {
		return "", nil, fmt.Errorf("trial merge: worktree directory %q must be an absolute, clean path", dir)
	}
	if _, err := os.Lstat(dir); err == nil {
		return "", nil, fmt.Errorf("trial merge: worktree directory %s already exists", dir)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", nil, fmt.Errorf("trial merge: worktree directory %s: %w", dir, err)
	}
	if inside, err := within(root, dir); err != nil {
		return "", nil, fmt.Errorf("trial merge: worktree directory %s: %w", dir, err)
	} else if inside {
		return "", nil, fmt.Errorf("trial merge: worktree directory %s is inside the checkout %s", dir, root)
	}

	tree, merged, err := trialMerge(ctx, root, t.Tip, t.Commit)
	if err != nil {
		return "", nil, err
	}
	hooks, err := hookOverrides(ctx, root)
	if err != nil {
		return "", nil, fmt.Errorf("trial merge: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return "", nil, fmt.Errorf("trial merge: %w", err)
	}

	// As in CreateWorktree, cancellation does not cut off the add.
	addCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), addTimeout)
	defer cancel()
	_, addErr := runGit(addCtx, root, hooks, "worktree", "add", "--detach", "--no-checkout", dir, merged)
	defer func() {
		// A failed add may have left nothing.
		if _, serr := os.Lstat(dir); addErr != nil && errors.Is(serr, fs.ErrNotExist) {
			return
		}
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), trialRemoveTimeout)
		defer cancel()
		if _, rerr := runGit(rctx, root, hooks, "worktree", "remove", "--force", dir); rerr != nil {
			err = errors.Join(err, fmt.Errorf("trial merge: the worktree %s was left, remove it yourself: %w", dir, rerr))
		}
	}()
	if addErr != nil {
		return "", nil, fmt.Errorf("trial merge: add worktree %s: %w", dir, addErr)
	}
	if err := checkoutUnfiltered(ctx, dir, hooks); err != nil {
		return "", nil, fmt.Errorf("trial merge: check out worktree %s: %w", dir, err)
	}

	if progress != nil {
		var began time.Time
		opts.beforeEach = func(c Check) {
			progress(StageStarted{Stage: StageCheck, Argv: slices.Clone(c.Argv)})
			began = time.Now()
		}
		opts.ran = func(c Check, res CheckResult) {
			progress(StageEnded{Stage: StageCheck, Argv: slices.Clone(c.Argv), Elapsed: time.Since(began), Failed: res.Err != ""})
		}
	}
	var left error // Why a check left the worktree unusable.
	opts.afterEach = func(Check) error {
		left = unchangedByCheck(ctx, dir)
		return left
	}
	results, err = RunChecks(ctx, dir, checks, opts)
	// The result of a check that passed but left something says so too.
	if n := len(results); left != nil && n > 0 && results[n-1].Err == "" {
		results[n-1].Err = left.Error()
	}
	return tree, results, err
}

// trialMerge merges commit into tip, making only objects, and returns the merged
// tree and a commit of it with both parents.
func trialMerge(ctx context.Context, root, tip, commit string) (tree, merged string, err error) {
	drivers, err := configOutput(ctx, root, "--null", "--name-only", "--get-regexp", `^merge\..*\.driver$`)
	if err != nil {
		return "", "", fmt.Errorf("trial merge: list merge drivers: %w", err)
	}
	if drivers != "" {
		return "", "", fmt.Errorf("trial merge: the git configuration names a merge driver (%s), which is a command that GitHub does not run",
			names(strings.Split(strings.TrimSuffix(drivers, "\x00"), "\x00")))
	}
	off, err := overrides(ctx, root)
	if err != nil {
		return "", "", fmt.Errorf("trial merge: %w", err)
	}
	config := append(slices.Clone(off), [2]string{"merge.renames", "true"},
		[2]string{"merge.directoryRenames", "conflict"}, [2]string{"merge.renormalize", "false"})
	res, err := runGitLimit(ctx, root, config, listLimit, "merge-tree", "--write-tree", "--name-only", "--no-messages", "-z", tip, commit)
	conflicted := err != nil && res.ExitCode == 1 && ctx.Err() == nil
	if err != nil && !conflicted {
		return "", "", fmt.Errorf("trial merge: %w", err)
	}
	if res.StdoutTruncated {
		return "", "", errors.New("trial merge: the output of git merge-tree is incomplete")
	}
	// The tree, then each conflicted path, all ended by NUL.
	fields := strings.Split(strings.TrimSuffix(string(res.Stdout), "\x00"), "\x00")
	tree = fields[0]
	if !trialSHA.MatchString(tree) {
		return "", "", errors.New("trial merge: cannot read the output of git merge-tree")
	}
	if conflicted {
		return "", "", &ConflictError{Commit: commit, Tip: tip, Paths: fields[1:]}
	}
	who := slices.Clone(off)
	for _, role := range []string{"user", "author", "committer"} {
		who = append(who, [2]string{role + ".name", "agency"}, [2]string{role + ".email", "agency@localhost"})
	}
	who = append(who, [2]string{"commit.gpgSign", "false"}, [2]string{"i18n.commitEncoding", "UTF-8"})
	res, err = runGit(ctx, root, who, "commit-tree", tree, "-p", tip, "-p", commit, "-m", "agency: trial merge of "+commit+" into "+tip)
	if err != nil {
		return "", "", fmt.Errorf("trial merge: %w", err)
	}
	merged = strings.TrimSpace(string(res.Stdout))
	if !trialSHA.MatchString(merged) {
		return "", "", errors.New("trial merge: cannot read the output of git commit-tree")
	}
	return tree, merged, nil
}

// unchangedByCheck fails if a tracked file of the worktree at dir differs from
// HEAD, or there is an untracked one. It is read even when ctx was cancelled.
func unchangedByCheck(ctx context.Context, dir string) error {
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), trialRemoveTimeout)
	defer cancel()
	off, err := overrides(sctx, dir)
	if err != nil {
		return fmt.Errorf("the worktree could not be looked at after the check: %w", err)
	}
	// Submodules are not looked into, so that nothing they configure runs.
	res, err := runGit(sctx, dir, off, "status", "--porcelain", "--untracked-files=all", "--ignore-submodules=all")
	if err != nil {
		return fmt.Errorf("the worktree could not be looked at after the check: %w", err)
	}
	if len(res.Stdout) != 0 {
		return fmt.Errorf("the check left files changed or untracked: %s",
			names(strings.Split(strings.TrimSuffix(string(res.Stdout), "\n"), "\n")))
	}
	return nil
}
