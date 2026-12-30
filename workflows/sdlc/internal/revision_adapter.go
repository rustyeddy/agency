package internal

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/rustyeddy/agency/engine"
	"github.com/rustyeddy/agency/engine/durable"
	"github.com/rustyeddy/agency/github"
)

func revisionCompletion(event engine.EventType, payload any) (durable.Completion, error) {
	return newCompletion(event, string(event), payload)
}

var ambiguous = durable.Reconciliation{Outcome: durable.Ambiguous}

func done(c durable.Completion, err error) (durable.Reconciliation, error) {
	if err != nil {
		return ambiguous, err
	}
	return durable.Reconciliation{Outcome: durable.Done, Completion: c}, nil
}

// reviser runs the revision.
type reviser struct{ host RevisionHost }

var _ durable.Adapter = reviser{}

// Execute has the host revise.
func (a reviser) Execute(ctx context.Context, scheduled engine.ScheduledAction) (durable.Completion, error) {
	var r RevisionRequest
	if err := json.Unmarshal(scheduled.Action.Data, &r); err != nil {
		return durable.Completion{}, fmt.Errorf("decode revision action: %w", err)
	}
	res, err := a.host.Revise(ctx, r)
	if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		return durable.Completion{}, err
	}
	res, err = a.revalidate(ctx, r, res)
	if cerr := ctx.Err(); cerr != nil {
		return durable.Completion{}, cerr
	}
	if err != nil {
		res.Outcome, res.Reason = outcomeStale, fmt.Sprintf("the pull request could not be read again after the revision: %v", err)
	}
	return revisionCompletion(revisionEventFinished, res)
}

// revalidate reads the pull request again after a successful revision, which is
// none if it is no longer at the parent.
func (a reviser) revalidate(ctx context.Context, r RevisionRequest, res RevisionResult) (RevisionResult, error) {
	if res.Outcome != RevisionOutcomeApproved {
		return res, nil
	}
	head, err := a.host.Head(ctx, r)
	if err != nil {
		return res, err
	}
	if !head.At(r.Parent) {
		res.Outcome = outcomeStale
		res.Reason = fmt.Sprintf("the pull request moved during the revision: its branch is at %q and its head at %q, not at %s",
			head.Branch, head.PullRequest, r.Parent)
	}
	return res, nil
}

// Reconcile takes only what was recorded: a revision is never run again, as it
// may have changed the worktree and called models.
func (a reviser) Reconcile(ctx context.Context, scheduled engine.ScheduledAction) (durable.Reconciliation, error) {
	var r RevisionRequest
	if err := json.Unmarshal(scheduled.Action.Data, &r); err != nil {
		return ambiguous, fmt.Errorf("decode revision action: %w", err)
	}
	res, found, err := a.host.Recorded(ctx, r)
	if err != nil || !found {
		return ambiguous, err
	}
	// A failed read leaves it to be reconciled again.
	if res, err = a.revalidate(ctx, r, res); err != nil {
		return ambiguous, err
	}
	return done(revisionCompletion(revisionEventFinished, res))
}

// publisher publishes an accepted revision.
type publisher struct{ host RevisionHost }

var _ durable.Adapter = publisher{}

func failedPublish(format string, args ...any) (durable.Completion, error) {
	return revisionCompletion(eventPublishFailed, publishFailed{Reason: fmt.Sprintf(format, args...)})
}

// Execute pushes only if the pull request is at the expected head now, and
// believes only what it reads back. An error means that what became of the push
// is unknown.
func (a publisher) Execute(ctx context.Context, scheduled engine.ScheduledAction) (durable.Completion, error) {
	var p publishing
	if err := json.Unmarshal(scheduled.Action.Data, &p); err != nil {
		return durable.Completion{}, fmt.Errorf("decode publish action: %w", err)
	}
	update := github.FastForward{Old: p.Publication.Update.Old, New: p.Publication.Update.New,
		Observe: func(ctx context.Context) (github.RemoteHead, error) { return a.host.Head(ctx, p.Request) },
		Push: func(ctx context.Context, old, new string) error {
			publication := p.Publication
			publication.Update.Old, publication.Update.New = old, new
			return a.host.Push(ctx, p.Request, publication)
		},
	}
	applied, err := update.Apply(ctx)
	switch {
	case err != nil:
		return durable.Completion{}, err
	case applied.Failure != nil:
		return failedPublish("%v", applied.Failure)
	}
	return revisionCompletion(eventPublished, publishDone{Pushed: applied.Pushed})
}

// Reconcile reads the remote. It never pushes: an update that was not applied
// needs a new approval.
func (a publisher) Reconcile(ctx context.Context, scheduled engine.ScheduledAction) (durable.Reconciliation, error) {
	var p publishing
	if err := json.Unmarshal(scheduled.Action.Data, &p); err != nil {
		return ambiguous, fmt.Errorf("decode publish action: %w", err)
	}
	head, err := a.host.Head(ctx, p.Request)
	if err != nil {
		return ambiguous, err
	}
	switch head.Readback(p.Publication.Update.Old, p.Publication.Update.New) {
	case github.ReadbackNew:
		return done(revisionCompletion(eventPublished, publishDone{}))
	case github.ReadbackOld:
		return done(failedPublish("an earlier push was not applied"))
	}
	return ambiguous, nil
}
