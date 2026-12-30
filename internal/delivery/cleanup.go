package delivery

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"

	"github.com/rustyeddy/agency/internal/develop"
	"github.com/rustyeddy/agency/internal/journal"
	"github.com/rustyeddy/agency/internal/repo"
	"github.com/rustyeddy/agency/workflows/sdlc"
)

var fullCommit = regexp.MustCompile(`^[0-9a-f]{40}$`)

// ErrNoOutcome is that of a run without an outcome.
var ErrNoOutcome = errors.New("the run has no outcome, so it may still be running")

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

	defaultBranch string // Set by PlanCleanup.
}

// loadCleanup reads the journal and a run with an outcome. It writes nothing.
func (s Service) loadCleanup(runID string) (loadedRun, error) {
	dir, j, err := s.ExistingJournal()
	if err != nil {
		return loadedRun{}, err
	}
	run, err := develop.Load(j, runID)
	if err != nil {
		return loadedRun{}, err
	}
	if run.Outcome == "" {
		return loadedRun{}, ErrNoOutcome
	}
	return loadedRun{dir: dir, journal: j, run: run}, nil
}

// publishedAs fails if the run has a recorded publication, and the pull request
// number with the head commit head is not that one as last published.
func publishedAs(l loadedRun, number int, head string) error {
	run := l.run
	_, err := l.journal.Latest(publicationKind, run.RunID)
	if errors.Is(err, journal.ErrNotFound) {
		return nil // A historical run.
	}
	p, err := publicationOf(l.journal, run.RunID, run.Plan.Repo, run.Worktree.Branch)
	if err != nil {
		return err
	}
	attempts, err := revisions(l.dir, l.journal, run)
	if err != nil {
		return err
	}
	if want := publishedHead(run, attempts); number != p.Pull || head != want {
		return fmt.Errorf("run %s was published as pull request #%d at %s, but the merged one is #%d at %s, so it is not cleaned up",
			run.RunID, p.Pull, want, number, head)
	}
	return nil
}

// PlanCleanup returns what a cleanup of the run would remove. It only reads.
func (s Service) PlanCleanup(ctx context.Context, runID string) (Cleanup, error) {
	l, err := s.loadCleanup(runID)
	if err != nil {
		return Cleanup{}, err
	}
	plan, _, _, err := planCleanup(ctx, l)
	return plan, err
}

// planCleanup is PlanCleanup of the loaded run, which also returns the opened
// checkout and the repository as the map has it.
func planCleanup(ctx context.Context, l loadedRun) (Cleanup, *repo.Repo, string, error) {
	var none Cleanup
	dir, run := l.dir, l.run
	rctx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	r, local, err := runCheckout(rctx, run)
	if err != nil {
		return none, nil, "", err
	}
	defaultBranch, pr, err := mergedPull(rctx, local, r.GitHub, run.Worktree.Branch)
	if err != nil {
		return none, nil, "", err
	}
	if err := publishedAs(l, pr.Number, pr.Head.SHA); err != nil {
		return none, nil, "", err
	}
	plan, err := cleanupFor(ctx, local.Root, dir, run, defaultBranch, pr.Head.SHA, pr.Number)
	if err != nil {
		return none, nil, "", err
	}
	return Cleanup{Cleanup: plan, PullURL: pr.URL, defaultBranch: defaultBranch}, local, r.GitHub, nil
}

// ApplyCleanup plans the cleanup again and, if digest is that of the plan,
// saves the plan and removes what it holds, one saved step at a time. If digest
// is that of a saved cleanup that did not finish, only what is left of it is
// taken up, without planning again. If nothing is left to remove, which Empty of
// the result says, it removes nothing, whatever the digest is. The result holds
// what this call removed.
func (s Service) ApplyCleanup(ctx context.Context, runID, digest string) (Cleanup, error) {
	l, err := s.loadCleanup(runID)
	if err != nil {
		return Cleanup{}, err
	}
	saved, found, err := peekLocal(l, digest, false)
	if err != nil {
		return Cleanup{}, err
	}
	if found && !saved.Settled() {
		return s.resumeCleanup(ctx, l, saved)
	}
	plan, err := s.PlanCleanup(ctx, runID)
	if err != nil || plan.Empty() {
		return plan, err
	}
	// The digest as given, never only the plan's: that is what was reviewed.
	if digest != plan.Digest() {
		return plan, ErrNotApproved
	}
	if found {
		return plan, fmt.Errorf("the cleanup of this digest was carried out, and what it removed of run %s is there again: "+
			"it is not removed twice; look at it and remove it by hand", runID)
	}
	release, err := lockRevised(ctx, l.run)
	if err != nil {
		return plan, err
	}
	defer release()
	// Again, under the lock: what was read before it may have changed.
	if l, err = s.loadCleanup(runID); err != nil {
		return plan, err
	}
	fresh, local, name, err := planCleanup(ctx, l)
	if err != nil {
		return plan, err
	}
	if fresh.Empty() {
		return fresh, nil
	}
	// The digest covers the checkout, the pull request, its head and the items.
	if digest != fresh.Digest() {
		return fresh, ErrNotApproved
	}
	pins := localPins(fresh.Cleanup, digest, fresh.PullURL, fresh.defaultBranch)
	return s.cleanupTail(ctx, l, local, name, pins, sdlc.LocalStatus{})
}

// resumeCleanup takes up a saved cleanup.
func (s Service) resumeCleanup(ctx context.Context, l loadedRun, saved sdlc.LocalStatus) (Cleanup, error) {
	pins := saved.Pins
	release, err := lockRevised(ctx, l.run)
	if err != nil {
		return Cleanup{}, err
	}
	defer release()
	if l, err = s.loadCleanup(l.run.RunID); err != nil {
		return Cleanup{}, err
	}
	rctx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	r, local, err := runCheckout(rctx, l.run)
	if err != nil {
		return Cleanup{}, err
	}
	if pins.Update || pins.Digest != pins.Cleanup {
		return Cleanup{}, fmt.Errorf("the saved local work of run %s is not what was approved", l.run.RunID)
	}
	// The publication recorded now, which may be later than the approval.
	if err := publishedAs(l, pins.Pull, pins.Head); err != nil {
		return Cleanup{}, err
	}
	if err := admitLocal(local, l, pins); err != nil {
		return Cleanup{}, err
	}
	if err := verifyMerged(ctx, local, r.GitHub, pins.Pull, pins.URL, pins.Head, pins.Branch); err != nil {
		return Cleanup{}, err
	}
	return s.cleanupTail(ctx, l, local, r.GitHub, pins, saved)
}

// cleanupTail does what is left of the cleanup pins, which was as before.
func (s Service) cleanupTail(ctx context.Context, l loadedRun, local *repo.Repo, name string,
	pins sdlc.LocalPins, before sdlc.LocalStatus) (Cleanup, error) {
	after, runErr := s.runLocal(ctx, l, local, name, pins)
	report := reportLocal(pins, before, after, runErr)
	return Cleanup{Cleanup: report.removed, PullURL: pins.URL}, report.left
}

// cleanupFor plans the cleanup of run, whose pull request number has the head
// commit head. It refuses one that would remove the journal in dir, with a
// *JournalInsideError. An error that wraps *develop.UnownedError means that this
// is all that is wrong.
func cleanupFor(ctx context.Context, checkout, dir string, run develop.Report, defaultBranch, head string, number int) (develop.Cleanup, error) {
	plan, planErr := develop.PlanCleanup(ctx, checkout, run, defaultBranch, head)
	var unowned *develop.UnownedError
	var worktrees []string
	switch {
	case errors.As(planErr, &unowned):
		worktrees = unowned.Worktrees
		planErr = fmt.Errorf("run %s cannot be cleaned up: %w", run.RunID, planErr)
	case planErr != nil:
		return plan, fmt.Errorf("run %s cannot be cleaned up: %w", run.RunID, planErr)
	}
	plan.Pull = number
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return plan, err
	}
	for _, i := range plan.Items {
		if i.Worktree != "" {
			worktrees = append(worktrees, i.Worktree)
		}
	}
	for _, w := range worktrees {
		if develop.Under(w, dir) {
			return plan, &JournalInsideError{RunID: run.RunID, Journal: dir, Worktree: w}
		}
	}
	return plan, planErr
}

// noCleanup is the cleanup of a merge that removes nothing.
func noCleanup(checkout, repoName, runID, defaultBranch, head string, number int) (develop.Cleanup, error) {
	root, err := filepath.EvalSymlinks(checkout)
	c := develop.Cleanup{Repo: repoName, RunID: runID, Pull: number, Head: head}
	return develop.RestoreCleanup(c, root, defaultBranch), err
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
