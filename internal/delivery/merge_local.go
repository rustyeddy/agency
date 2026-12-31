package delivery

import (
	"context"
	"errors"
	"fmt"

	"github.com/rustyeddy/agency/internal/develop"
	"github.com/rustyeddy/agency/internal/repo"
	"github.com/rustyeddy/agency/workflows/sdlc"
)

// finishSaved does what is left to do locally of a saved merge that is verified.
// Whatever keeps it from that, the error is an *UnfinishedMergeError.
func (s Service) finishSaved(ctx context.Context, l loadedRun, pins sdlc.MergePins) (Merged, error) {
	m := Merge{Commit: pins.Commit, Base: pins.Base, Branch: pins.BaseBranch, Method: pins.Method,
		Pull:    &repo.PullRecord{PullRequest: repo.PullRequest{Number: pins.Pull, URL: pins.URL}},
		Cleanup: develop.Cleanup{Repo: pins.Repo, RunID: l.run.RunID}}
	left := func(checkout string, why error) (Merged, error) {
		return Merged{Merge: m}, &UnfinishedMergeError{URL: pins.URL, Branch: pins.BaseBranch, Checkout: checkout,
			Pull: errors.New("the local work is left as it is"), Cleanup: why}
	}
	rctx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	r, local, err := runCheckout(rctx, l.run)
	if err != nil {
		return left(r.Checkout, err)
	}
	release, err := lockRevised(ctx, l.run)
	if err != nil {
		return left(local.Root, err)
	}
	defer release()
	if err := verifyMerged(ctx, local, r.GitHub, pins.Pull, pins.URL, pins.Commit, pins.BaseBranch); err != nil {
		return left(local.Root, err)
	}
	saved, found, err := peekLocal(l, pins.Digest, true)
	if err != nil {
		return left(local.Root, err)
	}
	if found {
		if err := boundTo(saved.Pins, pins); err != nil {
			return left(local.Root, err)
		}
		if err := admitLocal(local, l, saved.Pins); err != nil {
			return left(local.Root, err)
		}
		return s.mergeTail(ctx, l, local, r.GitHub, m, saved.Pins, saved)
	}
	cleanup, err := s.approvedTail(ctx, local, l.run.RunID, pins)
	if err != nil {
		return left(local.Root, err)
	}
	m.Cleanup = cleanup
	return s.finishMerge(ctx, l, local, r.GitHub, m, pins.Digest)
}

// approvedTail makes again, for a saved merge that is verified, what is to be
// removed. It fails unless that is what was approved, or nothing is left.
func (s Service) approvedTail(ctx context.Context, local *repo.Repo, runID string, pins sdlc.MergePins) (develop.Cleanup, error) {
	var none develop.Cleanup
	l, err := s.loadMerge(runID)
	if err != nil {
		return none, err
	}
	if n := len(l.attempts); n > 0 {
		if last := l.attempts[n-1]; last.State != sdlc.RevisionPublished && last.State != sdlc.RevisionRejected {
			return none, fmt.Errorf("revision %d of run %s is %s", last.Request.Number, runID, last.State)
		}
	}
	// An approval to remove nothing stays one, whatever is there now.
	kept, err := noCleanup(local.Root, l.run.Plan.Repo, l.run.RunID, pins.BaseBranch, pins.Commit, pins.Pull)
	if err != nil {
		return none, err
	}
	if kept.Digest() == pins.Cleanup {
		return kept, nil
	}
	rctx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	plan, err := cleanupFor(rctx, local.Root, l.dir, l.run, pins.BaseBranch, pins.Commit, pins.Pull)
	if err != nil {
		return none, err
	}
	if plan.Digest() != pins.Cleanup && !plan.Empty() {
		return none, errors.New("what there is to remove is not what was approved: preview the cleanup again")
	}
	return plan, nil
}

// finishMerge saves the local work of the merge m that digest approved, then
// updates the checkout and removes what m holds.
func (s Service) finishMerge(ctx context.Context, l loadedRun, local *repo.Repo, name string, m Merge, digest string) (Merged, error) {
	rctx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	pins := localPins(m.Cleanup, digest, m.Pull.URL, m.Branch)
	pins.Update = true
	var err error
	pins.Before, pins.Tip, pins.On, err = (&localHost{local: local, name: name}).Refs(rctx, pins)
	if err != nil {
		return Merged{Merge: m}, &UnfinishedMergeError{URL: m.Pull.URL, Branch: m.Branch, Checkout: local.Root,
			Pull: err, Cleanup: errors.New("nothing was removed")}
	}
	return s.mergeTail(ctx, l, local, name, m, pins, sdlc.LocalStatus{})
}

// mergeTail does what is left of the local work pins, which was as before.
func (s Service) mergeTail(ctx context.Context, l loadedRun, local *repo.Repo, name string, m Merge,
	pins sdlc.LocalPins, before sdlc.LocalStatus) (Merged, error) {
	after, runErr := s.runLocal(ctx, l, local, name, pins)
	report := reportLocal(pins, before, after, runErr)
	m.Cleanup = report.removed
	// Every session is an item, so a saved plan without any is one that was
	// approved to remove nothing.
	done := Merged{Merge: m, Updated: report.updated, Unchanged: report.unchanged, Kept: len(pins.Items) == 0}
	if report.pullErr != nil || report.left != nil {
		return done, &UnfinishedMergeError{URL: m.Pull.URL, Branch: m.Branch, Checkout: local.Root,
			Pull: report.pullErr, Cleanup: report.left}
	}
	return done, nil
}
