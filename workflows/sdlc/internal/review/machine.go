package review

import (
	"encoding/json"
	"fmt"
	"slices"

	"github.com/rustyeddy/agency/engine"
	"github.com/rustyeddy/agency/github"
)

// version names the definition. Change it if the states, the saved data or the
// meaning of the events change.
const version = "sdlc-review/1"

// The states of a review.
const (
	AwaitingReview engine.State = "awaiting_review"
	Reviewing      engine.State = "reviewing"
	Reviewed       engine.State = "reviewed"
)

const (
	eventObserved  engine.EventType = "pr.observed"
	eventRequested engine.EventType = "review.requested"
	eventCompleted engine.EventType = "review.completed"
	eventStale     engine.EventType = "review.stale"
	eventFailed    engine.EventType = "review.failed"

	actionReview = "sdlc.review"
)

// attempt is one request for a review and the evidence pinned for it. It is the
// data of the event that requests it and of the action.
type attempt struct {
	RequestID string          `json:"request_id"`
	Evidence  github.Evidence `json:"evidence"`

	// Candidate is set for the review of a commit that is not published: it is
	// reviewed, while Evidence.Head.SHA stays the head of the pull request, which
	// must not move.
	Candidate string `json:"candidate,omitempty"`
	// Payload is the host's input of the review, pinned with the request.
	Payload []byte `json:"payload,omitempty"`
}

// commit is the commit the attempt reviews.
func (a attempt) commit() string {
	if a.Candidate != "" {
		return a.Candidate
	}
	return a.Evidence.Head.SHA
}

// outcome is the data of the result events.
type outcome struct {
	RequestID string       `json:"request_id"`
	SHA       string       `json:"sha"`
	Verdict   *Verdict     `json:"verdict,omitempty"` // completed
	Head      *github.Head `json:"head,omitempty"`    // stale
	Reason    string       `json:"reason,omitempty"`  // failed
}

// data is the saved data of an instance. Attempt, Verdict and Failure are those
// of the latest request, and are cleared once the head changes or closes.
type data struct {
	PR      github.PullRequestID `json:"pr"`
	Head    *github.Head         `json:"head,omitempty"` // as last observed
	Attempt *attempt             `json:"attempt,omitempty"`
	Verdict *Verdict             `json:"verdict,omitempty"`
	Failure string               `json:"failure,omitempty"`
}

func cloneData(d data) data {
	if d.Head != nil {
		h := *d.Head
		d.Head = &h
	}
	if d.Attempt != nil {
		a := *d.Attempt
		a.Evidence.Reviews = slices.Clone(a.Evidence.Reviews)
		a.Evidence.CheckRuns = slices.Clone(a.Evidence.CheckRuns)
		a.Evidence.Statuses = slices.Clone(a.Evidence.Statuses)
		a.Payload = slices.Clone(a.Payload)
		d.Attempt = &a
	}
	if d.Verdict != nil {
		v := *d.Verdict
		v.Findings = slices.Clone(v.Findings)
		d.Verdict = &v
	}
	return d
}

func decode[T any](e engine.Event) (T, error) {
	var v T
	if err := json.Unmarshal(e.Data, &v); err != nil {
		return v, fmt.Errorf("decode %s: %w", e.Type, err)
	}
	return v, nil
}

// moved reports whether observing h ends the current attempt: the pull request
// is closed, or its head is another one than last observed.
func moved(d data, h github.Head) bool {
	return h.State != github.StateOpen || d.Head == nil || d.Head.State != github.StateOpen || d.Head.SHA != h.SHA
}

// unchanged guards an observation that leaves the current attempt standing.
func unchanged(d data, e engine.Event) bool {
	h, err := decode[github.Head](e)
	return err == nil && !moved(d, h)
}

func changed(d data, e engine.Event) bool { return !unchanged(d, e) }

func requestsOpen(_ data, e engine.Event) bool {
	a, err := decode[attempt](e)
	return err == nil && a.Evidence.Head.State == github.StateOpen
}

func requestsClosed(d data, e engine.Event) bool { return !requestsOpen(d, e) }

// current guards a result: one of another attempt is late, and ignored.
func current(d data, e engine.Event) bool {
	o, err := decode[outcome](e)
	return err == nil && d.Attempt != nil && o.RequestID == d.Attempt.RequestID && o.SHA == d.Attempt.Evidence.Head.SHA
}

func reset(d *data) { d.Attempt, d.Verdict, d.Failure = nil, nil, "" }

func observe(d *data, e engine.Event) ([]engine.Action, error) {
	h, err := decode[github.Head](e)
	if err != nil {
		return nil, err
	}
	if moved(*d, h) {
		reset(d)
	}
	d.Head = &h
	return nil, nil
}

func request(d *data, e engine.Event) ([]engine.Action, error) {
	a, err := decode[attempt](e)
	if err != nil {
		return nil, err
	}
	reset(d)
	head := a.Evidence.Head
	d.Head, d.Attempt = &head, &a
	encoded, err := json.Marshal(a)
	if err != nil {
		return nil, err
	}
	return []engine.Action{{Type: actionReview, Data: encoded}}, nil
}

func requestClosed(d *data, e engine.Event) ([]engine.Action, error) {
	a, err := decode[attempt](e)
	if err != nil {
		return nil, err
	}
	reset(d)
	d.Head = &a.Evidence.Head
	return nil, nil
}

func completed(d *data, e engine.Event) ([]engine.Action, error) {
	o, err := decode[outcome](e)
	if err != nil {
		return nil, err
	}
	d.Verdict, d.Failure = o.Verdict, ""
	return nil, nil
}

func stale(d *data, e engine.Event) ([]engine.Action, error) {
	o, err := decode[outcome](e)
	if err != nil {
		return nil, err
	}
	reset(d)
	d.Head = o.Head
	return nil, nil
}

func failed(d *data, e engine.Event) ([]engine.Action, error) {
	o, err := decode[outcome](e)
	if err != nil {
		return nil, err
	}
	d.Verdict, d.Failure = nil, o.Reason
	return nil, nil
}

func definition() (*engine.Definition[data], error) {
	var rows []engine.Transition[data]
	for _, from := range []engine.State{AwaitingReview, Reviewing, Reviewed} {
		// An explicit request supersedes whatever came before it.
		rows = append(rows,
			engine.Transition[data]{From: from, Event: eventRequested, Guard: requestsOpen, To: Reviewing, Callback: request},
			engine.Transition[data]{From: from, Event: eventRequested, Guard: requestsClosed, To: AwaitingReview, Callback: requestClosed},
		)
	}
	rows = append(rows,
		engine.Transition[data]{From: AwaitingReview, Event: eventObserved, To: AwaitingReview, Callback: observe},
		engine.Transition[data]{From: Reviewing, Event: eventObserved, Guard: unchanged, To: Reviewing, Callback: observe},
		engine.Transition[data]{From: Reviewing, Event: eventObserved, Guard: changed, To: AwaitingReview, Callback: observe},
		engine.Transition[data]{From: Reviewed, Event: eventObserved, Guard: unchanged, To: Reviewed, Callback: observe},
		engine.Transition[data]{From: Reviewed, Event: eventObserved, Guard: changed, To: AwaitingReview, Callback: observe},
		engine.Transition[data]{From: Reviewing, Event: eventCompleted, Guard: current, To: Reviewed, Callback: completed},
		engine.Transition[data]{From: Reviewing, Event: eventStale, Guard: current, To: AwaitingReview, Callback: stale},
		engine.Transition[data]{From: Reviewing, Event: eventFailed, Guard: current, To: AwaitingReview, Callback: failed},
	)
	return engine.NewDefinition(cloneData, rows)
}
