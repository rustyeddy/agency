package flowrun

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rustyeddy/agency/engine/durable"
	"github.com/rustyeddy/agency/engine/flow"
	"github.com/rustyeddy/agency/internal/catalog"
	"github.com/rustyeddy/agency/internal/content"
	"github.com/rustyeddy/agency/internal/journal"
	"github.com/rustyeddy/agency/internal/model"
	"github.com/rustyeddy/agency/internal/repo"
)

// DefaultMaxAgents is how many agent steps a Host carries out at once if its
// options do not say.
const DefaultMaxAgents = 2

// HostOptions say what a Host runs.
type HostOptions struct {
	Catalog   catalog.Catalog
	Journal   string // Directory; required.
	MaxAgents int    // Agent steps at once, over all runs. 0 means DefaultMaxAgents.

	// Seams for tests, as in Options.
	onRuntime   func(*model.Runtime)
	wrapJournal func(journal.Journal) journal.Journal
}

var (
	// ErrNoRun reports that the host has no run with an ID.
	ErrNoRun = errors.New("no such run")
	// ErrHostClosed reports a call after Host.Close.
	ErrHostClosed = errors.New("the host is closed")
	// ErrNotWaiting reports that a step is not an approval that waits.
	ErrNotWaiting = errors.New("the step is not an approval that waits")
	// ErrDecided reports that an approval was decided otherwise.
	ErrDecided = errors.New("the approval is already decided otherwise")
	// ErrBadOutcome reports an outcome that the step does not declare.
	ErrBadOutcome = errors.New("the step does not declare the outcome")

	errWatchClosed = errors.New("the watch is closed")
)

// statusWaiting is of a hosted run whose approval waits. No record has it.
const statusWaiting = "waiting"

// HostedRun is the summary of a run of a Host.
type HostedRun struct {
	RunID     string    `json:"run_id"`
	Workflow  string    `json:"workflow"`
	Version   string    `json:"workflow_version"`
	Status    string    `json:"status"` // running, waiting, finished or failed.
	State     string    `json:"state"`  // Empty before the first.
	Step      uint64    `json:"step"`   // Number of the state entered last.
	StartedAt time.Time `json:"started_at"`
	Error     string    `json:"error,omitempty"`
}

// RunDetail is a run with its content.
type RunDetail struct {
	HostedRun
	Input    json.RawMessage
	Outputs  map[string]json.RawMessage // Latest, by state.
	Approval *Approval                  // What is to be decided; nil unless waiting.
}

// Host owns the hosted runs of a journal. Its methods are safe for concurrent
// use. One host per journal is the rule.
type Host struct {
	o       HostOptions
	journal *journal.Files // For reading.
	content content.Store
	slots   chan struct{} // One for each agent step under way.

	ctx    context.Context // Of every run; canceled by Close.
	cancel context.CancelFunc
	calls  sync.WaitGroup // Calls that may write or start a run.
	active sync.WaitGroup // The goroutines of the runs.
	once   sync.Once      // Of Close.

	mu      sync.Mutex // Guards the fields below, and info and busy of each run.
	closed  bool
	runs    map[string]*hostRun
	watches map[*Watch]struct{}
}

// hostRun is one run the host knows.
type hostRun struct {
	info HostedRun
	busy bool // It is carried out, or being taken up.

	// decide serializes the decisions of the run. It guards live, which is nil
	// unless the run is carried out.
	decide sync.Mutex
	live   *liveRun
}

// liveRun is a run that is carried out.
type liveRun struct {
	run  *hostRun
	r    *runner
	inst *durable.Runner[flow.Data]
	ctx  context.Context
	// fail ends the run with an error that did not come from its goroutine.
	fail   context.CancelCauseFunc
	failed bool       // fail was called; guarded by run.decide.
	view   sync.Mutex // Keeps an older status from replacing a newer one.
}

// OpenHost takes up the hosted runs of a journal. Those that did not finish or
// fail are carried on with. It returns an error matching durable.ErrLocked if
// one of them has another owner.
func OpenHost(ctx context.Context, o HostOptions) (*Host, error) {
	switch {
	case o.Journal == "":
		return nil, errors.New("a journal directory is required")
	case o.MaxAgents < 0:
		return nil, errors.New("the number of agents at once is negative")
	case o.MaxAgents == 0:
		o.MaxAgents = DefaultMaxAgents
	}
	files, err := journal.Open(o.Journal)
	if err != nil {
		return nil, err
	}
	h := &Host{o: o, journal: files, content: content.New(filepath.Join(o.Journal, contentDir)),
		slots: make(chan struct{}, o.MaxAgents), runs: map[string]*hostRun{}, watches: map[*Watch]struct{}{}}
	h.ctx, h.cancel = context.WithCancel(context.WithoutCancel(ctx))

	// Every instance is taken before anything is written or called, so that a
	// second host on the journal does neither.
	opened, err := h.load(ctx)
	if err != nil {
		for _, p := range opened {
			_ = p.inst.Close()
		}
		h.cancel()
		return nil, err
	}
	for _, p := range opened {
		if err := h.takeUp(p); err != nil {
			h.unopened(p.run, err)
		}
	}
	return h, nil
}

// pending is a run whose instance is held and that is not yet carried out.
type pending struct {
	run   *hostRun
	r     *runner
	inst  *durable.Runner[flow.Data]
	first runRecord
}

// load lists the hosted runs of the journal and takes the instances of those to
// be carried on with. With an error it also returns what it took.
func (h *Host) load(ctx context.Context) ([]pending, error) {
	ids, err := h.journal.List("run")
	if err != nil {
		return nil, err
	}
	var opened []pending
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return opened, err
		}
		first, err := readFirst(h.journal, id)
		if errors.Is(err, errNotSaved) || errors.Is(err, journal.ErrNotFound) {
			continue
		}
		if err != nil {
			return opened, err
		}
		if first.Mode != modeHosted {
			continue
		}
		run := &hostRun{info: HostedRun{RunID: id, Workflow: first.Workflow, Version: first.Version,
			StartedAt: first.StartedAt}}
		h.runs[id] = run
		// What cannot be read here is an error of Inspect, or of reopening.
		if saved, found, err := h.peek(id); err == nil && found {
			run.info.State, run.info.Step = stateName(string(saved.State)), saved.Data.Step
		}
		latest, _, err := latestRun(h.journal, id)
		if err != nil {
			h.unopened(run, err)
			continue
		}
		run.info.Status, run.info.Error = latest.Status, latest.Error
		if latest.Status != statusRunning {
			continue
		}
		p, err := h.open(ctx, id, first)
		if errors.Is(err, durable.ErrLocked) {
			return opened, fmt.Errorf("run %s: %w", id, err)
		}
		if err != nil {
			h.unopened(run, err)
			continue
		}
		p.run, run.busy = run, true
		opened = append(opened, p)
	}
	return opened, nil
}

// unopened lists a run that cannot be carried on with as failed. Nothing is
// written for it.
func (h *Host) unopened(run *hostRun, err error) {
	h.update(run, func(i *HostedRun) {
		i.Status, i.Error = statusFailed, err.Error()
		run.busy = false
	})
}

// options are those of one run.
func (h *Host) options() Options {
	return Options{Catalog: h.o.Catalog, Journal: h.o.Journal, hosted: true,
		onRuntime: h.o.onRuntime, wrapJournal: h.o.wrapJournal}
}

// open prepares a saved run and takes its instance.
func (h *Host) open(ctx context.Context, runID string, first runRecord) (pending, error) {
	r, cleanup, err := prepareSaved(ctx, runID, first, h.options())
	defer cleanup() // There is no checkout to keep.
	if err != nil {
		return pending{}, err
	}
	inst, err := r.open(runID)
	if err != nil {
		return pending{}, err
	}
	return pending{r: r, inst: inst, first: first}, nil
}

// takeUp begins a session of an opened run and carries it out. With an error the
// instance is released.
func (h *Host) takeUp(p pending) error {
	id := p.run.info.RunID
	s, err := p.r.resume(id, p.first, p.inst)
	if err != nil {
		_ = p.inst.Close()
		return err
	}
	l := h.newLive(p.run, p.r, p.inst)
	// Before the status is told, so that it is right.
	err = l.recover(id)
	l.failed = err != nil // Nothing is decided of a run that only fails.
	h.launch(l, s, err)
	return nil
}

func (h *Host) newLive(run *hostRun, r *runner, inst *durable.Runner[flow.Data]) *liveRun {
	l := &liveRun{run: run, r: r, inst: inst}
	l.ctx, l.fail = context.WithCancelCause(h.ctx)
	r.slots = h.slots
	r.stepped = func() { h.refresh(l) }
	r.idle = func(ctx context.Context) error {
		s := inst.Status()
		// A decision may have been taken since the step.
		if len(s.Events) == 0 && !r.ended(s.State) &&
			!slices.ContainsFunc(s.Actions, func(a durable.PendingAction) bool { return a.Waiting }) {
			return fmt.Errorf("internal error: nothing left to do in state %q, which is no end state", s.State)
		}
		inst.Wait(ctx)
		return context.Cause(ctx)
	}
	return l
}

// recover completes an approval whose decision was recorded by a process that
// ended before it committed it.
func (l *liveRun) recover(runID string) error {
	a := adapter{r: l.r, runID: runID}
	for _, action := range l.inst.Status().Actions {
		if !action.Waiting {
			continue
		}
		found, err := a.Reconcile(l.ctx, action.ScheduledAction)
		if err != nil {
			return err
		}
		if found.Outcome == durable.Done {
			if err := l.inst.Complete(context.WithoutCancel(l.ctx), action.ID, found.Completion); err != nil {
				return err
			}
		}
	}
	return nil
}

// launch tells the status of a run and starts its goroutine. With an error the
// run only fails.
func (h *Host) launch(l *liveRun, s session, err error) {
	l.run.decide.Lock()
	l.run.live = l
	l.run.decide.Unlock()
	h.refresh(l)
	h.active.Add(1)
	go h.carry(l, s, err)
}

// refresh takes the summary of a run from its instance.
func (h *Host) refresh(l *liveRun) {
	l.view.Lock()
	defer l.view.Unlock()
	s := l.inst.Status()
	h.update(l.run, func(i *HostedRun) {
		i.State, i.Step, i.Error = stateName(string(s.State)), s.Data.Step, ""
		i.Status = statusRunning
		if slices.ContainsFunc(s.Actions, func(a durable.PendingAction) bool { return a.Waiting }) {
			i.Status = statusWaiting
		}
	})
}

// carry is the goroutine of a run.
func (h *Host) carry(l *liveRun, s session, err error) {
	defer h.active.Done()
	id := s.record.ID
	if err == nil {
		err = l.r.drive(l.ctx, id, l.inst)
	}
	if err != nil && h.ctx.Err() == nil && l.ctx.Err() != nil {
		err = context.Cause(l.ctx)
	}

	// A decision under way ends first.
	l.run.decide.Lock()
	l.run.live = nil
	// A run that Close cut off has no final record, so that the next host takes
	// it up.
	closing := err != nil && h.ctx.Err() != nil
	var res Result
	var step uint64
	if !closing {
		// A hosted run is not canceled, so the context is not that of the host.
		res, _ = l.r.conclude(context.Background(), s, err)
		step = l.inst.Status().Data.Step
	}
	_ = l.inst.Close()
	l.r.runtime.FinishRun(id)
	l.fail(nil)
	l.run.decide.Unlock()

	if closing {
		return
	}
	h.update(l.run, func(i *HostedRun) {
		i.Status, i.Error, i.State, i.Step = res.Status, res.Error, res.FinalState, step
		l.run.busy = false
	})
}

// update changes a run and tells the watches if its summary changed.
func (h *Host) update(run *hostRun, change func(*HostedRun)) {
	h.mu.Lock()
	defer h.mu.Unlock()
	old := run.info
	change(&run.info)
	if run.info != old {
		h.tell(run.info.RunID)
	}
}

// tell notes a change for every watch. h.mu must be held.
func (h *Host) tell(runID string) {
	for w := range h.watches {
		w.changed[runID] = true
		select {
		case w.signal <- struct{}{}:
		default:
		}
	}
}

// enter begins a call that Close waits for. The caller calls h.calls.Done,
// unless there is an error.
func (h *Host) enter() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return ErrHostClosed
	}
	h.calls.Add(1)
	return nil
}

func (h *Host) lookup(runID string) (*hostRun, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	run := h.runs[runID]
	if run == nil {
		return nil, fmt.Errorf("%w: %q", ErrNoRun, runID)
	}
	return run, nil
}

// Start begins a run of a workflow of the catalog. It returns no ID if the run
// was refused. With an ID and an error, the run began and failed.
func (h *Host) Start(ctx context.Context, workflow string, input json.RawMessage) (string, error) {
	if err := h.enter(); err != nil {
		return "", err
	}
	defer h.calls.Done()
	i := bundleIndex(h.o.Catalog, workflow)
	if i < 0 {
		return "", fmt.Errorf("no workflow %q in the catalog", workflow)
	}
	o := h.options()
	o.Workflow, o.Input = workflow, slices.Clone(input)
	r, cleanup, err := prepare(ctx, o, h.o.Catalog.Bundles[i], repo.Options{})
	defer cleanup() // There is no checkout to keep.
	if err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	s, err := r.begin()
	if err != nil {
		return "", err
	}
	id := s.record.ID
	if err := r.openNew(&s); err != nil {
		r.runtime.FinishRun(id)
		return "", err
	}
	run := &hostRun{busy: true, info: HostedRun{RunID: id, Workflow: s.record.Workflow, Version: s.record.Version,
		Status: statusRunning, StartedAt: s.record.StartedAt.Round(0)}}
	if s.openErr != nil {
		res, err := r.conclude(context.Background(), s, s.openErr)
		if s.instance != nil {
			_ = s.instance.Close()
		}
		r.runtime.FinishRun(id)
		run.busy, run.info.Status, run.info.Error = false, res.Status, res.Error
		h.add(run)
		return id, err
	}
	l := h.newLive(run, r, s.instance)
	h.add(run)
	h.launch(l, s, nil)
	return id, nil
}

// add makes a new run known.
func (h *Host) add(run *hostRun) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.runs[run.info.RunID] = run
	h.tell(run.info.RunID)
}

// Runs returns every hosted run of the journal, oldest first. It returns none
// once the host is closed.
func (h *Host) Runs() []HostedRun {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return nil
	}
	list := []HostedRun{}
	for _, run := range h.runs {
		list = append(list, run.info)
	}
	slices.SortFunc(list, func(a, b HostedRun) int {
		return cmp.Or(a.StartedAt.Compare(b.StartedAt), strings.Compare(a.RunID, b.RunID))
	})
	return list
}

func (h *Host) peek(runID string) (durable.Saved[flow.Data], bool, error) {
	return durable.Peek[flow.Data](filepath.Join(h.o.Journal, hostedStoreDir), runID)
}

// stateName is a state as a summary names it.
func stateName(state string) string {
	if state == string(flow.StateNew) {
		return ""
	}
	return state
}

// Inspect returns a run with its content.
func (h *Host) Inspect(runID string) (RunDetail, error) {
	var none RunDetail
	if err := h.enter(); err != nil {
		return none, err
	}
	defer h.calls.Done()
	run, err := h.lookup(runID)
	if err != nil {
		return none, err
	}
	h.mu.Lock()
	d := RunDetail{HostedRun: run.info, Outputs: map[string]json.RawMessage{}}
	h.mu.Unlock()
	first, err := readFirst(h.journal, runID)
	if err != nil {
		return none, err
	}
	values := &runner{content: h.content, inputStored: first.InputStored}
	saved, _, err := h.peek(runID)
	if err != nil {
		return none, fmt.Errorf("run %s: %w", runID, err)
	}
	d.Input, d.Outputs, err = values.values(flow.Request{Input: first.Input, Outputs: maps.Clone(saved.Data.Outputs)})
	if err != nil {
		return none, fmt.Errorf("run %s: %w", runID, err)
	}
	if d.Outputs == nil {
		d.Outputs = map[string]json.RawMessage{}
	}
	if d.Status != statusWaiting {
		return d, nil
	}
	_, req, found, err := waitingAction(saved.Actions)
	if err != nil {
		return none, fmt.Errorf("run %s: %w", runID, err)
	}
	if !found {
		d.Status = statusRunning // It moved on meanwhile.
		return d, nil
	}
	input, outputs, err := values.values(req)
	if err != nil {
		return none, fmt.Errorf("run %s: %w", runID, err)
	}
	d.Approval = &Approval{Name: req.Name, State: req.State, Step: req.Step,
		Outcomes: slices.Clone(req.Outcomes), Input: input, Outputs: outputs}
	return d, nil
}

// waitingAction is the approval that waits, if one does. A hosted run has no
// other action that is finished from outside.
func waitingAction(actions []durable.PendingAction) (durable.PendingAction, flow.Request, bool, error) {
	var req flow.Request
	i := slices.IndexFunc(actions, func(a durable.PendingAction) bool { return a.Waiting })
	if i < 0 {
		return durable.PendingAction{}, req, false, nil
	}
	if err := json.Unmarshal(actions[i].Action.Data, &req); err != nil {
		return actions[i], req, false, fmt.Errorf("internal error: request of action %q: %w", actions[i].ID, err)
	}
	return actions[i], req, true, nil
}

// Decide takes the decision of the approval that waits at a step of a run. The
// same decision again does nothing.
func (h *Host) Decide(ctx context.Context, runID string, step uint64, d Decision) error {
	if err := h.enter(); err != nil {
		return err
	}
	defer h.calls.Done()
	run, err := h.lookup(runID)
	if err != nil {
		return err
	}
	run.decide.Lock()
	defer run.decide.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	// As the record keeps it, which replaces what is not valid UTF-8.
	if data, err := json.Marshal(d.Reason); err != nil || json.Unmarshal(data, &d.Reason) != nil {
		return fmt.Errorf("the reason cannot be recorded: %v", err)
	}

	// The step record tells what was decided, however long ago.
	switch last, err := h.journal.Latest("step", stepID(runID, step)); {
	case errors.Is(err, journal.ErrNotFound):
	case err != nil:
		return fmt.Errorf("journal: %w", err)
	default:
		var rec stepRecord
		if err := json.Unmarshal(last.Payload, &rec); err != nil {
			return fmt.Errorf("journal: %w", err)
		}
		if rec.Kind == kindApproval && rec.Status == stepSucceeded {
			if rec.Outcome == d.Outcome && rec.Reason != nil && *rec.Reason == d.Reason {
				return nil
			}
			return fmt.Errorf("%w: run %s, step %d", ErrDecided, runID, step)
		}
	}

	notWaiting := fmt.Errorf("%w: run %s, step %d", ErrNotWaiting, runID, step)
	l := run.live
	if l == nil || l.failed {
		return notWaiting
	}
	action, req, found, err := waitingAction(l.inst.Status().Actions)
	if err != nil {
		return err
	}
	if !found || req.Step != step {
		return notWaiting
	}
	if !slices.Contains(req.Outcomes, d.Outcome) {
		return fmt.Errorf("%w: %q is not one of %q", ErrBadOutcome, d.Outcome, req.Outcomes)
	}

	// From here on the decision is taken, whether the caller stays or not.
	ctx = context.WithoutCancel(ctx)
	outcome, output, err := l.r.step(ctx, runID, flow.ActionApproval, req,
		func(context.Context, Approval) (Decision, error) { return d, nil })
	if err == nil {
		var c durable.Completion
		if c, err = completionOf(req, outcome, output); err == nil {
			err = l.inst.Complete(ctx, action.ID, c)
		}
	}
	if err != nil {
		err = fmt.Errorf("step %d (%s): %w", req.Step, req.State, err)
		l.failed = true
		l.fail(err)
		return err
	}
	h.refresh(l)
	return nil
}

// Resume takes up a failed run again, as Resume does.
func (h *Host) Resume(ctx context.Context, runID string) error {
	if err := h.enter(); err != nil {
		return err
	}
	defer h.calls.Done()
	run, err := h.lookup(runID)
	if err != nil {
		return err
	}
	h.mu.Lock()
	if run.busy || run.info.Status != statusFailed {
		h.mu.Unlock()
		return fmt.Errorf("run %s is not failed: there is nothing to resume", runID)
	}
	run.busy = true
	h.mu.Unlock()

	err = h.resume(ctx, run, runID)
	if err != nil {
		h.mu.Lock()
		run.busy = false
		h.mu.Unlock()
	}
	return err
}

func (h *Host) resume(ctx context.Context, run *hostRun, runID string) error {
	first, err := readFirst(h.journal, runID)
	if err != nil {
		return err
	}
	p, err := h.open(ctx, runID, first)
	if errors.Is(err, durable.ErrLocked) {
		return errUnderWay(runID)
	}
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		_ = p.inst.Close()
		return err
	}
	p.run = run
	return h.takeUp(p)
}

// Close cancels what is under way, waits for it and releases every run. Those
// that did not end are carried on with by the next host.
func (h *Host) Close() error {
	h.once.Do(func() {
		h.mu.Lock()
		h.closed = true
		h.mu.Unlock()
		h.cancel()
		// Calls first, as they start the goroutines of runs.
		h.calls.Wait()
		h.active.Wait()
	})
	return nil
}

// Watch says which runs changed. It is a hint: several changes of a run may be
// told once, and the state is read with Runs or Inspect.
type Watch struct {
	h      *Host
	signal chan struct{} // Capacity 1: there may be a change.
	done   chan struct{} // Closed by Close.
	once   sync.Once

	changed map[string]bool // Guarded by h.mu.
}

// Watch returns a Watch of the changes from now on. Close it when it is no longer
// read.
func (h *Host) Watch() *Watch {
	w := &Watch{h: h, signal: make(chan struct{}, 1), done: make(chan struct{}), changed: map[string]bool{}}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.watches[w] = struct{}{}
	return w
}

// Next waits until runs changed and returns their IDs, sorted.
func (w *Watch) Next(ctx context.Context) ([]string, error) {
	for {
		w.h.mu.Lock()
		closed := w.h.closed
		var ids []string
		if !closed {
			ids = slices.Sorted(maps.Keys(w.changed))
		}
		select {
		case <-w.done:
			w.h.mu.Unlock()
			if closed {
				return nil, ErrHostClosed
			}
			return nil, errWatchClosed
		default:
		}
		if len(ids) > 0 {
			clear(w.changed)
		}
		w.h.mu.Unlock()
		switch {
		case closed:
			return nil, ErrHostClosed
		case len(ids) > 0:
			return ids, nil
		}
		select {
		case <-w.signal:
		case <-w.done:
		case <-w.h.ctx.Done():
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// Close ends the watch. It is safe to call more than once.
func (w *Watch) Close() {
	w.once.Do(func() {
		w.h.mu.Lock()
		defer w.h.mu.Unlock()
		delete(w.h.watches, w)
		close(w.done)
	})
}
