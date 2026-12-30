package internal

// Local work is the durable local work of an approved merge or cleanup: the
// update of the checkout and the removal of worktrees and branches. The plan is
// saved before anything is done, and each step is an action of its own, so that
// a restart can tell what became of it. It writes nothing to GitHub. The host
// does the work.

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
)

// localVersion names the definition. Change it if the states, the saved data or the
// meaning of the events change.
const localVersion = "sdlc-local/1"

// The states of the local work.
const (
	LocalApproved engine.State = "approved" // Nothing is saved.
	LocalRunning  engine.State = "running"  // The plan is saved.
)

const (
	localEventRequested engine.EventType = "local.requested"
	eventStepped        engine.EventType = "local.stepped"
	eventRetry          engine.EventType = "local.retry"

	actionUpdate = "sdlc.update-checkout"
	actionRemove = "sdlc.remove-worktree"
	actionDelete = "sdlc.delete-branch"
)

// LocalItem is what one session of a run has left, as approved. Paths are bytes, as
// they need not be valid UTF-8.
type LocalItem struct {
	Path     []byte   `json:"path"`
	Branch   string   `json:"branch"`
	Worktree []byte   `json:"worktree"` // Empty if there is none to remove.
	Ignored  [][]byte `json:"ignored"`
	Commit   string   `json:"commit"` // Empty if there is no branch to delete.
	ID       string   `json:"id"`     // Tells the worktree from a replacement.
	Mark     string   `json:"mark"`   // As ID, left in git's directory of it.
}

// LocalPins is the local work as it was approved.
type LocalPins struct {
	Digest   string      `json:"digest"` // Of the approved preview.
	RunID    string      `json:"run_id"`
	Repo     string      `json:"repo"`
	Checkout []byte      `json:"checkout"` // Its canonical root.
	Pull     int         `json:"pull"`
	URL      string      `json:"url"`
	Head     string      `json:"head"`    // The merged head.
	Branch   string      `json:"branch"`  // The default branch.
	Cleanup  string      `json:"cleanup"` // The digest of the items.
	Items    []LocalItem `json:"items"`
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

func (p LocalPins) validate() error {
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

// LocalKind is what a step does.
type LocalKind string

// The kinds of step.
const (
	LocalUpdate LocalKind = "update"
	LocalRemove LocalKind = "remove"
	LocalDelete LocalKind = "delete"
)

// LocalOutcome is what became of a step. Empty means that it has not come to an end.
type LocalOutcome string

// The outcomes of a step.
const (
	LocalDone    LocalOutcome = "done"
	LocalGone    LocalOutcome = "gone"    // There was nothing left to do.
	LocalSkipped LocalOutcome = "skipped" // The checkout is on another branch.
	// Unchanged is an update that ran and had nothing to move.
	LocalUnchanged LocalOutcome = "unchanged"
	LocalFailed    LocalOutcome = "failed"
)

// LocalResult is what a step came to.
type LocalResult struct {
	Outcome LocalOutcome `json:"outcome"`
	Detail  string       `json:"detail,omitempty"` // Why it failed.
}

// Result is an alias of LocalResult. It preserves the name of the field that
// LocalStep embeds, Result, which is part of its API.
type Result = LocalResult

// LocalStep is one action of the plan.
type LocalStep struct {
	Kind LocalKind `json:"kind"`
	Item int       `json:"item"` // Of LocalPins.Items; 0 for an update.
	Result
}

// Settled reports whether nothing is left to do of the step.
func (s LocalStep) Settled() bool {
	return s.Outcome == LocalDone || s.Outcome == LocalGone || s.Outcome == LocalSkipped || s.Outcome == LocalUnchanged
}

// LocalHost does the steps. LocalPins holds no items.
type LocalHost interface {
	// Do carries out the step, after it has checked that it is still as
	// approved. A known failure is a Result; an error means that what became of
	// it is unknown.
	Do(context.Context, LocalPins, LocalKind, LocalItem) (LocalResult, error)
	// Look reads what became of a step that was started. It writes nothing. A
	// result means that it is finished; nil, that what was approved is untouched
	// and safe to do; an error, that neither can be told.
	Look(context.Context, LocalPins, LocalKind, LocalItem) (*LocalResult, error)
	// Refs reads LocalPins.Before, LocalPins.Tip and LocalPins.On anew, before the update is
	// tried again.
	Refs(context.Context, LocalPins) (before, tip, on string, err error)
}

// work is the data of an action.
type work struct {
	Pins  LocalPins `json:"pins"`
	Item  LocalItem `json:"item"`
	Index int       `json:"index"` // Of the step.
	Kind  LocalKind `json:"kind"`
}

// stepped is the data of eventStepped.
type stepped struct {
	Index  int         `json:"index"`
	Result LocalResult `json:"result"`
}

// retry is the data of eventRetry. It is zero unless the update is tried again.
type retry struct {
	Before string `json:"before"`
	Tip    string `json:"tip"`
	On     string `json:"on,omitempty"`
}

// localRequest is the data of localEventRequested.
type localRequest struct {
	Pins LocalPins `json:"pins"`
}

type localData struct {
	Pins  LocalPins   `json:"pins"`
	Steps []LocalStep `json:"steps"`
}

func actionOf(k LocalKind) string {
	switch k {
	case LocalUpdate:
		return actionUpdate
	case LocalRemove:
		return actionRemove
	}
	return actionDelete
}

// localNext schedules the first step that was not tried.
func localNext(d *localData) ([]engine.Action, error) {
	i := slices.IndexFunc(d.Steps, func(s LocalStep) bool { return s.Outcome == "" })
	if i < 0 {
		return nil, nil
	}
	s := d.Steps[i]
	w := work{Pins: d.Pins, Index: i, Kind: s.Kind}
	w.Pins.Items = nil
	if s.Kind != LocalUpdate {
		w.Item = d.Pins.Items[s.Item]
	}
	encoded, err := json.Marshal(w)
	if err != nil {
		return nil, err
	}
	return []engine.Action{{Type: actionOf(s.Kind), Data: encoded}}, nil
}

// stepsOf lists the steps of the plan.
func stepsOf(p LocalPins) []LocalStep {
	var steps []LocalStep
	if p.Update {
		steps = append(steps, LocalStep{Kind: LocalUpdate})
	}
	for i, item := range p.Items {
		if len(item.Worktree) > 0 {
			steps = append(steps, LocalStep{Kind: LocalRemove, Item: i})
		}
		if item.Commit != "" {
			steps = append(steps, LocalStep{Kind: LocalDelete, Item: i})
		}
	}
	return steps
}

type localAdapter struct{ host LocalHost }

var _ durable.Adapter = localAdapter{}

func localDecode(scheduled engine.ScheduledAction) (work, error) {
	var w work
	if err := json.Unmarshal(scheduled.Action.Data, &w); err != nil {
		return w, fmt.Errorf("decode %s action: %w", scheduled.Action.Type, err)
	}
	return w, nil
}

func localCompletion(index int, r LocalResult) (durable.Completion, error) {
	return newCompletion(eventStepped, string(eventStepped), stepped{Index: index, Result: r})
}

// Execute does the step.
func (a localAdapter) Execute(ctx context.Context, scheduled engine.ScheduledAction) (durable.Completion, error) {
	w, err := localDecode(scheduled)
	if err != nil {
		return durable.Completion{}, err
	}
	r, err := a.host.Do(ctx, w.Pins, w.Kind, w.Item)
	if err != nil {
		return durable.Completion{}, err
	}
	return localCompletion(w.Index, r)
}

// Reconcile looks at what became of the step.
func (a localAdapter) Reconcile(ctx context.Context, scheduled engine.ScheduledAction) (durable.Reconciliation, error) {
	ambiguous := durable.Reconciliation{Outcome: durable.Ambiguous}
	w, err := localDecode(scheduled)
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
	c, err := localCompletion(w.Index, *r)
	if err != nil {
		return ambiguous, err
	}
	return durable.Reconciliation{Outcome: durable.Done, Completion: c}, nil
}

func localDefinition() (*engine.Definition[localData], error) {
	clone := func(d localData) localData {
		// The pins are never changed; the steps are.
		d.Steps = slices.Clone(d.Steps)
		return d
	}
	return engine.NewDefinition(clone, []engine.Transition[localData]{
		{From: LocalApproved, Event: localEventRequested, To: LocalRunning, Callback: func(d *localData, e engine.Event) ([]engine.Action, error) {
			v, err := decodeEvent[localRequest](e)
			if err != nil {
				return nil, err
			}
			*d = localData{Pins: v.Pins, Steps: stepsOf(v.Pins)}
			return localNext(d)
		}},
		{From: LocalRunning, Event: eventStepped, To: LocalRunning, Callback: func(d *localData, e engine.Event) ([]engine.Action, error) {
			v, err := decodeEvent[stepped](e)
			if err != nil {
				return nil, err
			}
			if v.Index < 0 || v.Index >= len(d.Steps) {
				return nil, fmt.Errorf("sdlc: there is no step %d", v.Index)
			}
			d.Steps[v.Index].Result = v.Result
			// A failed update does not keep the removals back; a failed removal
			// stops them.
			if v.Result.Outcome == LocalFailed && d.Steps[v.Index].Kind != LocalUpdate {
				return nil, nil
			}
			return localNext(d)
		}},
		{From: LocalRunning, Event: eventRetry, To: LocalRunning, Callback: func(d *localData, e engine.Event) ([]engine.Action, error) {
			v, err := decodeEvent[retry](e)
			if err != nil {
				return nil, err
			}
			if v != (retry{}) {
				d.Pins.Before, d.Pins.Tip, d.Pins.On = v.Before, v.Tip, v.On
			}
			for i := range d.Steps {
				if !d.Steps[i].Settled() {
					d.Steps[i].Result = LocalResult{}
				}
			}
			return localNext(d)
		}},
	})
}

// LocalConfig describes the local work of one approval.
type LocalConfig struct {
	Store *durable.Store

	// Instance identifies the run and its approval in the store.
	Instance string

	Host LocalHost

	// Clock stamps events. Nil means [engine.SystemClock].
	Clock engine.Clock
}

// LocalStatus is the saved local work.
type LocalStatus struct {
	// Pins is zero if nothing was saved.
	Pins  LocalPins
	Steps []LocalStep
	// Active reports that something saved is still to be taken up.
	Active bool
}

// Settled reports whether nothing is left to do.
func (s LocalStatus) Settled() bool {
	return !s.Active && !slices.ContainsFunc(s.Steps, func(step LocalStep) bool { return !step.Settled() })
}

func localStatusOf(state engine.State, d localData, events []engine.Event, actions int) (LocalStatus, error) {
	s := LocalStatus{Pins: d.Pins, Steps: slices.Clone(d.Steps), Active: actions > 0 || len(events) > 0}
	for _, e := range events {
		if state != LocalApproved || e.Type != localEventRequested {
			continue
		}
		v, err := decodeEvent[localRequest](e)
		if err != nil {
			return s, err
		}
		s.Pins, s.Steps = v.Pins, stepsOf(v.Pins)
		break
	}
	return s, nil
}

// Local is the open local work of an approval. While it is open, no other can
// open it.
type Local struct {
	runner   *durable.Runner[localData]
	instance string
	clock    engine.Clock
	host     LocalHost

	// mu serializes Run and Request.
	mu sync.Mutex
}

// OpenLocal opens the local work. It calls no host.
func OpenLocal(cfg LocalConfig) (*Local, error) {
	if cfg.Host == nil {
		return nil, errors.New("sdlc: nil host")
	}
	if cfg.Clock == nil {
		cfg.Clock = engine.SystemClock{}
	}
	def, err := localDefinition()
	if err != nil {
		return nil, err
	}
	a := localAdapter{host: cfg.Host}
	runner, err := durable.Open(durable.Config[localData]{
		Store:      cfg.Store,
		Instance:   cfg.Instance,
		Version:    localVersion,
		Definition: def,
		Initial:    LocalApproved,
		Adapters:   map[string]durable.Adapter{actionUpdate: a, actionRemove: a, actionDelete: a},
		Clock:      cfg.Clock,
	})
	if err != nil {
		return nil, err
	}
	if err := runner.Status().Err; err != nil {
		return nil, errors.Join(err, runner.Close())
	}
	return &Local{runner: runner, instance: cfg.Instance, clock: cfg.Clock, host: cfg.Host}, nil
}

// Request saves p, if nothing was saved, and does the steps. What is saved
// already is taken up, as by Run, only if it is of p's digest. An error means
// that the outcome of a step is not known.
func (w *Local) Request(ctx context.Context, p LocalPins) (LocalStatus, error) {
	if err := p.validate(); err != nil {
		return LocalStatus{}, err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if s := w.status(); s.Pins.Digest != "" {
		return w.run(ctx, p.Digest)
	}
	encoded, err := json.Marshal(localRequest{Pins: p})
	if err != nil {
		return w.status(), err
	}
	if err := w.submit(ctx, localEventRequested, encoded); err != nil {
		return w.status(), err
	}
	err = w.drain(ctx)
	return w.status(), err
}

// Run takes up the saved work of digest: a step that was started is reconciled,
// and once none is under way, those that failed or were not tried are tried
// again, unless a step failed in this call. What is settled is never done again.
func (w *Local) Run(ctx context.Context, digest string) (LocalStatus, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.run(ctx, digest)
}

func (w *Local) run(ctx context.Context, digest string) (LocalStatus, error) {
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
			if step.Outcome == LocalFailed && s.Steps[i].Outcome != LocalFailed {
				return now, nil
			}
		}
		s = now
	}
	if s.Active || s.Settled() {
		return s, nil
	}
	var v retry
	if slices.ContainsFunc(s.Steps, func(step LocalStep) bool { return step.Kind == LocalUpdate && !step.Settled() }) {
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

func (w *Local) submit(ctx context.Context, typ engine.EventType, encoded []byte) error {
	return w.runner.Submit(ctx, engine.Event{ID: "local:" + rand.Text(), Type: typ, Source: "host",
		Target: w.instance, Timestamp: w.clock.Now(), Data: encoded})
}

func (w *Local) drain(ctx context.Context) error {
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

func (w *Local) status() LocalStatus {
	s := w.runner.Status()
	// A request event that cannot be read is not taken up; handling it pauses.
	status, _ := localStatusOf(s.State, s.Data, s.Events, len(s.Actions))
	return status
}

// Close waits for a step in progress and releases the instance.
func (w *Local) Close() error { return w.runner.Close() }

// PeekLocal reads saved local work without opening it, and whether there is some. It
// writes nothing.
func PeekLocal(dir, instance string) (LocalStatus, bool, error) {
	saved, found, err := durable.Peek[localData](dir, instance)
	if err != nil || !found {
		return LocalStatus{}, false, err
	}
	if saved.Version != localVersion {
		return LocalStatus{}, false, fmt.Errorf("sdlc: instance %q was saved as %q, and this build reads %q", instance, saved.Version, localVersion)
	}
	status, err := localStatusOf(saved.State, saved.Data, saved.Events, len(saved.Actions))
	if err != nil {
		return LocalStatus{}, false, err
	}
	return status, status.Pins.Digest != "", nil
}
