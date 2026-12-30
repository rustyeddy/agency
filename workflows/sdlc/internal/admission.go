package internal

// Admission is the durable admission of an approved plan: what a run is
// pinned to is saved before its worktree is created, so that a restart can tell
// what became of the creation. It writes nothing to GitHub. The host does the
// work.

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
)

// admissionVersion names the definition. Change it if the states, the saved data or the
// meaning of the events change.
const admissionVersion = "sdlc-admission/1"

// The states of an admission.
const (
	AdmissionApproved engine.State = "approved" // Nothing is saved.
	AdmissionCreating engine.State = "creating" // The pins are saved.
	AdmissionCreated  engine.State = "created"  // The worktree was created.
	AdmissionFailed   engine.State = "failed"   // Creating was refused; final.
)

const (
	admissionEventRequested engine.EventType = "admission.requested"
	admissionEventFinished  engine.EventType = "admission.finished"

	admissionActionCreate = "sdlc.create-worktree"
)

// AdmissionPins is what an admitted run is bound to. Paths are bytes, as they need not be
// valid UTF-8.
type AdmissionPins struct {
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

func (p AdmissionPins) validate() error {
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
func (p AdmissionPins) Equal(q AdmissionPins) bool {
	return p.RunID == q.RunID && p.Repo == q.Repo && p.Issue == q.Issue && p.PlanDigest == q.PlanDigest &&
		p.Approver == q.Approver && p.Base == q.Base && bytes.Equal(p.Checkout, q.Checkout) &&
		p.Branch == q.Branch && bytes.Equal(p.Path, q.Path) && p.Token == q.Token
}

// AdmissionResult is what creating came to.
type AdmissionResult struct {
	// Refused says why nothing was written; empty means that the worktree was
	// created.
	Refused string `json:"refused,omitempty"`
}

// AdmissionHost creates the worktree.
type AdmissionHost interface {
	// Create creates it, after it has checked the pins. An error means that the
	// outcome is unknown; a Result with Refused, that nothing was written.
	Create(context.Context, AdmissionPins) (AdmissionResult, error)
	// Look reads what became of a creation that was started. It writes nothing.
	// A result means that the worktree is fully created and owned; nil, that
	// nothing of the branch or the worktree exists, so creating is safe; an
	// error, that neither can be told.
	Look(context.Context, AdmissionPins) (*AdmissionResult, error)
}

// admissionRequest is the data of admissionEventRequested, and of the action.
type admissionRequest struct {
	Pins AdmissionPins `json:"pins"`
}

type admissionData struct {
	Pins    AdmissionPins `json:"pins"`
	Refused string        `json:"refused,omitempty"`
}

type admissionAdapter struct{ host AdmissionHost }

var _ durable.Adapter = admissionAdapter{}

func admissionDecode(scheduled engine.ScheduledAction) (admissionRequest, error) {
	var v admissionRequest
	if err := json.Unmarshal(scheduled.Action.Data, &v); err != nil {
		return v, fmt.Errorf("decode %s action: %w", scheduled.Action.Type, err)
	}
	return v, nil
}

func admissionCompletion(r AdmissionResult) (durable.Completion, error) {
	return newCompletion(admissionEventFinished, string(admissionEventFinished), r)
}

// Execute creates the worktree.
func (a admissionAdapter) Execute(ctx context.Context, scheduled engine.ScheduledAction) (durable.Completion, error) {
	v, err := admissionDecode(scheduled)
	if err != nil {
		return durable.Completion{}, err
	}
	r, err := a.host.Create(ctx, v.Pins)
	if err != nil {
		return durable.Completion{}, err
	}
	return admissionCompletion(r)
}

// Reconcile looks at what became of the creation.
func (a admissionAdapter) Reconcile(ctx context.Context, scheduled engine.ScheduledAction) (durable.Reconciliation, error) {
	ambiguous := durable.Reconciliation{Outcome: durable.Ambiguous}
	v, err := admissionDecode(scheduled)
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
	c, err := admissionCompletion(*r)
	if err != nil {
		return ambiguous, err
	}
	return durable.Reconciliation{Outcome: durable.Done, Completion: c}, nil
}

func admissionDefinition() (*engine.Definition[admissionData], error) {
	// A status gives out the pins, so it must not share the paths with what is
	// saved: a later Request compares against them.
	clone := func(d admissionData) admissionData {
		d.Pins.Checkout = bytes.Clone(d.Pins.Checkout)
		d.Pins.Path = bytes.Clone(d.Pins.Path)
		return d
	}
	finished := func(refused bool) engine.Guard[admissionData] {
		return func(_ admissionData, e engine.Event) bool {
			v, err := decodeEvent[AdmissionResult](e)
			return err == nil && (v.Refused != "") == refused
		}
	}
	record := func(d *admissionData, e engine.Event) ([]engine.Action, error) {
		v, err := decodeEvent[AdmissionResult](e)
		if err != nil {
			return nil, err
		}
		d.Refused = v.Refused
		return nil, nil
	}
	return engine.NewDefinition(clone, []engine.Transition[admissionData]{
		{From: AdmissionApproved, Event: admissionEventRequested, To: AdmissionCreating, Callback: func(d *admissionData, e engine.Event) ([]engine.Action, error) {
			v, err := decodeEvent[admissionRequest](e)
			if err != nil {
				return nil, err
			}
			*d = admissionData{Pins: v.Pins}
			encoded, err := json.Marshal(v)
			if err != nil {
				return nil, err
			}
			return []engine.Action{{Type: admissionActionCreate, Data: encoded}}, nil
		}},
		{From: AdmissionCreating, Event: admissionEventFinished, Guard: finished(false), To: AdmissionCreated, Callback: record},
		{From: AdmissionCreating, Event: admissionEventFinished, Guard: finished(true), To: AdmissionFailed, Callback: record},
	})
}

// AdmissionConfig describes the admission of one run.
type AdmissionConfig struct {
	Store *durable.Store

	// Instance identifies the run in the store.
	Instance string

	Host AdmissionHost

	// Clock stamps events. Nil means [engine.SystemClock].
	Clock engine.Clock
}

// AdmissionStatus is a saved admission.
type AdmissionStatus struct {
	State engine.State
	// Pins is zero if nothing was saved.
	Pins    AdmissionPins
	Refused string // Why creating was refused, in state Failed.
}

// admissionStatusOf is the status of what was saved. An error means that a request was
// saved and cannot be read, which is not the same as none.
func admissionStatusOf(state engine.State, d admissionData, events []engine.Event) (AdmissionStatus, error) {
	s := AdmissionStatus{State: state, Pins: d.Pins, Refused: d.Refused}
	saved := state != AdmissionApproved
	for _, e := range events {
		if state != AdmissionApproved || e.Type != admissionEventRequested {
			continue
		}
		v, err := decodeEvent[admissionRequest](e)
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

// Admission is the open admission of a run. While it is open, no other can open
// it.
type Admission struct {
	runner   *durable.Runner[admissionData]
	instance string
	clock    engine.Clock

	// mu serializes Request.
	mu sync.Mutex
}

// OpenAdmission opens the admission. It calls no host.
func OpenAdmission(cfg AdmissionConfig) (*Admission, error) {
	if cfg.Host == nil {
		return nil, errors.New("sdlc: nil host")
	}
	if cfg.Clock == nil {
		cfg.Clock = engine.SystemClock{}
	}
	def, err := admissionDefinition()
	if err != nil {
		return nil, err
	}
	runner, err := durable.Open(durable.Config[admissionData]{
		Store:      cfg.Store,
		Instance:   cfg.Instance,
		Version:    admissionVersion,
		Definition: def,
		Initial:    AdmissionApproved,
		Adapters:   map[string]durable.Adapter{admissionActionCreate: admissionAdapter{host: cfg.Host}},
		Clock:      cfg.Clock,
	})
	if err != nil {
		return nil, err
	}
	if err := runner.Status().Err; err != nil {
		return nil, errors.Join(err, runner.Close())
	}
	return &Admission{runner: runner, instance: cfg.Instance, clock: cfg.Clock}, nil
}

// Request saves p, if nothing was saved, and creates the worktree. What is saved
// already is taken up only if it equals p; it is never replaced. An error means
// that the outcome of the creation is not known.
func (w *Admission) Request(ctx context.Context, p AdmissionPins) (AdmissionStatus, error) {
	if err := p.validate(); err != nil {
		return AdmissionStatus{}, err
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
		encoded, err := json.Marshal(admissionRequest{Pins: p})
		if err != nil {
			return s, err
		}
		if err := w.runner.Submit(ctx, engine.Event{ID: "admission:" + rand.Text(), Type: admissionEventRequested, Source: "host",
			Target: w.instance, Timestamp: w.clock.Now(), Data: encoded}); err != nil {
			s, _ = w.status()
			return s, err
		}
	}
	err = w.drain(ctx)
	s, serr := w.status()
	return s, errors.Join(err, serr)
}

func (w *Admission) drain(ctx context.Context) error {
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

func (w *Admission) status() (AdmissionStatus, error) {
	s := w.runner.Status()
	return admissionStatusOf(s.State, s.Data, s.Events)
}

// Close waits for a step in progress and releases the instance.
func (w *Admission) Close() error { return w.runner.Close() }

// PeekAdmission reads a saved admission without opening it, and whether there is one. It
// writes nothing.
func PeekAdmission(dir, instance string) (AdmissionStatus, bool, error) {
	saved, found, err := durable.Peek[admissionData](dir, instance)
	if err != nil || !found {
		return AdmissionStatus{}, false, err
	}
	if saved.Version != admissionVersion {
		return AdmissionStatus{}, false, fmt.Errorf("sdlc: instance %q was saved as %q, and this build reads %q", instance, saved.Version, admissionVersion)
	}
	status, err := admissionStatusOf(saved.State, saved.Data, saved.Events)
	if err != nil {
		return AdmissionStatus{}, false, err
	}
	return status, status.Pins.RunID != "", nil
}
