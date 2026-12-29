package delivery

// Publishing an approved revision to the pull request it revises.

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"

	"github.com/rustyeddy/agency/engine/durable"
	"github.com/rustyeddy/agency/internal/develop"
	"github.com/rustyeddy/agency/internal/publish"
	"github.com/rustyeddy/agency/internal/repo"
	"github.com/rustyeddy/agency/workflows/sdlc"
)

// UnfinishedUpdateError is that of an update that failed once its push could
// have begun.
type UnfinishedUpdateError struct {
	Branch string
	Err    error
}

func (e *UnfinishedUpdateError) Error() string {
	return fmt.Sprintf("%v\nbranch %s may or may not have been updated; preview again to see. Nothing was removed", e.Err, e.Branch)
}

func (e *UnfinishedUpdateError) Unwrap() error { return e.Err }

// plannedUpdate is what publishing an update needs besides what is shown.
type plannedUpdate struct {
	publication Publication
	status      sdlc.RevisionStatus
	run         develop.Report
	dir         string
	name        string
	local       *repo.Repo
}

// planUpdate plans publishing the last revision of the run of l. It only reads.
func (s Service) planUpdate(ctx context.Context, l loadedRun) (plannedUpdate, error) {
	var none plannedUpdate
	run := l.run
	last := l.attempts[len(l.attempts)-1]
	n := len(l.attempts)
	switch last.State {
	case sdlc.RevisionReady, sdlc.RevisionPublishing, sdlc.RevisionPublished:
	default:
		why := last.Failure
		if why == "" {
			why = "it has not finished"
		}
		return none, fmt.Errorf("revision %d of run %s is %s, so there is nothing to publish: %s", n, run.RunID, last.State, why)
	}
	req := last.Request
	if last.Result == nil {
		return none, fmt.Errorf("revision %d of run %s has no result", n, run.RunID)
	}
	old, next := req.Parent, last.Result.Candidate

	rctx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	r, local, err := runCheckout(rctx, run)
	if err != nil {
		return none, err
	}
	report, found, err := develop.LoadRevision(l.journal, revisionName(run, n))
	if err != nil {
		return none, err
	}
	if !found || report.Commit != next {
		return none, fmt.Errorf("revision %d of run %s: the journal does not record commit %s as approved", n, run.RunID, next)
	}
	reader, err := prReader(local)
	if err != nil {
		return none, err
	}
	pr, err := reader.PullRequest(rctx, req.PR)
	if err != nil {
		return none, err
	}
	if err := samePull(pr, r.GitHub, req.Branch); err != nil {
		return none, err
	}
	ref, err := local.BranchSHA(rctx, r.GitHub, req.Branch)
	if err != nil {
		return none, err
	}
	expected := func(sha string) bool { return sha == next || sha == old && last.State != sdlc.RevisionPublished }
	if !expected(ref) || !expected(pr.Head.SHA) {
		return none, fmt.Errorf("pull request %s has moved: its branch is at %q and its head at %q; the revision is of %s on %s",
			pr.Head.URL, ref, pr.Head.SHA, next, old)
	}
	// GitHub may show a push on the branch before it does on the pull request:
	// neither alone says what is there.
	if ref != pr.Head.SHA {
		return none, fmt.Errorf("pull request %s: its branch is at %q and its head at %q; GitHub may not have caught up, "+
			"so whether the revision is published cannot be told: preview again later", pr.Head.URL, ref, pr.Head.SHA)
	}
	required, _, err := local.ChecksAt(rctx, run.Plan.Base, pr.BaseBranch)
	if err != nil {
		return none, err
	}
	if err := publish.Evidence(report, required); err != nil {
		return none, fmt.Errorf("revision %d of run %s cannot be published: %w", n, run.RunID, err)
	}
	if ref != next {
		if err := local.BranchIs(rctx, req.Branch, next); err != nil {
			return none, err
		}
	}
	// It fails unless next descends from old in one line.
	line, err := local.Commits(rctx, old, next)
	if err != nil {
		return none, err
	}
	changed, err := local.ChangedFiles(rctx, old, next)
	if err != nil {
		return none, err
	}
	if err := scanCommits(rctx, local, old, line); err != nil {
		return none, fmt.Errorf("revision %d of run %s cannot be published: %w", n, run.RunID, err)
	}
	update := &publish.Update{Repo: run.Plan.Repo, RunID: run.RunID, Revision: n, Request: req.Digest, Pull: req.PR.Number,
		URL: pr.Head.URL, Branch: req.Branch, Old: old, New: next}
	for _, c := range line {
		update.Commits = append(update.Commits, publish.Commit(c))
	}
	for _, c := range changed {
		update.Files = append(update.Files, publish.File(c))
	}
	return plannedUpdate{
		publication: Publication{Update: update, Applied: ref == next, Findings: last.Result.Verdict.Findings,
			Proposal: publish.Proposal{Branch: req.Branch}},
		status: last, run: run, dir: l.dir, name: r.GitHub, local: local,
	}, nil
}

// applyUpdate publishes the planned update, if digest is that of it.
func (s Service) applyUpdate(ctx context.Context, plan plannedUpdate, digest string) (Published, error) {
	var none Published
	update := plan.publication.Update
	// The digest as given, never only the update's: that is what was reviewed.
	if digest != update.Digest() {
		return none, ErrNotApproved
	}
	done := Published{Update: update, Proposal: plan.publication.Proposal}
	if plan.status.State == sdlc.RevisionPublished {
		return done, nil
	}
	release, err := lockRevised(ctx, plan.run)
	if err != nil {
		return none, err
	}
	defer release()
	// Again, now that no other can change it.
	l, err := s.loadRevised(plan.run.RunID)
	if err != nil {
		return none, err
	}
	if len(l.attempts) != update.Revision {
		return none, ErrNotApproved
	}
	if plan, err = s.planUpdate(ctx, l); err != nil {
		return none, err
	}
	update = plan.publication.Update
	if digest != update.Digest() {
		return none, ErrNotApproved
	}
	done.Update = update
	if plan.status.State == sdlc.RevisionPublished {
		return done, nil
	}
	journal, _, err := s.openJournal(plan.dir)
	if err != nil {
		return none, err
	}
	host := &revisionHost{service: s, run: plan.run, journal: journal, local: plan.local, name: plan.name}
	store, err := durable.OpenStore(filepath.Join(plan.dir, revisionStore))
	if err != nil {
		return none, err
	}
	w, err := sdlc.OpenRevision(sdlc.RevisionConfig{Store: store, Instance: revisionName(plan.run, update.Revision),
		Request: plan.status.Request, Host: host})
	if err != nil {
		return none, err
	}
	defer w.Close()

	// A context of its own, so that the reads' time cannot cut a write short.
	wctx, cancel := context.WithTimeout(ctx, publishTimeout)
	defer cancel()
	if err := w.Publish(wctx, sdlc.Publication{Digest: digest, Update: *update}); err != nil {
		return none, &UnfinishedUpdateError{Branch: update.Branch, Err: err}
	}
	status := w.Status()
	if status.State != sdlc.RevisionPublished {
		why := status.Failure
		if why == "" {
			why = fmt.Sprintf("the revision is %s", status.State)
		}
		return none, &UnfinishedUpdateError{Branch: update.Branch, Err: errors.New("not published: " + why)}
	}
	// Only what the workflow's own push did, not what was seen before it.
	done.Pushed = status.Pushed
	return done, nil
}
