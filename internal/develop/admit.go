package develop

// The admission of a run: creating its worktree, and reading back what became of
// that, for a caller that saves what it is pinned to before the write.

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"syscall"

	"github.com/rustyeddy/agency/internal/repo"
)

// Admission is the worktree that a run is about to have.
type Admission struct {
	RunID    string
	Plan     Plan
	Approval Approval
	Checkout string // Its canonical root.
	Branch   string
	Path     string // Of the worktree.
	Token    string // What its ownership marker is to hold.
}

// Create checks everything again and then adds the worktree and marks it as the
// run's. refused means that nothing was written; an error without it, that what
// was written is not known. Nothing is deleted.
func (a Admission) Create(ctx context.Context) (refused bool, err error) {
	if err := a.revalidate(ctx); err != nil {
		return ctx.Err() == nil, err
	}
	wt, err := addWorktree(ctx, a.Checkout, a.Plan.Repo, a.Plan.Base, a.Branch, a.Path)
	// A non-empty Worktree is one this call made, whatever the error.
	if wt.Path != "" {
		if merr := own(wt.Path, a.Token); merr != nil {
			err = errors.Join(err, fmt.Errorf("mark worktree %s as the run's: %w", wt.Path, merr))
		}
	}
	return false, err
}

// revalidate checks, writing nothing, that the worktree can still be made.
func (a Admission) revalidate(ctx context.Context) error {
	if err := repo.RefusePartialClone(ctx, a.Checkout); err != nil {
		return err
	}
	if a.Branch != a.Plan.Branch() {
		return fmt.Errorf("branch %s is not that of the plan, %s", a.Branch, a.Plan.Branch())
	}
	root, err := precheck(ctx, a.Checkout, a.Plan, a.Approval, a.Plan.Base, a.Branch, a.Path)
	if err != nil {
		return err
	}
	if root != a.Checkout {
		return fmt.Errorf("the checkout is %s, not %s", root, a.Checkout)
	}
	return nil
}

// Look reads what became of the creation, and writes nothing. It returns false
// if nothing of the branch or the worktree exists, true if the worktree was
// fully created and is the run's, and else an error: nothing shows what is there
// to be the run's.
func (a Admission) Look(ctx context.Context) (created bool, err error) {
	created, err = a.look(ctx)
	if err != nil {
		return false, fmt.Errorf("it is not certain that worktree %s on branch %s was created for this run: both were left in place for you to check: %w",
			a.Path, a.Branch, err)
	}
	return created, nil
}

func (a Admission) look(ctx context.Context) (bool, error) {
	fi, err := os.Lstat(a.Path)
	exists := err == nil
	if err != nil && !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
		return false, err
	}
	real, err := realParent(a.Path)
	if err != nil {
		return false, err
	}
	list, err := listWorktrees(ctx, a.Checkout)
	if err != nil {
		return false, err
	}
	ref := "refs/heads/" + a.Branch
	at := slices.IndexFunc(list, func(w linked) bool { return w.path == real })
	elsewhere := slices.IndexFunc(list, func(w linked) bool { return w.path != real && w.branch == ref })
	commit, err := branchAt(ctx, a.Checkout, a.Branch)
	if err != nil {
		return false, err
	}
	switch {
	case !exists && at < 0 && elsewhere < 0 && commit == "":
		return false, nil
	case elsewhere >= 0:
		return false, fmt.Errorf("the branch is checked out in another worktree, %s", list[elsewhere].path)
	case !exists:
		return false, errors.New("there is no worktree at the path, but the branch or git's record of it exists")
	case !fi.IsDir():
		return false, errors.New("the path is not a directory")
	case at < 0:
		return false, errors.New("git does not list the path as a worktree")
	case list[at].detached || list[at].locked || list[at].prunable || list[at].branch != ref:
		return false, errors.New("the worktree is detached, locked, prunable or on another branch")
	case commit != a.Plan.Base:
		return false, fmt.Errorf("the branch is at %q, not at the base %s", commit, a.Plan.Base)
	}
	head, err := git(ctx, a.Path, "rev-parse", "HEAD")
	if err != nil {
		return false, err
	}
	if head != a.Plan.Base {
		return false, fmt.Errorf("the worktree is at %s, not at the base %s", head, a.Plan.Base)
	}
	marked, err := a.marked()
	if err != nil {
		return false, fmt.Errorf("read the ownership marker: %w", err)
	}
	if !marked {
		return false, errors.New("the worktree does not have the run's ownership marker")
	}
	ignored, err := unchanged(ctx, a.Path)
	if err != nil {
		return false, err
	}
	if len(ignored) > 0 {
		return false, fmt.Errorf("the worktree holds ignored files: %s", names(ignored))
	}
	for _, dir := range []string{a.Checkout, a.Path} {
		if err := checkOrigin(ctx, dir, a.Plan.Repo); err != nil {
			return false, err
		}
	}
	return true, nil
}

// marked reports whether the worktree at the path has the run's ownership
// marker.
func (a Admission) marked() (bool, error) {
	_, admin, err := identity(a.Path)
	if err != nil {
		return false, err
	}
	mark, err := readMark(admin)
	return err == nil && mark == a.Token, err
}
