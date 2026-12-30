package internal

// Validation is the durable validation of a committed candidate: its checks
// and then its independent review. The commit and the commands are saved before
// either is dispatched. The host does the work; this stage runs no command,
// calls no model and uses no Git.

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/rustyeddy/agency/engine"
	"github.com/rustyeddy/agency/engine/durable"
	"github.com/rustyeddy/agency/internal/reviewverdict"
)

// validationVersion names the definition. Change it if the states, the saved data or the
// meaning of the events change.
const validationVersion = "sdlc-validate/1"

// The states of a validation.
const (
	ValidationCommitted    engine.State = "committed"     // Nothing is saved.
	ValidationChecking     engine.State = "checking"      // The pins are saved.
	ValidationReviewing    engine.State = "reviewing"     // Every check passed.
	ValidationChecksFailed engine.State = "checks_failed" // A check failed; final.
	ValidationBlocked      engine.State = "blocked"       // The review has blocking findings; final.
	ValidationApproved     engine.State = "approved"      // The review approved; final.
)

const (
	validationEventRequested engine.EventType = "validation.requested"
	eventChecked             engine.EventType = "validation.checked"
	eventReviewed            engine.EventType = "validation.reviewed"

	actionCheck            = "sdlc.check-candidate"
	validationActionReview = "sdlc.review-candidate"
)

// ValidationCheck is one command to run.
type ValidationCheck struct {
	Argv    []string      `json:"argv"`
	Timeout time.Duration `json:"timeout_ns"`
}

// ValidationPins is what a validation is bound to.
type ValidationPins struct {
	RunID      string            `json:"run_id"`
	Attempt    string            `json:"attempt"`
	Round      int               `json:"round"`
	Repo       string            `json:"repo"`
	PlanDigest string            `json:"plan_digest"`
	Base       string            `json:"base"`      // The exact commit.
	Candidate  string            `json:"candidate"` // The exact commit.
	Branch     string            `json:"branch"`
	Path       []byte            `json:"path"`  // Of the worktree; need not be UTF-8.
	Token      string            `json:"token"` // Of the session.
	Checks     []ValidationCheck `json:"checks"`
	// Context is what else the host's review is to be given. It is opaque here,
	// and bytes so that saving does not alter it.
	Context []byte `json:"context"`
}

func (p ValidationPins) validate() error {
	texts := []string{p.RunID, p.Attempt, p.Repo, p.PlanDigest, p.Base, p.Candidate, p.Branch, p.Token}
	if slices.Contains(texts, "") || len(p.Path) == 0 {
		return errors.New("sdlc: the validation is not pinned: a field is empty")
	}
	if p.Round <= 0 {
		return errors.New("sdlc: the validation is not pinned: there is no round")
	}
	for _, c := range p.Checks {
		texts = append(texts, c.Argv...)
	}
	// Saving as JSON changes such text.
	if slices.ContainsFunc(texts, func(s string) bool { return !utf8.ValidString(s) }) {
		return errors.New("sdlc: the validation cannot be pinned: a field is not UTF-8")
	}
	return nil
}

// Equal reports whether every field of p and q is the same.
func (p ValidationPins) Equal(q ValidationPins) bool {
	return p.RunID == q.RunID && p.Attempt == q.Attempt && p.Round == q.Round && p.Repo == q.Repo &&
		p.PlanDigest == q.PlanDigest && p.Base == q.Base && p.Candidate == q.Candidate && p.Branch == q.Branch &&
		bytes.Equal(p.Path, q.Path) && p.Token == q.Token && bytes.Equal(p.Context, q.Context) &&
		slices.EqualFunc(p.Checks, q.Checks, func(a, b ValidationCheck) bool {
			return a.Timeout == b.Timeout && slices.Equal(a.Argv, b.Argv)
		})
}

func (p ValidationPins) clone() ValidationPins {
	p.Path, p.Context = bytes.Clone(p.Path), bytes.Clone(p.Context)
	p.Checks = slices.Clone(p.Checks)
	for i := range p.Checks {
		p.Checks[i].Argv = slices.Clone(p.Checks[i].Argv)
	}
	return p
}

// ValidationCheckRun is what one check did.
type ValidationCheckRun struct {
	Argv     []string `json:"argv"`
	ExitCode int      `json:"exit_code"`
	Commit   string   `json:"commit"`
	Error    string   `json:"error,omitempty"` // Empty means the check passed.
}

// ValidationCheckResult is what the checks did, in order.
type ValidationCheckResult struct {
	Checks []ValidationCheckRun `json:"checks"`
}

// ValidationReviewResult is what the review came to.
type ValidationReviewResult struct {
	Commit        string                  `json:"commit"` // The one reviewed.
	Verdict       string                  `json:"verdict"`
	VerdictCommit string                  `json:"verdict_commit"` // The one the verdict names.
	Findings      []reviewverdict.Finding `json:"findings"`
}

// ValidationHost does the work. An error means that the outcome is unknown.
type ValidationHost interface {
	// Check runs the pinned checks on the candidate. A failed check is a result.
	Check(context.Context, ValidationPins) (ValidationCheckResult, error)
	// Review has the candidate reviewed.
	Review(context.Context, ValidationPins) (ValidationReviewResult, error)
}

// validationRequest is the data of validationEventRequested, and of the actions.
type validationRequest struct {
	Pins ValidationPins `json:"pins"`
}

type validationData struct {
	Pins   ValidationPins          `json:"pins"`
	Check  *ValidationCheckResult  `json:"check,omitempty"`
	Review *ValidationReviewResult `json:"review,omitempty"`
}

type validationAdapter struct{ host ValidationHost }

var _ durable.Adapter = validationAdapter{}

// Execute has the host check or review, and saves what came of it.
func (a validationAdapter) Execute(ctx context.Context, scheduled engine.ScheduledAction) (durable.Completion, error) {
	var v validationRequest
	if err := json.Unmarshal(scheduled.Action.Data, &v); err != nil {
		return durable.Completion{}, fmt.Errorf("decode %s action: %w", scheduled.Action.Type, err)
	}
	switch scheduled.Action.Type {
	case actionCheck:
		r, err := a.host.Check(ctx, v.Pins)
		if err != nil {
			return durable.Completion{}, err
		}
		return newCompletion(eventChecked, string(eventChecked), r)
	case validationActionReview:
		r, err := a.host.Review(ctx, v.Pins)
		if err != nil {
			return durable.Completion{}, err
		}
		return newCompletion(eventReviewed, string(eventReviewed), r)
	}
	return durable.Completion{}, fmt.Errorf("unknown action %q", scheduled.Action.Type)
}

// Reconcile cannot tell what became of an unfinished check or model call, as
// there is no external evidence of either, so a started action is never run
// again.
func (validationAdapter) Reconcile(context.Context, engine.ScheduledAction) (durable.Reconciliation, error) {
	return durable.Reconciliation{Outcome: durable.Ambiguous}, nil
}

// ran reports whether the results are those of the first pinned checks, on the
// candidate.
func ran(p ValidationPins, r ValidationCheckResult) bool {
	if len(r.Checks) > len(p.Checks) {
		return false
	}
	for i, c := range r.Checks {
		if c.Commit != p.Candidate || !slices.Equal(c.Argv, p.Checks[i].Argv) {
			return false
		}
	}
	return true
}

func allPassed(d validationData, e engine.Event) bool {
	r, err := decodeEvent[ValidationCheckResult](e)
	return err == nil && ran(d.Pins, r) && len(r.Checks) == len(d.Pins.Checks) &&
		!slices.ContainsFunc(r.Checks, func(c ValidationCheckRun) bool { return c.Error != "" })
}

func lastFailed(d validationData, e engine.Event) bool {
	r, err := decodeEvent[ValidationCheckResult](e)
	return err == nil && len(r.Checks) > 0 && ran(d.Pins, r) &&
		slices.IndexFunc(r.Checks, func(c ValidationCheckRun) bool { return c.Error != "" }) == len(r.Checks)-1
}

// reviewed is the guard of a verdict about the candidate.
func reviewed(verdict string, blocking bool) engine.Guard[validationData] {
	return func(d validationData, e engine.Event) bool {
		r, err := decodeEvent[ValidationReviewResult](e)
		return err == nil && r.Commit == d.Pins.Candidate && r.VerdictCommit == d.Pins.Candidate &&
			r.Verdict == verdict &&
			slices.ContainsFunc(r.Findings, func(f reviewverdict.Finding) bool { return f.Blocking }) == blocking
	}
}

func validationSchedule(actionType string, p ValidationPins) ([]engine.Action, error) {
	encoded, err := json.Marshal(validationRequest{Pins: p})
	if err != nil {
		return nil, err
	}
	return []engine.Action{{Type: actionType, Data: encoded}}, nil
}

func validationDefinition() (*engine.Definition[validationData], error) {
	// A status gives out the data, so it must not share anything with what is
	// saved: a later Request compares against it.
	clone := func(d validationData) validationData {
		d.Pins = d.Pins.clone()
		if d.Check != nil {
			c := ValidationCheckResult{Checks: slices.Clone(d.Check.Checks)}
			for i := range c.Checks {
				c.Checks[i].Argv = slices.Clone(c.Checks[i].Argv)
			}
			d.Check = &c
		}
		if d.Review != nil {
			r := *d.Review
			r.Findings = slices.Clone(r.Findings)
			d.Review = &r
		}
		return d
	}
	checked := func(d *validationData, e engine.Event) error {
		r, err := decodeEvent[ValidationCheckResult](e)
		d.Check = &r
		return err
	}
	failed := func(d *validationData, e engine.Event) ([]engine.Action, error) {
		return nil, checked(d, e)
	}
	verdict := func(d *validationData, e engine.Event) ([]engine.Action, error) {
		r, err := decodeEvent[ValidationReviewResult](e)
		d.Review = &r
		return nil, err
	}
	return engine.NewDefinition(clone, []engine.Transition[validationData]{
		{From: ValidationCommitted, Event: validationEventRequested, To: ValidationChecking, Callback: func(d *validationData, e engine.Event) ([]engine.Action, error) {
			v, err := decodeEvent[validationRequest](e)
			if err != nil {
				return nil, err
			}
			*d = validationData{Pins: v.Pins}
			return validationSchedule(actionCheck, v.Pins)
		}},
		{From: ValidationChecking, Event: eventChecked, Guard: allPassed, To: ValidationReviewing, Callback: func(d *validationData, e engine.Event) ([]engine.Action, error) {
			if err := checked(d, e); err != nil {
				return nil, err
			}
			return validationSchedule(validationActionReview, d.Pins)
		}},
		{From: ValidationChecking, Event: eventChecked, Guard: lastFailed, To: ValidationChecksFailed, Callback: failed},
		{From: ValidationReviewing, Event: eventReviewed, Guard: reviewed(reviewverdict.Approve, false), To: ValidationApproved, Callback: verdict},
		{From: ValidationReviewing, Event: eventReviewed, Guard: reviewed(reviewverdict.Blocked, true), To: ValidationBlocked, Callback: verdict},
	})
}

// ValidationConfig describes one validation.
type ValidationConfig struct {
	Store *durable.Store

	// Instance identifies the validation in the store.
	Instance string

	Host ValidationHost

	// Clock stamps events. Nil means [engine.SystemClock].
	Clock engine.Clock
}

// ValidationStatus is a saved validation.
type ValidationStatus struct {
	State engine.State
	// Pins is zero if nothing was saved.
	Pins ValidationPins
	// Check and Review are the results that moved the state; nil if none did.
	Check  *ValidationCheckResult
	Review *ValidationReviewResult
}

// validationStatusOf is the status of what was saved. An error means that a request was
// saved and cannot be read, which is not the same as none.
func validationStatusOf(state engine.State, d validationData, events []engine.Event) (ValidationStatus, error) {
	s := ValidationStatus{State: state, Pins: d.Pins, Check: d.Check, Review: d.Review}
	saved := state != ValidationCommitted
	for _, e := range events {
		if state != ValidationCommitted || e.Type != validationEventRequested {
			continue
		}
		v, err := decodeEvent[validationRequest](e)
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

// Validation is an open validation. While it is open, no other can open it.
type Validation struct {
	runner   *durable.Runner[validationData]
	instance string
	clock    engine.Clock

	// mu serializes Request.
	mu sync.Mutex
}

// OpenValidation opens the validation. It calls no host.
func OpenValidation(cfg ValidationConfig) (*Validation, error) {
	if cfg.Host == nil {
		return nil, errors.New("sdlc: nil host")
	}
	if cfg.Clock == nil {
		cfg.Clock = engine.SystemClock{}
	}
	def, err := validationDefinition()
	if err != nil {
		return nil, err
	}
	a := validationAdapter{host: cfg.Host}
	runner, err := durable.Open(durable.Config[validationData]{
		Store:      cfg.Store,
		Instance:   cfg.Instance,
		Version:    validationVersion,
		Definition: def,
		Initial:    ValidationCommitted,
		Adapters:   map[string]durable.Adapter{actionCheck: a, validationActionReview: a},
		Clock:      cfg.Clock,
	})
	if err != nil {
		return nil, err
	}
	if err := runner.Status().Err; err != nil {
		return nil, errors.Join(err, runner.Close())
	}
	return &Validation{runner: runner, instance: cfg.Instance, clock: cfg.Clock}, nil
}

// Request saves p, if nothing was saved, and has the candidate checked and
// reviewed. What is saved already is taken up only if it equals p; it is never
// replaced. An error means that the outcome is not known.
func (w *Validation) Request(ctx context.Context, p ValidationPins) (ValidationStatus, error) {
	if err := p.validate(); err != nil {
		return ValidationStatus{}, err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	s, err := w.status()
	if err != nil {
		return s, fmt.Errorf("sdlc: the saved validation cannot be used, so nothing is done: %w", err)
	}
	if s.Pins.RunID != "" {
		if !s.Pins.Equal(p) {
			return s, errors.New("sdlc: the saved validation is not the requested one, so it is not taken up")
		}
	} else {
		encoded, err := json.Marshal(validationRequest{Pins: p})
		if err != nil {
			return s, err
		}
		if err := w.runner.Submit(ctx, engine.Event{ID: "validation:" + rand.Text(), Type: validationEventRequested, Source: "host",
			Target: w.instance, Timestamp: w.clock.Now(), Data: encoded}); err != nil {
			s, _ = w.status()
			return s, err
		}
	}
	err = w.drain(ctx)
	s, serr := w.status()
	return s, errors.Join(err, serr)
}

func (w *Validation) drain(ctx context.Context) error {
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

func (w *Validation) status() (ValidationStatus, error) {
	s := w.runner.Status()
	return validationStatusOf(s.State, s.Data, s.Events)
}

// Close waits for a step in progress and releases the instance.
func (w *Validation) Close() error { return w.runner.Close() }

// PeekValidation reads a saved validation without opening it, and whether there is one. It
// writes nothing.
func PeekValidation(dir, instance string) (ValidationStatus, bool, error) {
	saved, found, err := durable.Peek[validationData](dir, instance)
	if err != nil || !found {
		return ValidationStatus{}, false, err
	}
	if saved.Version != validationVersion {
		return ValidationStatus{}, false, fmt.Errorf("sdlc: instance %q was saved as %q, and this build reads %q", instance, saved.Version, validationVersion)
	}
	status, err := validationStatusOf(saved.State, saved.Data, saved.Events)
	if err != nil {
		return ValidationStatus{}, false, err
	}
	return status, status.Pins.RunID != "", nil
}
