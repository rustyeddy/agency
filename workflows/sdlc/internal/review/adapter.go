package review

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/rustyeddy/agency/engine"
	"github.com/rustyeddy/agency/engine/durable"
	"github.com/rustyeddy/agency/github"
)

// adapter runs the reviewer for the review action.
type adapter struct {
	reader    Reader
	reviewer  Reviewer
	observing *observations
}

var _ durable.Adapter = adapter{}

// Execute reviews the pinned commit, if it is still the head of the open pull
// request both before and after the reviewer runs. A failure is a result, which
// a new request can follow. Cancellation is an error: what became of the review
// is then unknown.
func (a adapter) Execute(ctx context.Context, action engine.ScheduledAction) (durable.Completion, error) {
	var pinned attempt
	if err := json.Unmarshal(action.Action.Data, &pinned); err != nil {
		return durable.Completion{}, fmt.Errorf("decode review action: %w", err)
	}
	pr, sha := pinned.Evidence.Head.PR, pinned.Evidence.Head.SHA
	result := outcome{RequestID: pinned.RequestID, SHA: sha}

	head, err := a.head(ctx, pr)
	switch {
	case err != nil:
		return failure(ctx, result, fmt.Errorf("read the head before the review: %w", err))
	case head.State != github.StateOpen || head.SHA != sha:
		result.Head = &head
		return completion(eventStale, result)
	}

	// Not held while reviewing, so that the pull request can still be observed.
	a.observing.release()
	verdict, reviewErr := a.reviewer.Review(ctx, Input{RequestID: pinned.RequestID, Evidence: pinned.Evidence,
		Candidate: pinned.Candidate, Payload: pinned.Payload})
	if err := ctx.Err(); err != nil {
		return durable.Completion{}, err
	}

	head, err = a.head(ctx, pr)
	switch {
	case err != nil:
		return failure(ctx, result, fmt.Errorf("read the head after the review: %w", err))
	case head.State != github.StateOpen || head.SHA != sha:
		result.Head = &head
		return completion(eventStale, result)
	case reviewErr != nil:
		return failure(ctx, result, fmt.Errorf("review: %w", reviewErr))
	}
	if err := check(verdict, pinned.commit()); err != nil {
		return failure(ctx, result, err)
	}
	result.Verdict = &verdict
	return completion(eventCompleted, result)
}

// Reconcile cannot know what became of a review that was started, so it never
// lets the reviewer be called again for it.
func (adapter) Reconcile(context.Context, engine.ScheduledAction) (durable.Reconciliation, error) {
	return durable.Reconciliation{Outcome: durable.Ambiguous}, nil
}

// head reads the head, ordered with other observations. See [observations].
func (a adapter) head(ctx context.Context, pr github.PullRequestID) (github.Head, error) {
	a.observing.keep()
	h, err := a.reader.Head(ctx, pr)
	if err != nil {
		return github.Head{}, err
	}
	return h, checkHead(h, pr)
}

func failure(ctx context.Context, result outcome, cause error) (durable.Completion, error) {
	if err := ctx.Err(); err != nil {
		return durable.Completion{}, err
	}
	result.Reason = cause.Error()
	return completion(eventFailed, result)
}

func completion(event engine.EventType, result outcome) (durable.Completion, error) {
	encoded, err := json.Marshal(result)
	if err != nil {
		return durable.Completion{}, fmt.Errorf("encode review result: %w", err)
	}
	return durable.Completion{Result: engine.Result{Type: event, Data: encoded}, Evidence: encoded}, nil
}
