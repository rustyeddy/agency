package revise

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/rustyeddy/agency/engine"
	"github.com/rustyeddy/agency/engine/durable"
)

func completion(event engine.EventType, payload any) (durable.Completion, error) {
	encoded, err := json.Marshal(payload)
	if err != nil {
		return durable.Completion{}, fmt.Errorf("encode %s: %w", event, err)
	}
	return durable.Completion{Result: engine.Result{Type: event, Data: encoded}, Evidence: encoded}, nil
}

var ambiguous = durable.Reconciliation{Outcome: durable.Ambiguous}

func done(c durable.Completion, err error) (durable.Reconciliation, error) {
	if err != nil {
		return ambiguous, err
	}
	return durable.Reconciliation{Outcome: durable.Done, Completion: c}, nil
}

// reviser runs the revision.
type reviser struct{ host Host }

var _ durable.Adapter = reviser{}

// Execute has the host revise.
func (a reviser) Execute(ctx context.Context, scheduled engine.ScheduledAction) (durable.Completion, error) {
	var r Request
	if err := json.Unmarshal(scheduled.Action.Data, &r); err != nil {
		return durable.Completion{}, fmt.Errorf("decode revision action: %w", err)
	}
	result, err := a.host.Revise(ctx, r)
	if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		return durable.Completion{}, err
	}
	result, err = a.revalidate(ctx, r, result)
	if cerr := ctx.Err(); cerr != nil {
		return durable.Completion{}, cerr
	}
	if err != nil {
		result.Outcome, result.Reason = outcomeStale, fmt.Sprintf("the pull request could not be read again after the revision: %v", err)
	}
	return completion(eventFinished, result)
}

// revalidate reads the pull request again after a successful revision, which is
// none if it is no longer at the parent.
func (a reviser) revalidate(ctx context.Context, r Request, result Result) (Result, error) {
	if result.Outcome != OutcomeApproved {
		return result, nil
	}
	head, err := a.host.Head(ctx, r)
	if err != nil {
		return result, err
	}
	if !head.at(r.Parent) {
		result.Outcome = outcomeStale
		result.Reason = fmt.Sprintf("the pull request moved during the revision: its branch is at %q and its head at %q, not at %s",
			head.Branch, head.PullRequest, r.Parent)
	}
	return result, nil
}

// Reconcile takes only what was recorded: a revision is never run again, as it
// may have changed the worktree and called models.
func (a reviser) Reconcile(ctx context.Context, scheduled engine.ScheduledAction) (durable.Reconciliation, error) {
	var r Request
	if err := json.Unmarshal(scheduled.Action.Data, &r); err != nil {
		return ambiguous, fmt.Errorf("decode revision action: %w", err)
	}
	result, found, err := a.host.Recorded(ctx, r)
	if err != nil || !found {
		return ambiguous, err
	}
	// A failed read leaves it to be reconciled again.
	if result, err = a.revalidate(ctx, r, result); err != nil {
		return ambiguous, err
	}
	return done(completion(eventFinished, result))
}

// publisher publishes an accepted revision.
type publisher struct{ host Host }

var _ durable.Adapter = publisher{}

func failedPublish(format string, args ...any) (durable.Completion, error) {
	return completion(eventPublishFailed, publishFailed{Reason: fmt.Sprintf(format, args...)})
}

// Execute pushes only if the pull request is at the expected head now, and
// believes only what it reads back. An error means that what became of the push
// is unknown.
func (a publisher) Execute(ctx context.Context, scheduled engine.ScheduledAction) (durable.Completion, error) {
	var p publishing
	if err := json.Unmarshal(scheduled.Action.Data, &p); err != nil {
		return durable.Completion{}, fmt.Errorf("decode publish action: %w", err)
	}
	old, next := p.Publication.Update.Old, p.Publication.Update.New
	head, err := a.host.Head(ctx, p.Request)
	switch {
	case ctx.Err() != nil:
		return durable.Completion{}, ctx.Err()
	case err != nil:
		return failedPublish("nothing was sent: %v", err)
	case head.at(next):
		return completion(eventPublished, publishDone{})
	case head.Branch == next:
		return durable.Completion{}, errors.New("the branch has the new commit, but the pull request does not show it yet")
	case !head.at(old):
		return failedPublish("nothing was sent: the branch is at %q and the pull request at %q, not at %s", head.Branch, head.PullRequest, old)
	}
	pushErr := a.host.Push(ctx, p.Request, p.Publication)
	after, err := a.host.Head(ctx, p.Request)
	if cerr := ctx.Err(); cerr != nil {
		return durable.Completion{}, cerr
	}
	switch {
	case err != nil:
		return durable.Completion{}, fmt.Errorf("what became of the push is unknown: %w", errors.Join(err, pushErr))
	case after.at(next):
		return completion(eventPublished, publishDone{Pushed: pushErr == nil})
	case pushErr != nil && after.at(old):
		return failedPublish("%v", pushErr)
	}
	// Anything else, such as a third commit, may follow a push that landed.
	return durable.Completion{}, errors.Join(fmt.Errorf("what became of the push is unknown: the branch reads back at %q and the pull request at %q",
		after.Branch, after.PullRequest), pushErr)
}

// Reconcile reads the remote. It never pushes: an update that was not applied
// needs a new approval.
func (a publisher) Reconcile(ctx context.Context, scheduled engine.ScheduledAction) (durable.Reconciliation, error) {
	var p publishing
	if err := json.Unmarshal(scheduled.Action.Data, &p); err != nil {
		return ambiguous, fmt.Errorf("decode publish action: %w", err)
	}
	head, err := a.host.Head(ctx, p.Request)
	switch {
	case err != nil:
		return ambiguous, err
	case head.at(p.Publication.Update.New):
		return done(completion(eventPublished, publishDone{}))
	case head.at(p.Publication.Update.Old):
		return done(failedPublish("an earlier push was not applied"))
	}
	return ambiguous, nil
}
