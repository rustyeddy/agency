package internal

// The rounds stage is the durable loop of a run: coding, committing, validating the
// candidate and the bounded fix rounds. Every step is saved before it is
// dispatched. The host does the work; this stage runs no command, calls no
// model and uses no Git.

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sync"

	"github.com/rustyeddy/agency/engine"
	"github.com/rustyeddy/agency/engine/durable"
	"github.com/rustyeddy/agency/internal/reviewverdict"
	"github.com/rustyeddy/agency/internal/rounds"
)

const (
	eventSession   engine.EventType = "round.session"
	eventCoded     engine.EventType = "round.coded"
	eventCommitted engine.EventType = "round.committed"
	eventValidated engine.EventType = "round.validated"

	actionCode     = "sdlc.code-round"
	actionCommit   = "sdlc.commit-round"
	actionValidate = "sdlc.validate-round"
)

var kinds = map[string]string{actionCode: rounds.StepCode, actionCommit: rounds.StepCommit, actionValidate: rounds.StepValidate}

// session is the data of eventSession: a host takes up the run.
type session struct {
	Pins      rounds.Pins    `json:"pins"`
	Session   rounds.Session `json:"session"`
	Calls     int            `json:"calls"`
	CheckRuns int            `json:"check_runs,omitempty"`
}

// roundData is what is saved of the current round.
type roundData struct {
	Pins    rounds.Pins    `json:"pins"`
	Session rounds.Session `json:"session"`
	Round   int            `json:"round"`
	Parent  string         `json:"parent"`
	// Prior is the parent of the round before.
	Prior     string                  `json:"prior,omitempty"`
	Commit    string                  `json:"candidate"`
	Calls     int                     `json:"calls"`
	CheckRuns int                     `json:"check_runs,omitempty"`
	Feedback  *rounds.Feedback        `json:"feedback,omitempty"`
	Previous  []reviewverdict.Finding `json:"previous,omitempty"`
	Intent    *rounds.Intent          `json:"intent,omitempty"`
	Rerun     bool                    `json:"rerun,omitempty"` // Of the candidate's checks.
	// RerunUsed is set once checks were run again: that is done once in a run.
	RerunUsed   bool `json:"rerun_used,omitempty"`
	CheckFailed bool `json:"check_failed,omitempty"` // The round before ended so.
}

func (d roundData) step() rounds.Step {
	return rounds.Step{Pins: d.Pins, Session: d.Session, Round: d.Round, Parent: d.Parent, Calls: d.Calls, CheckRuns: d.CheckRuns,
		Feedback: d.Feedback, Previous: d.Previous, Intent: d.Intent, Commit: d.Commit, Rerun: d.Rerun}
}

func roundSchedule(actionType string, d roundData) ([]engine.Action, error) {
	encoded, err := json.Marshal(d.step())
	if err != nil {
		return nil, err
	}
	return []engine.Action{{Type: actionType, Data: encoded}}, nil
}

type roundAdapter struct{ host rounds.Host }

var _ durable.Adapter = roundAdapter{}

// Execute has the host do the step.
func (a roundAdapter) Execute(ctx context.Context, scheduled engine.ScheduledAction) (durable.Completion, error) {
	var step rounds.Step
	if err := json.Unmarshal(scheduled.Action.Data, &step); err != nil {
		return durable.Completion{}, fmt.Errorf("decode %s action: %w", scheduled.Action.Type, err)
	}
	switch scheduled.Action.Type {
	case actionCode:
		r, err := a.host.Code(ctx, step)
		if err != nil {
			return durable.Completion{}, err
		}
		return roundCompletion(eventCoded, r)
	case actionCommit:
		r, err := a.host.Commit(ctx, step)
		if err != nil {
			return durable.Completion{}, err
		}
		// Without a commit nothing is known: the intent is kept, to be reconciled.
		if r.Commit == "" {
			return durable.Completion{}, errors.New("the commit step came to no commit")
		}
		return roundCompletion(eventCommitted, r)
	case actionValidate:
		r, err := a.host.Validate(ctx, step)
		if err != nil {
			return durable.Completion{}, err
		}
		return roundCompletion(eventValidated, r)
	}
	return durable.Completion{}, fmt.Errorf("unknown action %q", scheduled.Action.Type)
}

func roundCompletion(event engine.EventType, payload any) (durable.Completion, error) {
	return newCompletion(event, string(event), payload)
}

// Reconcile asks the host what became of a started step.
func (a roundAdapter) Reconcile(ctx context.Context, scheduled engine.ScheduledAction) (durable.Reconciliation, error) {
	var none durable.Reconciliation // Ambiguous.
	var step rounds.Step
	if err := json.Unmarshal(scheduled.Action.Data, &step); err != nil {
		return none, fmt.Errorf("decode %s action: %w", scheduled.Action.Type, err)
	}
	var found any
	var event engine.EventType
	switch scheduled.Action.Type {
	case actionCode:
		r, err := a.host.ReconcileCode(ctx, step)
		if err != nil || r == nil {
			return none, err
		}
		found, event = *r, eventCoded
	case actionCommit:
		r, again, err := a.host.ReconcileCommit(ctx, step)
		switch {
		case err != nil:
			return none, err
		case r != nil:
			found, event = *r, eventCommitted
		case again:
			return durable.Reconciliation{Outcome: durable.NotDone}, nil
		default:
			return none, nil
		}
	case actionValidate:
		r, err := a.host.ReconcileValidate(ctx, step)
		if err != nil || r == nil {
			return none, err
		}
		found, event = *r, eventValidated
	default:
		return none, fmt.Errorf("unknown action %q", scheduled.Action.Type)
	}
	c, err := roundCompletion(event, found)
	if err != nil {
		return none, err
	}
	return durable.Reconciliation{Outcome: durable.Done, Completion: c}, nil
}

// What a result of a step comes to.
const (
	toHalt = iota
	toCommit
	toRerun
	toApprove
	toFix
	toBlock
)

func coded(d roundData, e engine.Event) (rounds.Coded, int) {
	r, err := decodeEvent[rounds.Coded](e)
	switch {
	case err != nil || r.Round != d.Round:
		return r, -1
	case r.Status == rounds.Changed && r.Intent != nil && r.Intent.Parent == d.Parent && r.Intent.Tree != "":
		return r, toCommit
	case r.Status == rounds.Unchanged && r.Rerunnable && d.Round > 1 && d.CheckFailed && !d.RerunUsed:
		return r, toRerun
	}
	return r, toHalt
}

// validated classifies a validation. A candidate is approved only if every
// pinned check passed on it and the verdict on it approves.
func validated(d roundData, e engine.Event) (rounds.Validated, int) {
	r, err := decodeEvent[rounds.Validated](e)
	if err != nil || r.Round != d.Round {
		return r, -1
	}
	if r.Status != rounds.Done || r.Commit != d.Commit || len(r.Checks) > len(d.Pins.Checks) {
		return r, toHalt
	}
	for i, c := range r.Checks {
		// A check without an error passed only with exit code 0.
		if c.Commit != d.Commit || !slices.Equal(c.Argv, d.Pins.Checks[i]) || c.Error != "" && i != len(r.Checks)-1 ||
			c.Error == "" && c.ExitCode != 0 {
			return r, toHalt
		}
	}
	fix := toFix
	if d.Round > d.Pins.MaxFixes {
		fix = toBlock
	}
	v := r.Verdict
	switch {
	case len(r.Checks) > 0 && r.Checks[len(r.Checks)-1].Error != "":
		return r, fix
	case len(r.Checks) != len(d.Pins.Checks) || v == nil || v.Commit != d.Commit:
		return r, toHalt
	case slices.ContainsFunc(v.Findings, func(f reviewverdict.Finding) bool { return f.Blocking }):
		return r, fix
	case v.Verdict == reviewverdict.Approve:
		return r, toApprove
	}
	return r, toHalt
}

// roundNext starts the fix round that follows r.
func roundNext(d *roundData, r rounds.Validated) {
	d.Feedback = &rounds.Feedback{}
	d.CheckFailed = len(r.Checks) > 0 && r.Checks[len(r.Checks)-1].Error != ""
	if d.CheckFailed {
		last := r.Checks[len(r.Checks)-1]
		d.Feedback.Check = &last
	} else {
		for _, f := range r.Verdict.Findings {
			if f.Blocking {
				d.Feedback.Findings = append(d.Feedback.Findings, f)
			}
		}
		d.Previous = r.Verdict.Findings
	}
	d.Round, d.Prior, d.Parent, d.Commit, d.Rerun, d.Intent = d.Round+1, d.Parent, d.Commit, "", false, nil
}

func roundDefinition() (*engine.Definition[roundData], error) {
	// A status gives out the data, so it must not share anything with what is
	// saved.
	clone := func(d roundData) roundData {
		var c roundData
		encoded, err := json.Marshal(d)
		if err == nil {
			err = json.Unmarshal(encoded, &c)
		}
		if err != nil {
			panic(err) // The data is plain.
		}
		return c
	}
	take := func(d *roundData, e engine.Event) (session, error) {
		s, err := decodeEvent[session](e)
		d.Session, d.Calls, d.CheckRuns = s.Session, s.Calls, s.CheckRuns
		// The one pin that a later session may raise.
		d.Pins.MaxFixes = s.Pins.MaxFixes
		return s, err
	}
	// again takes up the step that did not finish.
	again := func(actionType string) engine.Callback[roundData] {
		return func(d *roundData, e engine.Event) ([]engine.Action, error) {
			if _, err := take(d, e); err != nil {
				return nil, err
			}
			return roundSchedule(actionType, *d)
		}
	}
	has := func(want bool) engine.Guard[roundData] {
		return func(d roundData, _ engine.Event) bool { return (d.Commit != "") == want }
	}
	// allows is whether the session's limit allows a round after the current one.
	allows := func(d roundData, e engine.Event) bool {
		s, err := decodeEvent[session](e)
		return err == nil && s.Pins.MaxFixes >= d.Round
	}
	isCoded := func(class int) engine.Guard[roundData] {
		return func(d roundData, e engine.Event) bool { _, c := coded(d, e); return c == class }
	}
	isValidated := func(class int) engine.Guard[roundData] {
		return func(d roundData, e engine.Event) bool { _, c := validated(d, e); return c == class }
	}
	committed := func(d roundData, e engine.Event) (rounds.Committed, bool) {
		r, err := decodeEvent[rounds.Committed](e)
		return r, err == nil && r.Round == d.Round
	}
	isCommitted := func(failed bool) engine.Guard[roundData] {
		return func(d roundData, e engine.Event) bool {
			r, ok := committed(d, e)
			return ok && r.Commit != "" && r.Failed == failed
		}
	}
	keepCommit := func(d *roundData, e engine.Event) {
		r, _ := committed(*d, e)
		d.Commit, d.Intent = r.Commit, nil
	}
	halt := func(d *roundData, e engine.Event) ([]engine.Action, error) {
		switch e.Type {
		case eventCoded:
			r, _ := coded(*d, e)
			d.Calls = r.Calls
		case eventValidated:
			r, _ := validated(*d, e)
			d.Calls, d.CheckRuns = r.Calls, r.CheckRuns
		case eventCommitted:
			keepCommit(d, e)
		}
		return nil, nil
	}
	return engine.NewDefinition(clone, []engine.Transition[roundData]{
		{From: rounds.Idle, Event: eventSession, To: rounds.Coding, Callback: func(d *roundData, e engine.Event) ([]engine.Action, error) {
			s, err := take(d, e)
			if err != nil {
				return nil, err
			}
			d.Pins, d.Round, d.Parent = s.Pins, 1, s.Pins.Base
			return roundSchedule(actionCode, *d)
		}},
		{From: rounds.Halted, Event: eventSession, Guard: has(false), To: rounds.Coding, Callback: again(actionCode)},
		{From: rounds.Halted, Event: eventSession, Guard: has(true), To: rounds.Validating, Callback: again(actionValidate)},
		// With a raised limit, the host's recorded result of the candidate now
		// leads to a fix round.
		{From: rounds.Blocked, Event: eventSession, Guard: allows, To: rounds.Validating, Callback: again(actionValidate)},

		{From: rounds.Coding, Event: eventCoded, Guard: isCoded(toCommit), To: rounds.Committing, Callback: func(d *roundData, e engine.Event) ([]engine.Action, error) {
			r, _ := coded(*d, e)
			d.Calls, d.Intent = r.Calls, r.Intent
			return roundSchedule(actionCommit, *d)
		}},
		// The round that changed nothing is dropped, and the candidate of the one
		// before it is validated again.
		{From: rounds.Coding, Event: eventCoded, Guard: isCoded(toRerun), To: rounds.Validating, Callback: func(d *roundData, e engine.Event) ([]engine.Action, error) {
			r, _ := coded(*d, e)
			d.Calls, d.Round, d.Commit, d.Parent, d.Rerun, d.RerunUsed = r.Calls, d.Round-1, d.Parent, d.Prior, true, true
			return roundSchedule(actionValidate, *d)
		}},
		{From: rounds.Coding, Event: eventCoded, Guard: isCoded(toHalt), To: rounds.Halted, Callback: halt},

		{From: rounds.Committing, Event: eventCommitted, Guard: isCommitted(false), To: rounds.Validating, Callback: func(d *roundData, e engine.Event) ([]engine.Action, error) {
			keepCommit(d, e)
			return roundSchedule(actionValidate, *d)
		}},
		{From: rounds.Committing, Event: eventCommitted, Guard: isCommitted(true), To: rounds.Halted, Callback: halt},

		{From: rounds.Validating, Event: eventValidated, Guard: isValidated(toApprove), To: rounds.Approved, Callback: halt},
		{From: rounds.Validating, Event: eventValidated, Guard: isValidated(toFix), To: rounds.Coding, Callback: func(d *roundData, e engine.Event) ([]engine.Action, error) {
			r, _ := validated(*d, e)
			d.Calls, d.CheckRuns = r.Calls, r.CheckRuns
			roundNext(d, r)
			return roundSchedule(actionCode, *d)
		}},
		{From: rounds.Validating, Event: eventValidated, Guard: isValidated(toBlock), To: rounds.Blocked, Callback: halt},
		{From: rounds.Validating, Event: eventValidated, Guard: isValidated(toHalt), To: rounds.Halted, Callback: halt},
	})
}

// RoundsConfig describes the rounds of one run.
type RoundsConfig struct {
	Store *durable.Store

	// Instance identifies the run in the store.
	Instance string

	Host rounds.Host

	// Clock stamps events. Nil means [engine.SystemClock].
	Clock engine.Clock
}

// Rounds is the open rounds of a run. While it is open, no other can open
// them.
type Rounds struct {
	runner   *durable.Runner[roundData]
	instance string
	clock    engine.Clock

	mu sync.Mutex // Serializes Settle and Run.
}

// OpenRounds opens the rounds. It calls no host.
func OpenRounds(cfg RoundsConfig) (*Rounds, error) {
	if cfg.Host == nil {
		return nil, errors.New("sdlc: nil host")
	}
	if cfg.Clock == nil {
		cfg.Clock = engine.SystemClock{}
	}
	def, err := roundDefinition()
	if err != nil {
		return nil, err
	}
	a := roundAdapter{host: cfg.Host}
	runner, err := durable.Open(durable.Config[roundData]{
		Store:      cfg.Store,
		Instance:   cfg.Instance,
		Version:    rounds.Version,
		Definition: def,
		Initial:    rounds.Idle,
		Adapters:   map[string]durable.Adapter{actionCode: a, actionCommit: a, actionValidate: a},
		Clock:      cfg.Clock,
	})
	if err != nil {
		return nil, err
	}
	if err := runner.Status().Err; err != nil {
		return nil, errors.Join(err, runner.Close())
	}
	return &Rounds{runner: runner, instance: cfg.Instance, clock: cfg.Clock}, nil
}

// Settle finishes what was saved: a started step is first reconciled, and no
// session is taken up. Nothing is dispatched unless what is saved is pinned to
// p.
func (w *Rounds) Settle(ctx context.Context, p rounds.Pins) (rounds.Position, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := w.pinned(p); err != nil {
		return w.position(), err
	}
	err := drainWithCancellation(ctx, w.runner)
	return w.position(), err
}

// pinned fails if what is saved, processed or not, is pinned to other than p.
// Only MaxFixes may differ, and only by being higher in p.
func (w *Rounds) pinned(p rounds.Pins) error {
	status := w.runner.Status()
	saved := status.Data.Pins
	for _, e := range status.Events {
		if saved.RunID != "" || e.Type != eventSession {
			continue
		}
		s, err := decodeEvent[session](e)
		if err != nil {
			return err
		}
		saved = s.Pins
	}
	if saved.RunID != "" {
		limit := saved.MaxFixes
		saved.MaxFixes = p.MaxFixes
		if p.MaxFixes < limit || !reflect.DeepEqual(saved, p) {
			return errors.New("sdlc: the saved rounds are not those of this run, so they are not taken up")
		}
	}
	return nil
}

// Run finishes what was saved and then has the rounds go on in the session s,
// with calls model calls and checks runs of the checks recorded so far, until
// they are approved, blocked or halted. What is saved is taken up only if it is
// pinned to p. Rounds that are approved stay so, as do blocked ones unless
// p.MaxFixes allows another round: no session is taken up. An error means that
// the outcome of a step is not known.
func (w *Rounds) Run(ctx context.Context, p rounds.Pins, s rounds.Session, calls, checks int) (rounds.Position, error) {
	if p.RunID == "" || p.Repo == "" || p.PlanDigest == "" || p.Base == "" || len(p.Checks) == 0 || p.MaxFixes < 0 ||
		len(s.Path) == 0 || s.Branch == "" || s.Token == "" {
		return rounds.Position{}, errors.New("sdlc: the rounds are not pinned: a field is empty")
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := w.pinned(p); err != nil {
		return w.position(), err
	}
	if err := drainWithCancellation(ctx, w.runner); err != nil {
		return w.position(), err
	}
	if now := w.runner.Status(); now.State == rounds.Approved || now.State == rounds.Blocked && p.MaxFixes < now.Data.Round {
		return w.position(), nil
	}
	encoded, err := json.Marshal(session{Pins: p, Session: s, Calls: calls, CheckRuns: checks})
	if err != nil {
		return w.position(), err
	}
	if err := w.runner.Submit(ctx, engine.Event{ID: "session:" + rand.Text(), Type: eventSession, Source: "host",
		Target: w.instance, Timestamp: w.clock.Now(), Data: encoded}); err != nil {
		return w.position(), err
	}
	err = drainWithCancellation(ctx, w.runner)
	return w.position(), err
}

func (w *Rounds) position() rounds.Position {
	s := w.runner.Status()
	return position(s.State, s.Data, s.Events, s.Actions)
}

func position(state engine.State, d roundData, events []engine.Event, actions []durable.PendingAction) rounds.Position {
	p := rounds.Position{Found: state != rounds.Idle || len(events) > 0, State: string(state), Round: d.Round, Commit: d.Commit}
	if len(actions) > 0 && actions[0].Started {
		var step rounds.Step
		if json.Unmarshal(actions[0].Action.Data, &step) == nil {
			p.Uncertain, p.Kind = &step, kinds[actions[0].Action.Type]
		}
	}
	return p
}

// Close waits for a step in progress and releases the instance.
func (w *Rounds) Close() error { return w.runner.Close() }

// PeekRounds reads the saved rounds of a run without opening them. It writes nothing.
func PeekRounds(dir, instance string) (rounds.Position, error) {
	saved, found, err := durable.Peek[roundData](dir, instance)
	if err != nil || !found {
		return rounds.Position{}, err
	}
	if saved.Version != rounds.Version {
		return rounds.Position{}, fmt.Errorf("sdlc: instance %q was saved as %q, and this build reads %q", instance, saved.Version, rounds.Version)
	}
	return position(saved.State, saved.Data, saved.Events, saved.Actions), nil
}
