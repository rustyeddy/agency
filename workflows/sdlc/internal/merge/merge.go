// Package merge is the durable merge of an approved pull request. The request is
// saved before anything is written; a draft is marked ready in an action of its
// own; and the merge is asked for at most once. Only the pull request read back
// as merged, into the approved branch and with the approved head, completes it.
// The host does the GitHub work.
package merge

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/rustyeddy/agency/engine"
	"github.com/rustyeddy/agency/engine/durable"
	"github.com/rustyeddy/agency/workflows/sdlc/internal/result"
)

// version names the definition. Change it if the states, the saved data or the
// meaning of the events change.
const version = "sdlc-merge/1"

// readTimeout bounds the reading back after a write, which the end of the
// write's context does not cut short.
const readTimeout = 30 * time.Second

// The states of a merge.
const (
	Approved engine.State = "approved" // Nothing is under way, and nothing was sent.
	Readying engine.State = "readying" // The pull request may be being marked ready.
	Merging  engine.State = "merging"  // The merge may be being asked for.
	Merged   engine.State = "merged"   // Read back as merged, as approved.
	Diverged engine.State = "diverged" // Merged, but not as approved.
)

const (
	eventRequested      engine.EventType = "merge.requested"
	eventRequestedDraft engine.EventType = "merge.requested-draft"
	eventReady          engine.EventType = "merge.ready"
	eventMerged         engine.EventType = "merge.merged"
	eventDiverged       engine.EventType = "merge.diverged"
	eventRefused        engine.EventType = "merge.refused"

	actionReady = "sdlc.ready-pull"
	actionMerge = "sdlc.merge-pull"
)

// Pins is the merge as it was approved.
type Pins struct {
	Digest     string `json:"digest"` // Of the approved preview.
	RunID      string `json:"run_id"`
	Repo       string `json:"repo"`
	Pull       int    `json:"pull"`
	URL        string `json:"url"`
	Commit     string `json:"commit"` // The head to merge.
	BaseBranch string `json:"base_branch"`
	Base       string `json:"base"` // Its commit.
	Method     string `json:"method"`
	Cleanup    string `json:"cleanup"` // The digest of the approved cleanup.
}

func (p Pins) validate() error {
	for _, v := range []string{p.Digest, p.RunID, p.Repo, p.URL, p.Commit, p.BaseBranch, p.Base, p.Method, p.Cleanup} {
		if v == "" {
			return errors.New("sdlc: the merge is not pinned: a field is empty")
		}
	}
	if p.Pull <= 0 {
		return errors.New("sdlc: the merge is not pinned: there is no pull request")
	}
	return nil
}

// Pull is a pull request as the host read it.
type Pull struct {
	Number int
	Merged bool
	Draft  bool
	Head   string // The head commit.
	Base   string // The base branch.
}

// Host does the work of a merge.
type Host interface {
	// Check fails unless the pull request, its head, the base and the checks are
	// still such that the pinned merge may be asked for. It only reads.
	Check(context.Context, Pins) error
	// Read reads the pinned pull request by its number.
	Read(context.Context, Pins) (Pull, error)
	// MarkReady sends one request to mark the pull request ready.
	MarkReady(context.Context, Pins) error
	// Merge sends one request to merge it, only if its head is the pinned one.
	Merge(context.Context, Pins) error
}

// Evidence is what a verified merge was seen to be.
type Evidence struct {
	Repo       string `json:"repo"`
	Pull       int    `json:"pull"`
	URL        string `json:"url"`
	Head       string `json:"head"`
	BaseBranch string `json:"base_branch"`
}

// Divergence is a merge that is not the approved one.
type Divergence struct {
	Head string `json:"head"`
	Base string `json:"base"`
	// RequestError is that of the merge request, if it failed.
	RequestError string `json:"request_error,omitempty"`
}

// refused is the data of eventRefused: why the merge was not asked for.
type refused struct {
	Reason string `json:"reason"`
}

// ready is the data of eventReady.
type ready struct{}

// request is the data of the events that ask for a merge.
type request struct {
	Pins Pins `json:"pins"`
}

type data struct {
	Pins       Pins        `json:"pins"`
	Failure    string      `json:"failure,omitempty"`
	Evidence   *Evidence   `json:"evidence,omitempty"`
	Divergence *Divergence `json:"divergence,omitempty"`
}

func completion(event engine.EventType, payload any) (durable.Completion, error) {
	return result.Completion(event, string(event), payload)
}

func decodePins(scheduled engine.ScheduledAction) (Pins, error) {
	var p Pins
	if err := json.Unmarshal(scheduled.Action.Data, &p); err != nil {
		return p, fmt.Errorf("decode %s action: %w", scheduled.Action.Type, err)
	}
	return p, nil
}

// read reads the pinned pull request, and no other.
func read(ctx context.Context, host Host, p Pins) (Pull, error) {
	seen, err := host.Read(ctx, p)
	if err == nil && seen.Number != p.Pull {
		err = fmt.Errorf("sdlc: pull request #%d was read for #%d", seen.Number, p.Pull)
	}
	return seen, err
}

// readBack is read after a write, in a time of its own.
func readBack(ctx context.Context, host Host, p Pins) (Pull, error) {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), readTimeout)
	defer cancel()
	return read(rctx, host, p)
}

// judge is the completion for a pull request that is merged.
func judge(p Pins, seen Pull, requestErr error) (durable.Completion, error) {
	if seen.Head == p.Commit && seen.Base == p.BaseBranch {
		return completion(eventMerged, Evidence{Repo: p.Repo, Pull: p.Pull, URL: p.URL, Head: seen.Head, BaseBranch: seen.Base})
	}
	d := Divergence{Head: seen.Head, Base: seen.Base}
	if requestErr != nil {
		d.RequestError = requestErr.Error()
	}
	return completion(eventDiverged, d)
}

// isReady reports whether the pull request needs no marking ready. One that is
// merged needs none either: the merge action says what became of it.
func isReady(p Pins, seen Pull) bool { return seen.Merged || !seen.Draft && seen.Head == p.Commit }

type readier struct{ host Host }

var _ durable.Adapter = readier{}

// Execute marks a draft ready, once, and believes only what it reads back.
func (a readier) Execute(ctx context.Context, scheduled engine.ScheduledAction) (durable.Completion, error) {
	p, err := decodePins(scheduled)
	if err != nil {
		return durable.Completion{}, err
	}
	seen, err := read(ctx, a.host, p)
	if err == nil && !seen.Merged {
		err = a.host.Check(ctx, p)
	}
	if err != nil {
		return completion(eventRefused, refused{Reason: err.Error()})
	}
	if isReady(p, seen) {
		return completion(eventReady, ready{})
	}
	markErr := a.host.MarkReady(ctx, p)
	seen, err = readBack(ctx, a.host, p)
	if err == nil && isReady(p, seen) {
		return completion(eventReady, ready{})
	}
	if err == nil {
		err = errors.New("it is not read back as ready at the approved commit")
	}
	return durable.Completion{}, fmt.Errorf("mark pull request %s ready: %w; it is not merged, and may now be marked ready. "+
		"The request is not sent again: mark it ready by hand, and approve the same digest again", p.URL, errors.Join(markErr, err))
}

// Reconcile reads the pull request. It never marks it ready.
func (a readier) Reconcile(ctx context.Context, scheduled engine.ScheduledAction) (durable.Reconciliation, error) {
	ambiguous := durable.Reconciliation{Outcome: durable.Ambiguous}
	p, err := decodePins(scheduled)
	if err != nil {
		return ambiguous, err
	}
	seen, err := read(ctx, a.host, p)
	if err == nil && !isReady(p, seen) {
		err = fmt.Errorf("pull request %s is not ready at the approved commit, and an earlier request to mark it ready is not repeated: "+
			"mark it ready by hand, and approve the same digest again", p.URL)
	}
	if err != nil {
		return ambiguous, err
	}
	c, err := completion(eventReady, ready{})
	if err != nil {
		return ambiguous, err
	}
	return durable.Reconciliation{Outcome: durable.Done, Completion: c}, nil
}

type merger struct{ host Host }

var _ durable.Adapter = merger{}

// Execute asks for the merge at most once, after it has checked again. A failure
// before the request is a result; an error means that what became of it is
// unknown.
func (a merger) Execute(ctx context.Context, scheduled engine.ScheduledAction) (durable.Completion, error) {
	p, err := decodePins(scheduled)
	if err != nil {
		return durable.Completion{}, err
	}
	seen, err := read(ctx, a.host, p)
	if err == nil && seen.Merged {
		return judge(p, seen, nil)
	}
	if err == nil && seen.Draft {
		err = fmt.Errorf("pull request %s is a draft again: look at the preview again", p.URL)
	}
	if err == nil {
		err = a.host.Check(ctx, p)
	}
	if err != nil {
		return completion(eventRefused, refused{Reason: err.Error()})
	}
	// A failed answer can follow a successful merge: look.
	mergeErr := a.host.Merge(ctx, p)
	seen, err = readBack(ctx, a.host, p)
	switch {
	case err != nil:
		return durable.Completion{}, fmt.Errorf("it is not known whether pull request %s was merged: %w; look at it on GitHub before anything else. "+
			"The merge request is not sent again: approve the same digest again to look again", p.URL, errors.Join(mergeErr, err))
	case seen.Merged:
		return judge(p, seen, mergeErr)
	}
	err = fmt.Errorf("pull request %s is not merged, and may now be marked ready. The merge request is not sent again: "+
		"approve the same digest again to look again, or merge it by hand", p.URL)
	if mergeErr != nil {
		err = fmt.Errorf("%w: %w", err, mergeErr)
	}
	return durable.Completion{}, err
}

// Reconcile reads the pull request. It never asks for the merge, and never says
// that it was not asked for: one that is open may yet be merged.
func (a merger) Reconcile(ctx context.Context, scheduled engine.ScheduledAction) (durable.Reconciliation, error) {
	ambiguous := durable.Reconciliation{Outcome: durable.Ambiguous}
	p, err := decodePins(scheduled)
	if err != nil {
		return ambiguous, err
	}
	seen, err := read(ctx, a.host, p)
	if err == nil && !seen.Merged {
		err = fmt.Errorf("pull request %s is not seen as merged, and an earlier merge request is not repeated: "+
			"if it is not merged on GitHub, merge it by hand", p.URL)
	}
	if err != nil {
		return ambiguous, err
	}
	c, err := judge(p, seen, nil)
	if err != nil {
		return ambiguous, err
	}
	return durable.Reconciliation{Outcome: durable.Done, Completion: c}, nil
}

func definition() (*engine.Definition[data], error) {
	schedule := func(d *data, action string) ([]engine.Action, error) {
		encoded, err := json.Marshal(d.Pins)
		if err != nil {
			return nil, err
		}
		return []engine.Action{{Type: action, Data: encoded}}, nil
	}
	requested := func(action string) func(*data, engine.Event) ([]engine.Action, error) {
		return func(d *data, e engine.Event) ([]engine.Action, error) {
			v, err := result.Decode[request](e)
			if err != nil {
				return nil, err
			}
			*d = data{Pins: v.Pins}
			return schedule(d, action)
		}
	}
	refuse := func(d *data, e engine.Event) ([]engine.Action, error) {
		f, err := result.Decode[refused](e)
		d.Failure = f.Reason
		return nil, err
	}
	return engine.NewDefinition(func(d data) data { return d }, []engine.Transition[data]{
		{From: Approved, Event: eventRequestedDraft, To: Readying, Callback: requested(actionReady)},
		{From: Approved, Event: eventRequested, To: Merging, Callback: requested(actionMerge)},
		{From: Readying, Event: eventReady, To: Merging, Callback: func(d *data, _ engine.Event) ([]engine.Action, error) {
			return schedule(d, actionMerge)
		}},
		{From: Readying, Event: eventRefused, To: Approved, Callback: refuse},
		{From: Merging, Event: eventRefused, To: Approved, Callback: refuse},
		{From: Merging, Event: eventMerged, To: Merged, Callback: func(d *data, e engine.Event) ([]engine.Action, error) {
			v, err := result.Decode[Evidence](e)
			d.Evidence = &v
			return nil, err
		}},
		{From: Merging, Event: eventDiverged, To: Diverged, Callback: func(d *data, e engine.Event) ([]engine.Action, error) {
			v, err := result.Decode[Divergence](e)
			d.Divergence = &v
			return nil, err
		}},
	})
}

// Config describes the merge of one run.
type Config struct {
	Store *durable.Store

	// Instance identifies the merge of the run in the store.
	Instance string

	Host Host

	// Clock stamps events. Nil means [engine.SystemClock].
	Clock engine.Clock
}

// Status is the saved merge of a run.
type Status struct {
	State engine.State
	// Pins is that of the last request; zero if there was none.
	Pins    Pins
	Refused string // Why the last request was not sent; only if Approved.
	// Evidence is set if Merged, and Divergence if Diverged.
	Evidence   *Evidence
	Divergence *Divergence
}

func statusOf(state engine.State, d data) Status {
	return Status{State: state, Pins: d.Pins, Refused: d.Failure, Evidence: d.Evidence, Divergence: d.Divergence}
}

// Workflow is the open merge of a run. While it is open, no other can open it.
type Workflow struct {
	runner   *durable.Runner[data]
	instance string
	clock    engine.Clock

	// mu serializes Run and Request.
	mu sync.Mutex
}

// Open opens the merge. It calls no host.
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
		Adapters: map[string]durable.Adapter{
			actionReady: readier{host: cfg.Host},
			actionMerge: merger{host: cfg.Host},
		},
		Clock: cfg.Clock,
	})
	if err != nil {
		return nil, err
	}
	if err := runner.Status().Err; err != nil {
		return nil, errors.Join(err, runner.Close())
	}
	return &Workflow{runner: runner, instance: cfg.Instance, clock: cfg.Clock}, nil
}

// Run takes up what is saved: an action that did not begin is carried out, and
// one that did is only reconciled. An error means that the outcome is not
// verified.
func (w *Workflow) Run(ctx context.Context) (Status, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	err := w.drain(ctx)
	return w.status(), err
}

// Request merges as p approves; draft says that the pull request was a draft
// when that was approved. An earlier request is taken up first, as by Run, and p
// is saved only if nothing of that one was, or can still be, sent. An error means
// that the outcome is not verified.
func (w *Workflow) Request(ctx context.Context, p Pins, draft bool) (Status, error) {
	if err := p.validate(); err != nil {
		return Status{}, err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := w.drain(ctx); err != nil {
		return w.status(), err
	}
	if s := w.status(); s.State != Approved {
		return s, fmt.Errorf("sdlc: an earlier merge of pull request %s is %s, so no other is asked for", s.Pins.URL, s.State)
	}
	encoded, err := json.Marshal(request{Pins: p})
	if err != nil {
		return w.status(), err
	}
	event := eventRequested
	if draft {
		event = eventRequestedDraft
	}
	if err := w.runner.Submit(ctx, engine.Event{ID: "merge:" + rand.Text(), Type: event, Source: "host",
		Target: w.instance, Timestamp: w.clock.Now(), Data: encoded}); err != nil {
		return w.status(), err
	}
	err = w.drain(ctx)
	return w.status(), err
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
		// calls no host: a verified merge is not reported as unknown.
		for s := w.runner.Status(); len(s.Actions) == 0 && len(s.Events) > 0; s = w.runner.Status() {
			if _, serr := w.runner.Step(context.WithoutCancel(ctx)); serr != nil {
				return serr
			}
		}
		actions := w.runner.Status().Actions
		if state := w.runner.Status().State; len(actions) == 0 && (state == Merged || state == Diverged) {
			return nil
		}
		if len(actions) > 0 && actions[0].Started {
			return fmt.Errorf("sdlc: a request to GitHub may have been sent, and it will not be sent again: %w", err)
		}
		return err
	}
}

func (w *Workflow) status() Status {
	s := w.runner.Status()
	return statusOf(s.State, s.Data)
}

// Close waits for a step in progress and releases the instance.
func (w *Workflow) Close() error { return w.runner.Close() }

// Peek reads a saved merge without opening it, and whether there is one.
func Peek(dir, instance string) (Status, bool, error) {
	saved, found, err := durable.Peek[data](dir, instance)
	if err != nil || !found {
		return Status{}, false, err
	}
	if saved.Version != version {
		return Status{}, false, fmt.Errorf("sdlc: instance %q was saved as %q, and this build reads %q", instance, saved.Version, version)
	}
	return statusOf(saved.State, saved.Data), true, nil
}
