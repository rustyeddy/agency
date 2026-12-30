// Package local is the durable local work of an approved merge or cleanup: the
// update of the checkout and the removal of worktrees and branches. The plan is
// saved before anything is done, and each step is an action of its own, so that
// a restart can tell what became of it. It writes nothing to GitHub. The host
// does the work.
package local

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"

	"github.com/rustyeddy/agency/engine"
	"github.com/rustyeddy/agency/engine/durable"
	"github.com/rustyeddy/agency/workflows/sdlc/internal/result"
)

// version names the definition. Change it if the states, the saved data or the
// meaning of the events change.
const version = "sdlc-local/1"

// The states of the local work.
const (
	Approved engine.State = "approved" // Nothing is saved.
	Running  engine.State = "running"  // The plan is saved.
)

const (
	eventRequested engine.EventType = "local.requested"
	eventStepped   engine.EventType = "local.stepped"
	eventRetry     engine.EventType = "local.retry"

	actionUpdate = "sdlc.update-checkout"
	actionRemove = "sdlc.remove-worktree"
	actionDelete = "sdlc.delete-branch"
)

// Item is what one session of a run has left, as approved. Paths are bytes, as
// they need not be valid UTF-8.
type Item struct {
	Path     []byte   `json:"path"`
	Branch   string   `json:"branch"`
	Worktree []byte   `json:"worktree"` // Empty if there is none to remove.
	Ignored  [][]byte `json:"ignored"`
	Commit   string   `json:"commit"` // Empty if there is no branch to delete.
	ID       string   `json:"id"`     // Tells the worktree from a replacement.
	Mark     string   `json:"mark"`   // As ID, left in git's directory of it.
}

// Pins is the local work as it was approved.
type Pins struct {
	Digest   string `json:"digest"` // Of the approved preview.
	RunID    string `json:"run_id"`
	Repo     string `json:"repo"`
	Checkout []byte `json:"checkout"` // Its canonical root.
	Pull     int    `json:"pull"`
	URL      string `json:"url"`
	Head     string `json:"head"`    // The merged head.
	Branch   string `json:"branch"`  // The default branch.
	Cleanup  string `json:"cleanup"` // The digest of the items.
	Items    []Item `json:"items"`
	// Update says that the checkout is to be fast-forwarded. Before is the commit
	// its default branch was at, or empty if it had none, and Tip that of GitHub's
	// default branch after the merge. On is the branch the checkout was on,
	// "HEAD" if it was detached, or empty if that was not saved. All three are of
	// the latest try.
	Update bool   `json:"update"`
	Before string `json:"before"`
	Tip    string `json:"tip"`
	On     string `json:"on,omitempty"`
}

func (p Pins) validate() error {
	for _, v := range []string{p.Digest, p.RunID, p.Repo, string(p.Checkout), p.URL, p.Head, p.Branch, p.Cleanup} {
		if v == "" {
			return errors.New("sdlc: the local work is not pinned: a field is empty")
		}
	}
	if p.Pull <= 0 {
		return errors.New("sdlc: the local work is not pinned: there is no pull request")
	}
	return nil
}

// Kind is what a step does.
type Kind string

// The kinds of step.
const (
	Update Kind = "update"
	Remove Kind = "remove"
	Delete Kind = "delete"
)

// Outcome is what became of a step. Empty means that it has not come to an end.
type Outcome string

// The outcomes of a step.
const (
	Done    Outcome = "done"
	Gone    Outcome = "gone"    // There was nothing left to do.
	Skipped Outcome = "skipped" // The checkout is on another branch.
	// Unchanged is an update that ran and had nothing to move.
	Unchanged Outcome = "unchanged"
	Failed    Outcome = "failed"
)

// Result is what a step came to.
type Result struct {
	Outcome Outcome `json:"outcome"`
	Detail  string  `json:"detail,omitempty"` // Why it failed.
}

// Step is one action of the plan.
type Step struct {
	Kind Kind `json:"kind"`
	Item int  `json:"item"` // Of Pins.Items; 0 for an update.
	Result
}

// Settled reports whether nothing is left to do of the step.
func (s Step) Settled() bool {
	return s.Outcome == Done || s.Outcome == Gone || s.Outcome == Skipped || s.Outcome == Unchanged
}

// Host does the steps. Pins holds no items.
type Host interface {
	// Do carries out the step, after it has checked that it is still as
	// approved. A known failure is a Result; an error means that what became of
	// it is unknown.
	Do(context.Context, Pins, Kind, Item) (Result, error)
	// Look reads what became of a step that was started. It writes nothing. A
	// result means that it is finished; nil, that what was approved is untouched
	// and safe to do; an error, that neither can be told.
	Look(context.Context, Pins, Kind, Item) (*Result, error)
	// Refs reads Pins.Before, Pins.Tip and Pins.On anew, before the update is
	// tried again.
	Refs(context.Context, Pins) (before, tip, on string, err error)
}

// work is the data of an action.
type work struct {
	Pins  Pins `json:"pins"`
	Item  Item `json:"item"`
	Index int  `json:"index"` // Of the step.
	Kind  Kind `json:"kind"`
}

// stepped is the data of eventStepped.
type stepped struct {
	Index  int    `json:"index"`
	Result Result `json:"result"`
}

// retry is the data of eventRetry. It is zero unless the update is tried again.
type retry struct {
	Before string `json:"before"`
	Tip    string `json:"tip"`
	On     string `json:"on,omitempty"`
}

// request is the data of eventRequested.
type request struct {
	Pins Pins `json:"pins"`
}

type data struct {
	Pins  Pins   `json:"pins"`
	Steps []Step `json:"steps"`
}

func actionOf(k Kind) string {
	switch k {
	case Update:
		return actionUpdate
	case Remove:
		return actionRemove
	}
	return actionDelete
}

// next schedules the first step that was not tried.
func next(d *data) ([]engine.Action, error) {
	i := slices.IndexFunc(d.Steps, func(s Step) bool { return s.Outcome == "" })
	if i < 0 {
		return nil, nil
	}
	s := d.Steps[i]
	w := work{Pins: d.Pins, Index: i, Kind: s.Kind}
	w.Pins.Items = nil
	if s.Kind != Update {
		w.Item = d.Pins.Items[s.Item]
	}
	encoded, err := json.Marshal(w)
	if err != nil {
		return nil, err
	}
	return []engine.Action{{Type: actionOf(s.Kind), Data: encoded}}, nil
}

// stepsOf lists the steps of the plan.
func stepsOf(p Pins) []Step {
	var steps []Step
	if p.Update {
		steps = append(steps, Step{Kind: Update})
	}
	for i, item := range p.Items {
		if len(item.Worktree) > 0 {
			steps = append(steps, Step{Kind: Remove, Item: i})
		}
		if item.Commit != "" {
			steps = append(steps, Step{Kind: Delete, Item: i})
		}
	}
	return steps
}

type adapter struct{ host Host }

var _ durable.Adapter = adapter{}

func decode(scheduled engine.ScheduledAction) (work, error) {
	var w work
	if err := json.Unmarshal(scheduled.Action.Data, &w); err != nil {
		return w, fmt.Errorf("decode %s action: %w", scheduled.Action.Type, err)
	}
	return w, nil
}

func completion(index int, r Result) (durable.Completion, error) {
	return result.Completion(eventStepped, string(eventStepped), stepped{Index: index, Result: r})
}

// Execute does the step.
func (a adapter) Execute(ctx context.Context, scheduled engine.ScheduledAction) (durable.Completion, error) {
	w, err := decode(scheduled)
	if err != nil {
		return durable.Completion{}, err
	}
	r, err := a.host.Do(ctx, w.Pins, w.Kind, w.Item)
	if err != nil {
		return durable.Completion{}, err
	}
	return completion(w.Index, r)
}

// Reconcile looks at what became of the step.
func (a adapter) Reconcile(ctx context.Context, scheduled engine.ScheduledAction) (durable.Reconciliation, error) {
	ambiguous := durable.Reconciliation{Outcome: durable.Ambiguous}
	w, err := decode(scheduled)
	if err != nil {
		return ambiguous, err
	}
	r, err := a.host.Look(ctx, w.Pins, w.Kind, w.Item)
	if err != nil {
		return ambiguous, err
	}
	if r == nil {
		return durable.Reconciliation{Outcome: durable.NotDone}, nil
	}
	c, err := completion(w.Index, *r)
	if err != nil {
		return ambiguous, err
	}
	return durable.Reconciliation{Outcome: durable.Done, Completion: c}, nil
}

func definition() (*engine.Definition[data], error) {
	clone := func(d data) data {
		// The pins are never changed; the steps are.
		d.Steps = slices.Clone(d.Steps)
		return d
	}
	return engine.NewDefinition(clone, []engine.Transition[data]{
		{From: Approved, Event: eventRequested, To: Running, Callback: func(d *data, e engine.Event) ([]engine.Action, error) {
			v, err := result.Decode[request](e)
			if err != nil {
				return nil, err
			}
			*d = data{Pins: v.Pins, Steps: stepsOf(v.Pins)}
			return next(d)
		}},
		{From: Running, Event: eventStepped, To: Running, Callback: func(d *data, e engine.Event) ([]engine.Action, error) {
			v, err := result.Decode[stepped](e)
			if err != nil {
				return nil, err
			}
			if v.Index < 0 || v.Index >= len(d.Steps) {
				return nil, fmt.Errorf("sdlc: there is no step %d", v.Index)
			}
			d.Steps[v.Index].Result = v.Result
			// A failed update does not keep the removals back; a failed removal
			// stops them.
			if v.Result.Outcome == Failed && d.Steps[v.Index].Kind != Update {
				return nil, nil
			}
			return next(d)
		}},
		{From: Running, Event: eventRetry, To: Running, Callback: func(d *data, e engine.Event) ([]engine.Action, error) {
			v, err := result.Decode[retry](e)
			if err != nil {
				return nil, err
			}
			if v != (retry{}) {
				d.Pins.Before, d.Pins.Tip, d.Pins.On = v.Before, v.Tip, v.On
			}
			for i := range d.Steps {
				if !d.Steps[i].Settled() {
					d.Steps[i].Result = Result{}
				}
			}
			return next(d)
		}},
	})
}

// Config describes the local work of one approval.
type Config struct {
	Store *durable.Store

	// Instance identifies the run and its approval in the store.
	Instance string

	Host Host

	// Clock stamps events. Nil means [engine.SystemClock].
	Clock engine.Clock
}

// Status is the saved local work.
type Status struct {
	// Pins is zero if nothing was saved.
	Pins  Pins
	Steps []Step
	// Active reports that something saved is still to be taken up.
	Active bool
}

// Settled reports whether nothing is left to do.
func (s Status) Settled() bool {
	return !s.Active && !slices.ContainsFunc(s.Steps, func(step Step) bool { return !step.Settled() })
}

func statusOf(state engine.State, d data, events []engine.Event, actions int) (Status, error) {
	s := Status{Pins: d.Pins, Steps: slices.Clone(d.Steps), Active: actions > 0 || len(events) > 0}
	for _, e := range events {
		if state != Approved || e.Type != eventRequested {
			continue
		}
		v, err := result.Decode[request](e)
		if err != nil {
			return s, err
		}
		s.Pins, s.Steps = v.Pins, stepsOf(v.Pins)
		break
	}
	return s, nil
}

// Workflow is the open local work of an approval. While it is open, no other can
// open it.
type Workflow struct {
	runner   *durable.Runner[data]
	instance string
	clock    engine.Clock
	host     Host

	// mu serializes Run and Request.
	mu sync.Mutex
}

// Open opens the local work. It calls no host.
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
	a := adapter{host: cfg.Host}
	runner, err := durable.Open(durable.Config[data]{
		Store:      cfg.Store,
		Instance:   cfg.Instance,
		Version:    version,
		Definition: def,
		Initial:    Approved,
		Adapters:   map[string]durable.Adapter{actionUpdate: a, actionRemove: a, actionDelete: a},
		Clock:      cfg.Clock,
	})
	if err != nil {
		return nil, err
	}
	if err := runner.Status().Err; err != nil {
		return nil, errors.Join(err, runner.Close())
	}
	return &Workflow{runner: runner, instance: cfg.Instance, clock: cfg.Clock, host: cfg.Host}, nil
}

// Request saves p, if nothing was saved, and does the steps. What is saved
// already is taken up, as by Run, only if it is of p's digest. An error means
// that the outcome of a step is not known.
func (w *Workflow) Request(ctx context.Context, p Pins) (Status, error) {
	if err := p.validate(); err != nil {
		return Status{}, err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if s := w.status(); s.Pins.Digest != "" {
		return w.run(ctx, p.Digest)
	}
	encoded, err := json.Marshal(request{Pins: p})
	if err != nil {
		return w.status(), err
	}
	if err := w.submit(ctx, eventRequested, encoded); err != nil {
		return w.status(), err
	}
	err = w.drain(ctx)
	return w.status(), err
}

// Run takes up the saved work of digest: a step that was started is reconciled,
// and once none is under way, those that failed or were not tried are tried
// again, unless a step failed in this call. What is settled is never done again.
func (w *Workflow) Run(ctx context.Context, digest string) (Status, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.run(ctx, digest)
}

func (w *Workflow) run(ctx context.Context, digest string) (Status, error) {
	s := w.status()
	if s.Pins.Digest != digest {
		return s, errors.New("sdlc: the saved local work is not the approved one, so it is not taken up")
	}
	if s.Active {
		if err := w.drain(ctx); err != nil {
			return w.status(), err
		}
		now := w.status()
		for i, step := range now.Steps {
			if step.Outcome == Failed && s.Steps[i].Outcome != Failed {
				return now, nil
			}
		}
		s = now
	}
	if s.Active || s.Settled() {
		return s, nil
	}
	var v retry
	if slices.ContainsFunc(s.Steps, func(step Step) bool { return step.Kind == Update && !step.Settled() }) {
		var err error
		if v.Before, v.Tip, v.On, err = w.host.Refs(ctx, s.Pins); err != nil {
			return s, err
		}
	}
	encoded, err := json.Marshal(v)
	if err != nil {
		return s, err
	}
	if err := w.submit(ctx, eventRetry, encoded); err != nil {
		return w.status(), err
	}
	err = w.drain(ctx)
	return w.status(), err
}

func (w *Workflow) submit(ctx context.Context, typ engine.EventType, encoded []byte) error {
	return w.runner.Submit(ctx, engine.Event{ID: "local:" + rand.Text(), Type: typ, Source: "host",
		Target: w.instance, Timestamp: w.clock.Now(), Data: encoded})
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

func (w *Workflow) status() Status {
	s := w.runner.Status()
	// A request event that cannot be read is not taken up; handling it pauses.
	status, _ := statusOf(s.State, s.Data, s.Events, len(s.Actions))
	return status
}

// Close waits for a step in progress and releases the instance.
func (w *Workflow) Close() error { return w.runner.Close() }

// Peek reads saved local work without opening it, and whether there is some. It
// writes nothing.
func Peek(dir, instance string) (Status, bool, error) {
	saved, found, err := durable.Peek[data](dir, instance)
	if err != nil || !found {
		return Status{}, false, err
	}
	if saved.Version != version {
		return Status{}, false, fmt.Errorf("sdlc: instance %q was saved as %q, and this build reads %q", instance, saved.Version, version)
	}
	status, err := statusOf(saved.State, saved.Data, saved.Events, len(saved.Actions))
	if err != nil {
		return Status{}, false, err
	}
	return status, status.Pins.Digest != "", nil
}
