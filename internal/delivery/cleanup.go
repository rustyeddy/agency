package delivery

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"

	"github.com/rustyeddy/agency/internal/develop"
	"github.com/rustyeddy/agency/internal/repo"
)

var fullCommit = regexp.MustCompile(`^[0-9a-f]{40}$`)

var (
	// ErrNoOutcome is that of a run without an outcome.
	ErrNoOutcome = errors.New("the run has no outcome, so it may still be running")
	// ErrNotApproved is that of an Apply whose digest is not the plan's.
	ErrNotApproved = errors.New("what would be done is not what was approved")
)

// JournalInsideError is that of a cleanup that would remove the journal.
type JournalInsideError struct {
	RunID, Journal, Worktree string
}

func (e *JournalInsideError) Error() string {
	return fmt.Sprintf("run %s cannot be cleaned up: the journal %q is inside worktree %q, which would be removed", e.RunID, e.Journal, e.Worktree)
}

// Cleanup is what would be, or was, removed of a merged run.
type Cleanup struct {
	develop.Cleanup
	PullURL string
}

// PlanCleanup returns what a cleanup of the run would remove. It only reads.
func (s Service) PlanCleanup(ctx context.Context, runID string) (Cleanup, error) {
	dir, j, err := s.ExistingJournal()
	if err != nil {
		return Cleanup{}, err
	}
	run, err := develop.Load(j, runID)
	if err != nil {
		return Cleanup{}, err
	}
	if run.Outcome == "" {
		return Cleanup{}, ErrNoOutcome
	}
	rctx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	r, local, err := RunCheckout(rctx, run)
	if err != nil {
		return Cleanup{}, err
	}
	defaultBranch, pr, err := mergedPull(rctx, local, r.GitHub, run.Worktree.Branch)
	if err != nil {
		return Cleanup{}, err
	}
	plan, err := CleanupFor(ctx, local.Root, dir, run, defaultBranch, pr.Head.SHA, pr.Number)
	if err != nil {
		return Cleanup{}, err
	}
	return Cleanup{Cleanup: plan, PullURL: pr.URL}, nil
}

// ApplyCleanup plans the cleanup again and, if digest is that of the plan,
// removes what it holds. If nothing is left to remove, which Empty of the
// result says, it removes nothing, whatever the digest is.
func (s Service) ApplyCleanup(ctx context.Context, runID, digest string) (Cleanup, error) {
	plan, err := s.PlanCleanup(ctx, runID)
	if err != nil || plan.Empty() {
		return plan, err
	}
	// The digest as given, never only the plan's: that is what was reviewed.
	if digest != plan.Digest() {
		return plan, ErrNotApproved
	}
	return plan, plan.Remove(ctx)
}

// CleanupFor plans the cleanup of run, whose pull request number has the head
// commit head. It refuses one that would remove the journal in dir, with a
// *JournalInsideError.
//
// It is exported only because merge, still in cmd/agency, calls it.
func CleanupFor(ctx context.Context, checkout, dir string, run develop.Report, defaultBranch, head string, number int) (develop.Cleanup, error) {
	plan, err := develop.PlanCleanup(ctx, checkout, run, defaultBranch, head)
	if err != nil {
		return plan, fmt.Errorf("run %s cannot be cleaned up: %w", run.RunID, err)
	}
	plan.Pull = number
	if dir, err = filepath.EvalSymlinks(dir); err != nil {
		return plan, err
	}
	for _, i := range plan.Items {
		if i.Worktree != "" && develop.Under(i.Worktree, dir) {
			return plan, &JournalInsideError{RunID: run.RunID, Journal: dir, Worktree: i.Worktree}
		}
	}
	return plan, nil
}

// mergedPull returns the default branch of the repository name and the merged
// pull request of branch into it. Anything else is an error.
func mergedPull(ctx context.Context, local *repo.Repo, name, branch string) (string, *repo.PullRequest, error) {
	// The name goes into a request.
	if !repo.ValidBranch(branch) {
		return "", nil, fmt.Errorf("invalid branch name %q", branch)
	}
	var meta struct {
		DefaultBranch string `json:"default_branch"`
	}
	if err := local.ReadGitHub(ctx, "repos/"+name, &meta); err != nil {
		return "", nil, err
	}
	if meta.DefaultBranch == "" {
		return "", nil, fmt.Errorf("GitHub did not name the default branch of %s", name)
	}
	found, err := local.ReadPull(ctx, name, branch)
	if err != nil {
		return "", nil, err
	}
	if found == nil {
		return "", nil, fmt.Errorf("GitHub has no pull request for branch %s: only a merged run is cleaned up", branch)
	}
	pr, err := local.ReadPullRecord(ctx, name, found.Number, found.URL)
	if err != nil {
		return "", nil, err
	}
	var why string
	switch {
	case pr.Merged == nil:
		why = "GitHub does not say whether it is merged"
	case !*pr.Merged:
		why = fmt.Sprintf("it is not merged (its state is %q)", pr.State)
	case pr.Base.Ref != meta.DefaultBranch:
		why = fmt.Sprintf("its base is %q, not the default branch %q", pr.Base.Ref, meta.DefaultBranch)
	case pr.Head.Ref != branch:
		why = fmt.Sprintf("its head is %q, not %q", pr.Head.Ref, branch)
	case !pr.Head.In(name) || !pr.Base.In(name):
		why = "its head or base is not in " + name
	case !fullCommit.MatchString(pr.Head.SHA):
		why = fmt.Sprintf("its head commit %q is not a full SHA", pr.Head.SHA)
	default:
		return meta.DefaultBranch, &pr.PullRequest, nil
	}
	return "", nil, fmt.Errorf("pull request %s: %s", pr.URL, why)
}
