package develop

// A revision of a published run: more rounds of the same loop, in the run's own
// worktree, on top of what was published.

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/rustyeddy/agency/internal/journal"
	"github.com/rustyeddy/agency/internal/repo"
	"github.com/rustyeddy/agency/internal/rounds"
)

// revisionKind is the journal kind of a revision. It is not that of a run, so
// Runs and Load are as before.
const revisionKind = "revision"

// PlanChangeMarker begins the report of a coder of a revision that will not go
// on, as the feedback needs a change of the plan.
const PlanChangeMarker = "PLAN CHANGE REQUIRED:"

// ReviseRequest is one approved revision.
type ReviseRequest struct {
	ID     string // Of the revision's journal record; used once.
	RunID  string // The approved run.
	Parent string // The published head, where its worktree and branch must be.
	Revision
}

// Revise has coder address the feedback of req in the worktree of the run's last
// session, which must be clean and at req.Parent. It is as Deliver from there
// on: the same checks, format commands, author and limits, all recorded by the
// run, the same inspection of what the coder leaves, and at most two fix rounds,
// driven by runner under req.ID. The first round is made on req.Parent; the
// review is of the whole change from the plan's base. Each revision has the
// run's limits anew. No paid call is made. Nothing is pushed, and nothing is
// reset or deleted. A revision is not resumed.
//
// The run's record is not changed. The revision is recorded under req.ID, before
// anything is touched; an ID that is recorded already is refused. A report with
// no RunID means that nothing was touched.
func Revise(ctx context.Context, checkout string, req ReviseRequest, coder Coder, reviewer Reviewer, j journal.Journal, runner RoundRunner) (Report, error) {
	began := time.Now()
	s, _, err := loadState(j, req.RunID)
	if err == nil && s.Outcome != OutcomeApproved {
		err = fmt.Errorf("the run is not approved (outcome %q)", s.Outcome)
	}
	if err == nil && s.Override != nil {
		err = errors.New("the run was approved by an operator override, which does not extend to revisions")
	}
	if err != nil {
		return Report{}, fmt.Errorf("revise run %s: %w", req.RunID, err)
	}
	// The rounds are saved under req.ID, so it must not be that of a run, whose
	// instance would be opened or whose ID would be taken.
	if _, err := j.Latest(recordKind, req.ID); !errors.Is(err, journal.ErrNotFound) {
		if err == nil {
			err = errors.New("it is that of a run")
		}
		return Report{}, fmt.Errorf("revise run %s: revision ID %q cannot be used: %w", req.RunID, req.ID, err)
	}
	recorded := s.restore()
	path, branch := s.Sessions[len(s.Sessions)-1].Path, s.Sessions[len(s.Sessions)-1].Branch
	revision := req.Revision
	d := &delivery{plan: recorded.plan, approval: recorded.approval, opts: recorded.opts, coder: coder, reviewer: reviewer,
		began: began, revision: &revision}
	d.opts.Journal, d.opts.Rounds = j, runner
	// More rounds given to the run do not extend to its revisions.
	d.opts.MaxRounds = DefaultMaxRounds
	return d.drive(ctx, "revise", checkout, func(ctx context.Context) error {
		if err := Verify(d.plan, d.approval); err != nil {
			return err
		}
		if err := CheckRevisionWorktree(ctx, checkout, d.plan.Repo, path, branch, req.Parent, d.plan.Base); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		token := random(16)
		d.sessions = []storedSession{{Path: path, Branch: branch, Start: req.Parent, Token: token}}
		d.log = runLog{journal: j, kind: revisionKind, id: req.ID, writer: token, created: began.UTC()}
		d.report.RunID, d.report.PlanDigest = req.ID, d.plan.Digest()
		d.roundWorkflow = rounds.Version
		return nil
	})
}

// runExisting is run for a revision: the worktree is there.
func (d *delivery) runExisting(ctx context.Context) error {
	s := d.sessions[len(d.sessions)-1]
	// Recorded first: if the ID was used, nothing is touched.
	if err := d.save(stepWorktree); err != nil {
		return err
	}
	wt := Worktree{Path: s.Path, Branch: s.Branch, Base: s.Start}
	d.report.Worktree = wt
	var err error
	if d.tree, err = openExisting(ctx, wt, d.plan.Base, d.opts.Author); err != nil {
		return err
	}
	if err := d.save(stepNone); err != nil {
		return err
	}
	return d.durableRounds(ctx)
}

// LoadRevision is the report of the revision recorded under id, and whether
// there is one. A revision that did not finish has an empty Outcome. It writes
// nothing.
func LoadRevision(j journal.Journal, id string) (Report, bool, error) {
	rec, err := j.Latest(revisionKind, id)
	if errors.Is(err, journal.ErrNotFound) {
		return Report{}, false, nil
	}
	if err != nil {
		return Report{}, false, fmt.Errorf("read revision %s: %w", id, err)
	}
	var s runState
	// Not validate: its rules of branches are those of a run's sessions.
	if err := decodeStored(rec.Payload, &s); err != nil {
		return Report{}, false, fmt.Errorf("read revision %s: %w", id, err)
	}
	// A revision always has the default limit of rounds, which is not recorded.
	if rec.ID != id || len(s.Sessions) == 0 || s.Override != nil ||
		s.Limits.MaxRounds != 0 || len(s.Rounds) > DefaultMaxRounds {
		return Report{}, false, fmt.Errorf("read revision %s: the record is unusable", id)
	}
	if s.Outcome == OutcomeApproved {
		n := len(s.Rounds)
		if n == 0 || s.validateResults(s.Rounds[n-1]) != nil || !s.passed(s.Rounds[n-1]) || s.Rounds[n-1].Verdict == nil ||
			s.Rounds[n-1].Verdict.Verdict != VerdictApprove {
			return Report{}, false, fmt.Errorf("read revision %s: approved without passing checks and an approving review", id)
		}
	}
	return loaded(id, s), true, nil
}

// ApprovalOf is the approval of the plan of the run.
func ApprovalOf(j journal.Journal, runID string) (Approval, error) {
	s, _, err := loadState(j, runID)
	return Approval(s.Approval), err
}

// CheckRevisionWorktree fails unless the worktree at path is one git has
// registered for checkout, clean, on branch at the commit head, and holding the
// committed bytes of every file that differs from base. It only reads.
func CheckRevisionWorktree(ctx context.Context, checkout, repoName, path, branch, head, base string) error {
	root, err := filepath.EvalSymlinks(checkout)
	if err != nil {
		return fmt.Errorf("checkout %s: %w", checkout, err)
	}
	if err := repo.RefusePartialClone(ctx, root); err != nil {
		return err
	}
	fi, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("the run's worktree %s is gone", path)
	}
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return fmt.Errorf("the run's worktree %s is not a directory", path)
	}
	real, err := realParent(path)
	if err != nil {
		return err
	}
	if real == root {
		return fmt.Errorf("worktree %s is the checkout itself", path)
	}
	list, err := listWorktrees(ctx, root)
	if err != nil {
		return err
	}
	ref, found := "refs/heads/"+branch, false
	for _, w := range list {
		switch {
		case w.path == real:
			if w.detached || w.locked || w.prunable || w.branch != ref {
				return fmt.Errorf("worktree %s is locked, prunable or not on branch %s", path, branch)
			}
			found = true
		case w.branch == ref:
			return fmt.Errorf("branch %s is checked out in another worktree, %s", branch, w.path)
		}
	}
	if !found {
		return fmt.Errorf("git does not list %s as a worktree of the checkout", path)
	}
	at, err := branchAt(ctx, root, branch)
	if err != nil {
		return err
	}
	if at != head {
		return fmt.Errorf("branch %s is at %q, not at the published head %s: worktree %s is left as it is", branch, at, head, path)
	}
	if err := requireWorktree(ctx, real); err != nil {
		return err
	}
	for _, dir := range []string{root, real} {
		if err := checkOrigin(ctx, dir, repoName); err != nil {
			return err
		}
	}
	if _, err := unchanged(ctx, real); err != nil {
		return err
	}
	_, err = openExisting(ctx, Worktree{Path: path, Branch: branch, Base: head}, base, Identity{})
	return err
}

// openExisting is openTree for a worktree that was used before: it writes
// nothing, and fails where openTree would have put bytes in place.
func openExisting(ctx context.Context, wt Worktree, base string, author Identity) (*tree, error) {
	if author.Name == "" {
		author.Name = "agency"
	}
	if author.Email == "" {
		author.Email = "agency@localhost"
	}
	t := &tree{wt: wt, author: author, base: base, start: map[string]startFile{}, touched: map[string]bool{}}
	var err error
	if t.dotGit, err = readDotGit(wt.Path); err != nil {
		return nil, err
	}
	list, err := t.files(ctx, base)
	if err != nil {
		return nil, err
	}
	atBase := map[string]entry{}
	for _, f := range list {
		atBase[f.path] = f.entry
	}
	files, err := t.files(ctx, wt.Base)
	if err != nil {
		return nil, err
	}
	for _, f := range files {
		b := startFile{committed: f.entry}
		if f.mode != gitlinkMode {
			if b.checkedOut, err = t.onDisk(ctx, f.path, len(f.sha)); err != nil {
				return nil, fmt.Errorf("look at %q: %w", f.path, err)
			}
			if atBase[f.path] != f.entry && b.checkedOut != asCommitted(f.entry) {
				return nil, fmt.Errorf("%q in worktree %s does not hold the committed bytes or mode", f.path, wt.Path)
			}
		}
		t.start[f.path] = b
	}
	return t, nil
}
