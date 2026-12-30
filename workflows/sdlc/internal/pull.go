package internal

// The durable opening of the draft pull request of a published topic branch.

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"sync"

	"github.com/rustyeddy/agency/engine"
	"github.com/rustyeddy/agency/engine/durable"
)

// pullVersion names the definition. Change it if the states, the saved data or
// the meaning of the events change.
const pullVersion = "sdlc-pull/1"

// The states of a pull request, besides Approved.
const (
	PullCreating  engine.State = "creating"  // The request to open it may be sent.
	PullVerifying engine.State = "verifying" // It was opened, and is to be read back.
	PullRecorded  engine.State = "recorded"  // It was opened, read back and recorded.
	PullExisting  engine.State = "existing"  // One was there; it is not recorded.
)

const (
	eventPull       engine.EventType = "pull.requested"
	eventCreated    engine.EventType = "pull.created"
	eventExisting   engine.EventType = "pull.existing"
	eventNotCreated engine.EventType = "pull.refused"
	eventRegistered engine.EventType = "pull.registered"

	topicActionCreate = "sdlc.create-pull"
	actionVerify      = "sdlc.verify-pull"
)

// errUncertain is of a request to open a pull request whose effect is unknown.
var errUncertain = errors.New("sdlc: the request to open the pull request may have been sent, and it will not be sent again. " +
	"You may open the draft pull request by hand, with the previewed base, title and body, and run the command again: " +
	"that pull request is then reused but not recorded, so the run cannot be revised")

// PullPins is the pull request as it was approved. It is saved when the instance
// is made, before any effect, and an instance is of one PullPins only.
type PullPins struct {
	Digest     string `json:"digest"` // Of the approved proposal.
	RunID      string `json:"run_id"`
	Repo       string `json:"repo"`
	BaseBranch string `json:"base_branch"`
	Base       string `json:"base"`   // Its commit.
	Branch     string `json:"branch"` // The topic branch.
	Commit     string `json:"commit"` // The candidate.
	Title      string `json:"title"`
	Body       string `json:"body"`
	Issue      int    `json:"issue"`
}

func (p PullPins) validate() error {
	for _, v := range []string{p.Digest, p.RunID, p.Repo, p.BaseBranch, p.Base, p.Branch, p.Commit, p.Title, p.Body} {
		if v == "" {
			return errors.New("sdlc: the pull request is not pinned: a field is empty")
		}
	}
	if p.Issue <= 0 {
		return errors.New("sdlc: the pull request is not pinned: there is no issue")
	}
	return nil
}

// PullHost does the work of opening a pull request.
type PullHost interface {
	// Preflight fails unless the remote branch is at the commit and the default
	// branch is still where it was approved. It only reads.
	Preflight(context.Context, PullPins) error
	// Find returns the number of a verified matching open pull request, or 0 if
	// there is none. A non-matching, multiple or replacement pull request, or a
	// conflicting record, is an error. It only reads.
	Find(context.Context, PullPins) (int, error)
	// Create sends exactly one request to open the pull request. It returns a
	// number only from a reply that can be trusted.
	Create(context.Context, PullPins) (int, error)
	// Register reads the pull request back, checks it strictly and records it.
	// It is idempotent.
	Register(context.Context, PullPins, int) error
}

// created is the data of eventCreated: the number that the reply to the
// workflow's own request gave.
type created struct {
	Number int `json:"number"`
}

// existing is the data of eventExisting. AfterPost says that the request to open
// one may have been sent before it was found.
type existing struct {
	Number    int  `json:"number"`
	AfterPost bool `json:"after_post"`
}

// registered is the data of eventRegistered.
type registered struct{}

// verification is the data of actionVerify.
type verification struct {
	Pins   PullPins `json:"pins"`
	Number int      `json:"number"`
}

type pullData struct {
	Pins      PullPins `json:"pins"`
	Failure   string   `json:"failure,omitempty"`
	Number    int      `json:"number,omitempty"`
	AfterPost bool     `json:"after_post,omitempty"`
}

type creator struct{ host PullHost }

var _ durable.Adapter = creator{}

// Execute sends the request at most once, and only if no pull request is there.
// A failure before it is a result; an error means that what became of it is
// unknown.
func (a creator) Execute(ctx context.Context, scheduled engine.ScheduledAction) (durable.Completion, error) {
	var p PullPins
	if err := json.Unmarshal(scheduled.Action.Data, &p); err != nil {
		return durable.Completion{}, fmt.Errorf("decode create action: %w", err)
	}
	number := 0
	err := a.host.Preflight(ctx, p)
	if err == nil {
		number, err = a.host.Find(ctx, p)
	}
	if err != nil {
		return publicationCompletion(eventNotCreated, publicationRefused{Reason: err.Error()})
	}
	if number > 0 {
		return publicationCompletion(eventExisting, existing{Number: number})
	}
	number, createErr := a.host.Create(ctx, p)
	if createErr == nil && number > 0 {
		return publicationCompletion(eventCreated, created{Number: number})
	}
	if createErr == nil {
		createErr = errors.New("sdlc: the reply gave no pull request number")
	}
	// A failed reply can follow a successful write. One found now is never taken
	// for the one this request opened.
	found, findErr := a.host.Find(ctx, p)
	if findErr == nil && found > 0 {
		return publicationCompletion(eventExisting, existing{Number: found, AfterPost: true})
	}
	return durable.Completion{}, errors.Join(errUncertain, createErr, findErr)
}

// Reconcile looks for the pull request. It never sends the request, and never
// says that it was not sent: one that is not there may yet appear.
func (a creator) Reconcile(ctx context.Context, scheduled engine.ScheduledAction) (durable.Reconciliation, error) {
	ambiguous := durable.Reconciliation{Outcome: durable.Ambiguous}
	var p PullPins
	if err := json.Unmarshal(scheduled.Action.Data, &p); err != nil {
		return ambiguous, fmt.Errorf("decode create action: %w", err)
	}
	number, err := a.host.Find(ctx, p)
	if err == nil && number <= 0 {
		err = errors.New("sdlc: GitHub shows no pull request for the branch")
	}
	if err != nil {
		return ambiguous, errors.Join(errUncertain, err)
	}
	c, err := publicationCompletion(eventExisting, existing{Number: number, AfterPost: true})
	if err != nil {
		return ambiguous, err
	}
	return durable.Reconciliation{Outcome: durable.Done, Completion: c}, nil
}

type verifier struct{ host PullHost }

var _ durable.Adapter = verifier{}

// Execute reads the opened pull request back and records it.
func (a verifier) Execute(ctx context.Context, scheduled engine.ScheduledAction) (durable.Completion, error) {
	var v verification
	if err := json.Unmarshal(scheduled.Action.Data, &v); err != nil {
		return durable.Completion{}, fmt.Errorf("decode verify action: %w", err)
	}
	if err := a.host.Register(ctx, v.Pins, v.Number); err != nil {
		return durable.Completion{}, err
	}
	return publicationCompletion(eventRegistered, registered{})
}

// Reconcile has Execute run again: Register only reads the remote and makes an
// idempotent local record.
func (a verifier) Reconcile(context.Context, engine.ScheduledAction) (durable.Reconciliation, error) {
	return durable.Reconciliation{Outcome: durable.NotDone}, nil
}

func pullDefinition() (*engine.Definition[pullData], error) {
	found := func(d *pullData, e engine.Event) ([]engine.Action, error) {
		v, err := decodeEvent[existing](e)
		d.Number, d.AfterPost = v.Number, v.AfterPost
		return nil, err
	}
	return engine.NewDefinition(func(d pullData) pullData { return d }, []engine.Transition[pullData]{
		{From: PublicationApproved, Event: eventPull, To: PullCreating, Callback: func(d *pullData, _ engine.Event) ([]engine.Action, error) {
			d.Failure = ""
			encoded, err := json.Marshal(d.Pins)
			if err != nil {
				return nil, err
			}
			return []engine.Action{{Type: topicActionCreate, Data: encoded}}, nil
		}},
		// The number is saved with this transition, before the readback can start.
		{From: PullCreating, Event: eventCreated, To: PullVerifying, Callback: func(d *pullData, e engine.Event) ([]engine.Action, error) {
			v, err := decodeEvent[created](e)
			if err != nil {
				return nil, err
			}
			d.Number = v.Number
			encoded, err := json.Marshal(verification{Pins: d.Pins, Number: v.Number})
			if err != nil {
				return nil, err
			}
			return []engine.Action{{Type: actionVerify, Data: encoded}}, nil
		}},
		{From: PullCreating, Event: eventExisting, To: PullExisting, Callback: found},
		{From: PullCreating, Event: eventNotCreated, To: PublicationApproved, Callback: func(d *pullData, e engine.Event) ([]engine.Action, error) {
			f, err := decodeEvent[publicationRefused](e)
			d.Failure = f.Reason
			return nil, err
		}},
		{From: PullVerifying, Event: eventRegistered, To: PullRecorded, Callback: func(*pullData, engine.Event) ([]engine.Action, error) {
			return nil, nil
		}},
	})
}

// PullConfig describes one pull request.
type PullConfig struct {
	Store *durable.Store

	// Instance identifies the pull request in the store.
	Instance string

	// Pins is saved when the instance is made. For one that exists, it must be
	// the saved one.
	Pins PullPins

	Host PullHost

	// Clock stamps events. Nil means [engine.SystemClock].
	Clock engine.Clock
}

// PullOutcome is how a call of Publish ended, if the outcome is known.
type PullOutcome struct {
	State  engine.State // Recorded or Existing, or Approved if nothing was sent.
	Number int          // Of the pull request; 0 if Approved.
	// Refused says why nothing was sent; empty unless Approved.
	Refused string
	// Opened says that this call recorded the pull request that the workflow
	// opened.
	Opened bool
	// Found says that this call found the pull request after the request to open
	// one may have been sent.
	Found bool
}

// Pull is one open pull request publication. While it is open, no other
// can open it.
type Pull struct {
	runner   *durable.Runner[pullData]
	instance string
	clock    engine.Clock

	// mu serializes Publish.
	mu sync.Mutex
}

// OpenPull opens the publication, saving the pins if the store has none. It
// calls no host.
func OpenPull(cfg PullConfig) (*Pull, error) {
	if cfg.Host == nil {
		return nil, errors.New("sdlc: nil host")
	}
	if err := cfg.Pins.validate(); err != nil {
		return nil, err
	}
	if cfg.Clock == nil {
		cfg.Clock = engine.SystemClock{}
	}
	def, err := pullDefinition()
	if err != nil {
		return nil, err
	}
	runner, err := durable.Open(durable.Config[pullData]{
		Store:      cfg.Store,
		Instance:   cfg.Instance,
		Version:    pullVersion,
		Definition: def,
		Initial:    PublicationApproved,
		Data:       pullData{Pins: cfg.Pins},
		Adapters: map[string]durable.Adapter{
			topicActionCreate: creator{host: cfg.Host},
			actionVerify:      verifier{host: cfg.Host},
		},
		Clock: cfg.Clock,
	})
	if err != nil {
		return nil, err
	}
	status := runner.Status()
	if err = status.Err; err == nil && status.Data.Pins != cfg.Pins {
		err = fmt.Errorf("sdlc: the saved pull request of run %s is of another approval or other commits", cfg.Pins.RunID)
	}
	if err != nil {
		return nil, errors.Join(err, runner.Close())
	}
	return &Pull{runner: runner, instance: cfg.Instance, clock: cfg.Clock}, nil
}

// Publish takes the publication to Recorded or Existing, or back to Approved if
// it was refused before anything was sent. A saved request that did not begin is
// carried out, and one that did is only looked for. An error means that the
// outcome is not verified. Overlapping calls run one at a time.
func (w *Pull) Publish(ctx context.Context) (PullOutcome, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	// Saved events first, up to an unfinished action.
	for len(w.runner.Status().Actions) == 0 {
		progressed, err := w.runner.Step(ctx)
		if err != nil {
			return PullOutcome{}, err
		}
		if !progressed {
			break
		}
	}
	before := w.runner.Status()
	if before.State == PublicationApproved && len(before.Actions) == 0 {
		err := w.runner.Submit(ctx, engine.Event{ID: "pull:" + rand.Text(), Type: eventPull, Source: "host",
			Target: w.instance, Timestamp: w.clock.Now(), Data: []byte("{}")})
		if err != nil {
			return PullOutcome{}, err
		}
	}
	for {
		progressed, err := w.runner.Step(ctx)
		if err != nil {
			return PullOutcome{}, w.stopped(ctx, err)
		}
		if !progressed {
			break
		}
	}
	after := w.runner.Status()
	out := PullOutcome{State: after.State, Number: after.Data.Number, Refused: after.Data.Failure}
	out.Opened = before.State != PullRecorded && after.State == PullRecorded
	out.Found = before.State != PullExisting && after.State == PullExisting && after.Data.AfterPost
	return out, nil
}

// stopped is the error of a step that failed. A cancelled step gives only the
// context's error, so an unfinished create is said to be uncertain here.
func (w *Pull) stopped(ctx context.Context, err error) error {
	if ctx.Err() == nil {
		return err
	}
	for _, a := range w.runner.Status().Actions {
		if a.Started && a.Action.Type == topicActionCreate {
			return errors.Join(errUncertain, err)
		}
	}
	return err
}

// Close waits for a step in progress and releases the instance.
func (w *Pull) Close() error { return w.runner.Close() }
