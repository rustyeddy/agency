package develop

import (
	"context"
	"errors"
	"fmt"
)

// Options configure Start.
type Options struct {
	Dir string // Where to create the worktree; see CreateWorktree.
}

// Run is the outcome of Start.
type Run struct {
	Worktree   Worktree
	PlanDigest string
	Result     Result
}

// branchFor names the branch of a plan: agency/issue-<N>-<first 12 hex digits
// of the plan digest>. The same plan always gets the same name, so starting it
// twice in one checkout fails instead of doing the work again.
func branchFor(p Plan) string {
	return fmt.Sprintf("agency/issue-%d-%s", p.Issue, p.Digest()[:12])
}

// Start has coder implement an approved plan in a new worktree of checkout.
//
// Nothing is written unless the approval verifies, the plan and worktree inputs
// are valid, and the checkout's one origin URL names Plan.Repo on github.com.
// The origin is checked again inside the new worktree, where conditional
// includes can resolve differently, before the coder runs.
// The checkout and Options.Dir are validated and then used: a concurrent change
// to a checkout path or destination ancestor after validation is not detected.
// The caller must not use a directory an attacker can modify. CreateWorktree
// documents which repository configuration is disabled during checkout.
//
// Nothing is ever deleted. If the checkout of the new worktree, its origin
// check or the coder fails, Start runs no cleanup, and the returned Run
// describes the created worktree and branch alongside the error. A Run with an empty Worktree means no
// worktree was reported created; if "git worktree add" itself failed, the error
// says so, and the branch and directory may still exist.
func Start(ctx context.Context, checkout string, plan Plan, approval Approval, coder Coder, opts Options) (Run, error) {
	if coder == nil {
		return Run{}, errors.New("start: a coder is required")
	}
	run, err := setup(ctx, checkout, plan, approval, opts)
	if err != nil {
		return run, err
	}
	run.Result, err = coder.Code(ctx, run.Worktree.Path, Task{Plan: plan})
	if err != nil {
		return run, fmt.Errorf("start issue %d: coder failed; this call created worktree %s on branch %s and Start ran no cleanup; the coder may have changed them: %w", plan.Issue, run.Worktree.Path, run.Worktree.Branch, err)
	}
	return run, nil
}

// setup does everything Start does before the coder runs.
func setup(ctx context.Context, checkout string, plan Plan, approval Approval, opts Options) (Run, error) {
	if err := Verify(plan, approval); err != nil {
		return Run{}, fmt.Errorf("start issue %d: %w", plan.Issue, err)
	}
	if err := plan.validate(); err != nil {
		return Run{}, fmt.Errorf("start issue %d: %w", plan.Issue, err)
	}
	branch := branchFor(plan)
	root, sha, err := prepare(ctx, checkout, plan.Base, branch, opts.Dir)
	if err != nil {
		return Run{}, fmt.Errorf("start issue %d: %w", plan.Issue, err)
	}
	// An annotated tag's own SHA also resolves to a commit, but is not one.
	if sha != plan.Base {
		return Run{}, fmt.Errorf("start issue %d: plan base %s is not a commit SHA (it resolves to %s)", plan.Issue, plan.Base, sha)
	}
	if err := checkOrigin(ctx, root, plan.Repo); err != nil {
		return Run{}, fmt.Errorf("start issue %d: %w", plan.Issue, err)
	}
	wt, err := CreateWorktree(ctx, checkout, plan.Base, branch, opts.Dir)
	if err != nil {
		err = fmt.Errorf("start issue %d: %w", plan.Issue, err)
		if wt == (Worktree{}) {
			return Run{}, err
		}
		return Run{Worktree: wt, PlanDigest: approval.PlanDigest}, err
	}
	run := Run{Worktree: wt, PlanDigest: approval.PlanDigest}
	// Conditional includes, such as onbranch, can give the new worktree a
	// configuration the original checkout did not show.
	if err := checkOrigin(ctx, wt.Path, plan.Repo); err != nil {
		return run, fmt.Errorf("start issue %d: this call created worktree %s on branch %s and left them in place; the coder was not run: %w", plan.Issue, wt.Path, wt.Branch, err)
	}
	return run, nil
}
