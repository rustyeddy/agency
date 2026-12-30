// Package admission is the durable admission of an approved plan: what a run is
// pinned to is saved before its worktree is created, so that a restart can tell
// what became of the creation. It writes nothing to GitHub. The host does the
// work.
package admission

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"unicode/utf8"

	"github.com/rustyeddy/agency/engine"
	"github.com/rustyeddy/agency/engine/durable"
	"github.com/rustyeddy/agency/workflows/sdlc/internal/result"
)

// version names the definition. Change it if the states, the saved data or the
// meaning of the events change.
const version = "sdlc-admission/1"

// The states of an admission.
const (
	Approved engine.State = "approved" // Nothing is saved.
	Creating engine.State = "creating" // The pins are saved.
	Created  engine.State = "created"  // The worktree was created.
	Failed   engine.State = "failed"   // Creating was refused; final.
)

const (
	eventRequested engine.EventType = "admission.requested"
	eventFinished  engine.EventType = "admission.finished"

	actionCreate = "sdlc.create-worktree"
)

// Pins is what an admitted run is bound to. Paths are bytes, as they need not be
// valid UTF-8.
type Pins struct {
	RunID      string `json:"run_id"`
	Repo       string `json:"repo"`
	Issue      int    `json:"issue"`
	PlanDigest string `json:"plan_digest"`
	Approver   string `json:"approver"`
	Base       string `json:"base"`     // The exact commit.
	Checkout   []byte `json:"checkout"` // Its canonical root.
	Branch     string `json:"branch"`
	Path       []byte `json:"path"`  // Of the worktree.
	Token      string `json:"token"` // Of its ownership marker.
}

func (p Pins) validate() error {
	for _, v := range []string{p.RunID, p.Repo, p.PlanDigest, p.Approver, p.Base, string(p.Checkout), p.Branch, string(p.Path), p.Token} {
		if v == "" {
			return errors.New("sdlc: the admission is not pinned: a field is empty")
		}
	}
	// Saving as JSON changes such text. The paths are bytes, saved as they are.
	for _, v := range []string{p.RunID, p.Repo, p.PlanDigest, p.Approver, p.Base, p.Branch, p.Token} {
		if !utf8.ValidString(v) {
			return errors.New("sdlc: the admission cannot be pinned: a field is not UTF-8")
		}
	}
	if p.Issue <= 0 {
		return errors.New("sdlc: the admission is not pinned: there is no issue")
	}
	return nil
}

// Equal reports whether every field of p and q is the same.
func (p Pins) Equal(q Pins) bool {
	return p.RunID == q.RunID && p.Repo == q.Repo && p.Issue == q.Issue && p.PlanDigest == q.PlanDigest &&
		p.Approver == q.Approver && p.Base == q.Base && bytes.Equal(p.Checkout, q.Checkout) &&
		p.Branch == q.Branch && bytes.Equal(p.Path, q.Path) && p.Token == q.Token
}

// Result is what creating came to.
type Result struct {
	// Refused says why nothing was written; empty means that the worktree was
	// created.
	Refused string `json:"refused,omitempty"`
}

// Host creates the worktree.
type Host interface {
	// Create creates it, after it has checked the pins. An error means that the
	// outcome is unknown; a Result with Refused, that nothing was written.
	Create(context.Context, Pins) (Result, error)
	// Look reads what became of a creation that was started. It writes nothing.
	// A result means that the worktree is fully created and owned; nil, that
	// nothing of the branch or the worktree exists, so creating is safe; an
	// error, that neither can be told.
	Look(context.Context, Pins) (*Result, error)
}

// request is the data of eventRequested, and of the action.
type request struct {
	Pins Pins `json:"pins"`
}

type data struct {
	Pins    Pins   `json:"pins"`
	Refused string `json:"refused,omitempty"`
}

type adapter struct{ host Host }

var _ durable.Adapter = adapter{}

func decode(scheduled engine.ScheduledAction) (request, error) {
	var v request
	if err := json.Unmarshal(scheduled.Action.Data, &v); err != nil {
		return v, fmt.Errorf("decode %s action: %w", scheduled.Action.Type, err)
	}
	return v, nil
}

func completion(r Result) (durable.Completion, error) {
	return result.Completion(eventFinished, string(eventFinished), r)
}

// Execute creates the worktree.
func (a adapter) Execute(ctx context.Context, scheduled engine.ScheduledAction) (durable.Completion, error) {
	v, err := decode(scheduled)
	if err != nil {
		return durable.Completion{}, err
	}
	r, err := a.host.Create(ctx, v.Pins)
	if err != nil {
		return durable.Completion{}, err
	}
	return completion(r)
}

// Reconcile looks at what became of the creation.
func (a adapter) Reconcile(ctx context.Context, scheduled engine.ScheduledAction) (durable.Reconciliation, error) {
	ambiguous := durable.Reconciliation{Outcome: durable.Ambiguous}
	v, err := decode(scheduled)
	if err != nil {
		return ambiguous, err
	}
	r, err := a.host.Look(ctx, v.Pins)
	if err != nil {
		return ambiguous, err
	}
	if r == nil {
		return durable.Reconciliation{Outcome: durable.NotDone}, nil
	}
	c, err := completion(*r)
	if err != nil {
		return ambiguous, err
	}
	return durable.Reconciliation{Outcome: durable.Done, Completion: c}, nil
}

func definition() (*engine.Definition[data], error) {
	// A status gives out the pins, so it must not share the paths with what is
	// saved: a later Request compares against them.
	clone := func(d data) data {
		d.Pins.Checkout = bytes.Clone(d.Pins.Checkout)
		d.Pins.Path = bytes.Clone(d.Pins.Path)
		return d
	}
	finished := func(refused bool) engine.Guard[data] {
		return func(_ data, e engine.Event) bool {
			v, err := result.Decode[Result](e)
			return err == nil && (v.Refused != "") == refused
		}
	}
	record := func(d *data, e engine.Event) ([]engine.Action, error) {
		v, err := result.Decode[Result](e)
		if err != nil {
			return nil, err
		}
		d.Refused = v.Refused
		return nil, nil
	}
	return engine.NewDefinition(clone, []engine.Transition[data]{
		{From: Approved, Event: eventRequested, To: Creating, Callback: func(d *data, e engine.Event) ([]engine.Action, error) {
			v, err := result.Decode[request](e)
			if err != nil {
				return nil, err
			}
			*d = data{Pins: v.Pins}
			encoded, err := json.Marshal(v)
			if err != nil {
				return nil, err
			}
			return []engine.Action{{Type: actionCreate, Data: encoded}}, nil
		}},
		{From: Creating, Event: eventFinished, Guard: finished(false), To: Created, Callback: record},
		{From: Creating, Event: eventFinished, Guard: finished(true), To: Failed, Callback: record},
	})
}

// Config describes the admission of one run.
type Config struct {
	Store *durable.Store

	// Instance identifies the run in the store.
	Instance string

	Host Host

	// Clock stamps events. Nil means [engine.SystemClock].
	Clock engine.Clock
}

// Status is a saved admission.
type Status struct {
	State engine.State
	// Pins is zero if nothing was saved.
	Pins    Pins
	Refused string // Why creating was refused, in state Failed.
}

// statusOf is the status of what was saved. An error means that a request was
// saved and cannot be read, which is not the same as none.
func statusOf(state engine.State, d data, events []engine.Event) (Status, error) {
	s := Status{State: state, Pins: d.Pins, Refused: d.Refused}
	saved := state != Approved
	for _, e := range events {
		if state != Approved || e.Type != eventRequested {
			continue
		}
		v, err := result.Decode[request](e)
		if err != nil {
			return s, err
		}
		s.Pins, saved = v.Pins, true
		break
	}
	if saved && s.Pins.RunID == "" {
		return s, errors.New("sdlc: the saved request names no run")
	}
	return s, nil
}

// Workflow is the open admission of a run. While it is open, no other can open
// it.
type Workflow struct {
	runner   *durable.Runner[data]
	instance string
	clock    engine.Clock

	// mu serializes Request.
	mu sync.Mutex
}

// Open opens the admission. It calls no host.
func Open(cfg Config) (*Workflow, error) {
	if cfg.Host == nil {
		return nil, errors.New("sdlc: nil host")
	}
	if cfg.Clock == nil {
		cfg.Clock = engine.SystemClock{}
	}
	def, err := definition()
	if err != nil {
		return nil, err
	}
	runner, err := durable.Open(durable.Config[data]{
		Store:      cfg.Store,
		Instance:   cfg.Instance,
		Version:    version,
		Definition: def,
		Initial:    Approved,
		Adapters:   map[string]durable.Adapter{actionCreate: adapter{host: cfg.Host}},
		Clock:      cfg.Clock,
	})
	if err != nil {
		return nil, err
	}
	if err := runner.Status().Err; err != nil {
		return nil, errors.Join(err, runner.Close())
	}
	return &Workflow{runner: runner, instance: cfg.Instance, clock: cfg.Clock}, nil
}

// Request saves p, if nothing was saved, and creates the worktree. What is saved
// already is taken up only if it equals p; it is never replaced. An error means
// that the outcome of the creation is not known.
func (w *Workflow) Request(ctx context.Context, p Pins) (Status, error) {
	if err := p.validate(); err != nil {
		return Status{}, err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	s, err := w.status()
	if err != nil {
		return s, fmt.Errorf("sdlc: the saved admission cannot be used, so nothing is done: %w", err)
	}
	if s.Pins.RunID != "" {
		if !s.Pins.Equal(p) {
			return s, errors.New("sdlc: the saved admission is not the requested one, so it is not taken up")
		}
	} else {
		encoded, err := json.Marshal(request{Pins: p})
		if err != nil {
			return s, err
		}
		if err := w.runner.Submit(ctx, engine.Event{ID: "admission:" + rand.Text(), Type: eventRequested, Source: "host",
			Target: w.instance, Timestamp: w.clock.Now(), Data: encoded}); err != nil {
			s, _ = w.status()
			return s, err
		}
	}
	err = w.drain(ctx)
	s, serr := w.status()
	return s, errors.Join(err, serr)
}

func (w *Workflow) drain(ctx context.Context) error {
	for {
		progressed, err := w.runner.Step(ctx)
		if err == nil && progressed {
			continue
		}
		if err == nil || ctx.Err() == nil {
			return err
		}
		// The result of an action that finished is handled all the same, which
		// calls no host.
		for s := w.runner.Status(); len(s.Actions) == 0 && len(s.Events) > 0; s = w.runner.Status() {
			if _, serr := w.runner.Step(context.WithoutCancel(ctx)); serr != nil {
				return serr
			}
		}
		return err
	}
}

func (w *Workflow) status() (Status, error) {
	s := w.runner.Status()
	return statusOf(s.State, s.Data, s.Events)
}

// Close waits for a step in progress and releases the instance.
func (w *Workflow) Close() error { return w.runner.Close() }

// Peek reads a saved admission without opening it, and whether there is one. It
// writes nothing.
func Peek(dir, instance string) (Status, bool, error) {
	saved, found, err := durable.Peek[data](dir, instance)
	if err != nil || !found {
		return Status{}, false, err
	}
	if saved.Version != version {
		return Status{}, false, fmt.Errorf("sdlc: instance %q was saved as %q, and this build reads %q", instance, saved.Version, version)
	}
	status, err := statusOf(saved.State, saved.Data, saved.Events)
	if err != nil {
		return Status{}, false, err
	}
	return status, status.Pins.RunID != "", nil
}
