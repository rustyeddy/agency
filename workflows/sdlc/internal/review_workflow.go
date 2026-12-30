package internal

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/rustyeddy/agency/engine"
	"github.com/rustyeddy/agency/engine/durable"
	"github.com/rustyeddy/agency/github"
)

// ReviewConfig describes the review of one pull request.
type ReviewConfig struct {
	Store *durable.Store

	// Instance identifies the review in the store. It is used for one pull
	// request only. See [durable.Config] for its limits.
	Instance string

	PR github.PullRequestID

	Reader   Reader
	Reviewer Reviewer

	// Clock stamps events. Nil means [engine.SystemClock].
	Clock engine.Clock
}

// ReviewStatus describes a review as far as it has been driven.
type ReviewStatus struct {
	State engine.State // AwaitingReview, Reviewing or Reviewed.
	PR    github.PullRequestID

	// Head is the pull request as last observed. It is nil before the first
	// observation.
	Head *github.Head

	// RequestID and Evidence are those of the latest review request. They are
	// empty once the head has changed or closed.
	RequestID string
	Evidence  *github.Evidence

	// Verdict is that of the latest request, about Candidate if that is set, and
	// else about Evidence.Head.SHA. It is nil unless State is Reviewed.
	Verdict   *Verdict
	Candidate string

	// Failure is why the latest request gave no verdict.
	Failure string

	// Err is why the review is paused, or nil.
	Err error
}

// ReviewWorkflow is the open review of one pull request. Its methods are safe for
// concurrent use.
type ReviewWorkflow struct {
	runner   *durable.Runner[reviewData]
	instance string
	pr       github.PullRequestID
	reader   Reader
	clock    engine.Clock

	// stepping serializes Step, so that what the adapter keeps is released by
	// the step that ran it.
	stepping  sync.Mutex
	observing *observations
}

// observations makes a read of the pull request and the acceptance of what it
// found one step, so that observations are accepted in the order they were read.
// Refresh, RequestReview and the adapter's reads all take it.
type observations struct {
	sync.Mutex

	// kept reports that the adapter holds the lock. Only the goroutine running
	// a step uses it.
	kept bool
}

// keep locks until release. The adapter does not release before returning a
// result, which the runner has yet to accept.
func (o *observations) keep() {
	o.Lock()
	o.kept = true
}

func (o *observations) release() {
	if o.kept {
		o.kept = false
		o.Unlock()
	}
}

// OpenReview opens the review, creating it if the store has none. It calls neither
// the reader nor the reviewer. It refuses an instance of another pull request.
func OpenReview(cfg ReviewConfig) (*ReviewWorkflow, error) {
	switch {
	case cfg.Reader == nil:
		return nil, errors.New("sdlc: nil reader")
	case cfg.Reviewer == nil:
		return nil, errors.New("sdlc: nil reviewer")
	}
	if err := cfg.PR.Validate(); err != nil {
		return nil, err
	}
	if cfg.Clock == nil {
		cfg.Clock = engine.SystemClock{}
	}
	def, err := reviewDefinition()
	if err != nil {
		return nil, err
	}
	observing := &observations{}
	runner, err := durable.Open(durable.Config[reviewData]{
		Store:      cfg.Store,
		Instance:   cfg.Instance,
		Version:    reviewVersion,
		Definition: def,
		Initial:    AwaitingReview,
		Data:       reviewData{PR: cfg.PR},
		Adapters:   map[string]durable.Adapter{reviewActionReview: reviewAdapter{reader: cfg.Reader, reviewer: cfg.Reviewer, observing: observing}},
		Clock:      cfg.Clock,
	})
	if err != nil {
		return nil, err
	}
	status := runner.Status()
	// The only pause at opening is an instance of another definition version,
	// whose pull request cannot be told.
	if err = status.Err; err == nil {
		saved := status.Data.PR
		if saved.Number != cfg.PR.Number || !strings.EqualFold(saved.Repo, cfg.PR.Repo) {
			err = fmt.Errorf("sdlc: instance %q reviews %s, not %s", cfg.Instance, saved, cfg.PR)
		}
	}
	if err != nil {
		return nil, errors.Join(err, runner.Close())
	}
	// The saved spelling is used, so that observations compare equal.
	return &ReviewWorkflow{runner: runner, instance: cfg.Instance, pr: status.Data.PR, reader: cfg.Reader, clock: cfg.Clock, observing: observing}, nil
}

// Refresh reads the pull request and submits what it found. It takes effect
// when [ReviewWorkflow.Step] reaches it, and schedules no review.
func (w *ReviewWorkflow) Refresh(ctx context.Context) error {
	w.observing.Lock()
	defer w.observing.Unlock()
	evidence, err := w.read(ctx)
	if err != nil {
		return err
	}
	return w.submit(ctx, "refresh:"+rand.Text(), eventObserved, evidence.Head)
}

// RequestReview reads the pull request and submits a request to review its head
// as it is now. The host gives each new request its own ID; submitting an ID
// again, for example after an error, schedules no second review. If the pull
// request is closed, no review is scheduled.
func (w *ReviewWorkflow) RequestReview(ctx context.Context, id string) error {
	if id == "" {
		return errors.New("sdlc: empty request ID")
	}
	w.observing.Lock()
	defer w.observing.Unlock()
	evidence, err := w.read(ctx)
	if err != nil {
		return err
	}
	return w.submit(ctx, "request:"+id, reviewEventRequested, attempt{RequestID: id, Evidence: evidence})
}

// RequestCandidateReview submits a request to review candidate, a commit that is
// not published, on top of the pull request's head parent. It reads the pull
// request and refuses unless it is open at parent. The head is checked again
// just before and after the reviewer, and the verdict must be about candidate.
// payload is saved with the request and given to the reviewer.
func (w *ReviewWorkflow) RequestCandidateReview(ctx context.Context, id, parent, candidate string, payload []byte) error {
	switch {
	case id == "":
		return errors.New("sdlc: empty request ID")
	case !reviewFullSHA.MatchString(parent) || !reviewFullSHA.MatchString(candidate) || parent == candidate:
		return errors.New("sdlc: a candidate review needs a full parent SHA and another full candidate SHA")
	}
	w.observing.Lock()
	defer w.observing.Unlock()
	evidence, err := w.read(ctx)
	if err != nil {
		return err
	}
	if evidence.Head.State != github.StateOpen || evidence.Head.SHA != parent {
		return fmt.Errorf("sdlc: pull request %s is %s at %s, not open at the parent %s", w.pr, evidence.Head.State, evidence.Head.SHA, parent)
	}
	return w.submit(ctx, "request:"+id, reviewEventRequested, attempt{RequestID: id, Evidence: evidence, Candidate: candidate, Payload: payload})
}

// read reads fresh evidence, unless the review is paused.
func (w *ReviewWorkflow) read(ctx context.Context) (github.Evidence, error) {
	if err := w.runner.Status().Err; err != nil {
		return github.Evidence{}, err
	}
	evidence, err := w.reader.Evidence(ctx, w.pr)
	if err != nil {
		return github.Evidence{}, err
	}
	return evidence, checkHead(evidence.Head, w.pr)
}

func (w *ReviewWorkflow) submit(ctx context.Context, id string, typ engine.EventType, payload any) error {
	encoded, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("sdlc: encode %s: %w", typ, err)
	}
	return w.runner.Submit(ctx, engine.Event{
		ID:        id,
		Type:      typ,
		Source:    "host",
		Target:    w.instance,
		Timestamp: w.clock.Now(),
		Data:      encoded,
	})
}

// Step does at most one unit of work, as [durable.Runner.Step] does.
func (w *ReviewWorkflow) Step(ctx context.Context) (bool, error) {
	w.stepping.Lock()
	defer w.stepping.Unlock()
	// Deferred, to run once the runner has accepted the adapter's result.
	defer w.observing.release()
	return w.runner.Step(ctx)
}

// Status returns a copy of the current status.
func (w *ReviewWorkflow) Status() ReviewStatus {
	s := w.runner.Status()
	status := reviewStatusOf(s.State, s.Data)
	status.PR, status.Err = w.pr, s.Err
	return status
}

func reviewStatusOf(state engine.State, d reviewData) ReviewStatus {
	status := ReviewStatus{State: state, PR: d.PR, Head: d.Head, Verdict: d.Verdict, Failure: d.Failure}
	if a := d.Attempt; a != nil {
		status.RequestID, status.Evidence, status.Candidate = a.RequestID, &a.Evidence, a.Candidate
	}
	return status
}

// PeekReview reads a saved review without opening it, and whether there is one.
func PeekReview(dir, instance string) (ReviewStatus, bool, error) {
	saved, found, err := durable.Peek[reviewData](dir, instance)
	if err != nil || !found {
		return ReviewStatus{}, false, err
	}
	if saved.Version != reviewVersion {
		return ReviewStatus{}, false, fmt.Errorf("sdlc: instance %q was saved as %q, and this build reads %q", instance, saved.Version, reviewVersion)
	}
	return reviewStatusOf(saved.State, saved.Data), true, nil
}

// Close waits for a step in progress and releases the instance.
func (w *ReviewWorkflow) Close() error { return w.runner.Close() }
