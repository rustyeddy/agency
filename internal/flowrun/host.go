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
	"github.com/rustyeddy/agency/internal/workflow"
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
	// Seams for tests of the daily cap: the clock that says which day it is, and
	// the time between two looks at it. Nil and 0 mean the system's and a minute.
	clock   workflow.Clock
	capPoll time.Duration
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
	// ErrNotFailed reports a run that cannot be resumed as it is not failed.
	ErrNotFailed = errors.New("the run is not failed")

	errWatchClosed = errors.New("the watch is closed")
)

// The statuses of a hosted run that no record has.
const (
	statusWaiting = "waiting" // For an approval, or for a worker to claim a step.
	statusLost    = "lost"    // The last claim of a worker step expired.

	waitingForApproval = "approval"
	waitingForWorker   = "worker"
	waitingForCap      = "daily_cap"
)

// HostedRun is the summary of a run of a Host.
type HostedRun struct {
	RunID     string    `json:"run_id"`
	Workflow  string    `json:"workflow"`
	Version   string    `json:"workflow_version"`
	Status    string    `json:"status"` // running, waiting, lost, finished or failed.
	State     string    `json:"state"`  // Empty before the first.
	Step      uint64    `json:"step"`   // Number of the state entered last.
	StartedAt time.Time `json:"started_at"`
	Error     string    `json:"error,omitempty"`

	// WaitingFor is approval, worker or daily_cap while the status is waiting.
	WaitingFor string `json:"waiting_for,omitempty"`
	// Registered says that the workflow was registered, not of the catalog.
	Registered bool `json:"registered,omitempty"`
}

// RunDetail is a run with its content.
type RunDetail struct {
	HostedRun
	Input    json.RawMessage
	Outputs  map[string]json.RawMessage // Latest, by state.
	Approval *Approval                  // What is to be decided; nil unless waiting.
	Work     *WorkDetail                // Set while the present step is a worker's.
}

// hostLockFile is locked, in the journal directory, by the one Host of it.
const hostLockFile = "host.lock"

// Host owns the hosted runs of a journal. Its methods are safe for concurrent
// use. A journal has one host at a time.
type Host struct {
	unlock func() error // Releases the journal.
	// starting serializes the calls of StartOnce.
	starting sync.Mutex

	o       HostOptions
	journal *journal.Files  // For reading.
	steps   journal.Journal // For the step record of a decision, and for registering.
	content content.Store
	slots   chan struct{} // One for each agent step under way.
	daily   *dailyCap     // Nil without a daily cap.

	// registering makes one of several equal registrations the one that created.
	registering sync.Mutex

	ctx    context.Context // Of every run; canceled by Close.
	cancel context.CancelFunc
	calls  sync.WaitGroup // Calls that may write or start a run.
	active sync.WaitGroup // The goroutines of the runs.
	once   sync.Once      // Of Close.

	mu      sync.Mutex // Guards the fields below, and info, busy and changed of each run.
	closed  bool
	runs    map[string]*hostRun
	watches map[*Watch]struct{}
	changes uint64 // Number of changes told.
	// requests are those that began a run, by their ID.
	requests map[string]keptRequest
}

// hostRun is one run the host knows.
type hostRun struct {
	info    HostedRun
	busy    bool   // It is carried out, or being taken up.
	changed uint64 // Number of its latest change.
	capped  bool   // Its goroutine waits for the daily cap; guarded by Host.mu.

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
	fail    context.CancelCauseFunc
	failure error      // Given to fail by a decision; guarded by run.decide.
	view    sync.Mutex // Keeps an older status from replacing a newer one.
	// done is closed once the run has ended and its status says how.
	done chan struct{}
}

// OpenHost takes up the hosted runs of a journal. Those that did not finish or
// fail are carried on with. It returns an error matching durable.ErrLocked if
// the journal has another host or one of the runs has another owner.
func OpenHost(ctx context.Context, o HostOptions) (_ *Host, err error) {
	switch {
	case o.Journal == "":
		return nil, errors.New("a journal directory is required")
	case o.MaxAgents < 0:
		return nil, errors.New("the number of agents at once is negative")
	case o.MaxAgents == 0:
		o.MaxAgents = DefaultMaxAgents
	}
	daily, err := newDailyCap(o)
	if err != nil {
		return nil, err
	}
	// Before anything is read.
	unlock, err := lockHost(o.Journal)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			_ = unlock()
		}
	}()
	files, err := journal.Open(o.Journal)
	if err != nil {
		return nil, err
	}
	h := &Host{o: o, journal: files, content: content.New(filepath.Join(o.Journal, contentDir)), daily: daily,
		slots: make(chan struct{}, o.MaxAgents), runs: map[string]*hostRun{}, watches: map[*Watch]struct{}{},
		unlock: unlock, requests: map[string]keptRequest{}}
	h.ctx, h.cancel = context.WithCancel(context.WithoutCancel(ctx))
	h.steps = files
	if o.wrapJournal != nil {
		h.steps = o.wrapJournal(files)
	}

	// Every instance is taken before anything is written or called, so that a
	// second host on the journal does neither.
	opened, err := h.load(ctx)
	if err == nil {
		// Before any run is carried on with, which could call a model.
		err = h.restoreDay(ctx)
	}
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
			StartedAt: first.StartedAt, Registered: first.Registered}}
		h.runs[id] = run
		if q := first.Request; q != nil {
			h.requests[q.ID] = keptRequest{runID: id, sha256: q.SHA256}
		}
		status, err := h.recorded(run)
		if err != nil {
			h.unopened(run, err)
			continue
		}
		if status != statusRunning {
			continue
		}
		p, err := h.open(ctx, id, first)
		if errors.Is(err, durable.ErrLocked) {
			return opened, fmt.Errorf("run %s: %w", id, err)
		}
		// Read again, now that the instance is held: its owner may have ended the
		// run before it released it, and that run is not taken up.
		status, readErr := h.recorded(run)
		switch {
		case err == nil && readErr == nil && status == statusRunning:
			p.run, run.busy = run, true
			opened = append(opened, p)
			continue
		case err == nil:
			_ = p.inst.Close()
		}
		switch {
		case readErr != nil:
			h.unopened(run, readErr)
		case status == statusRunning:
			h.unopened(run, err)
		}
	}
	return opened, nil
}

// recorded takes the summary of a run from its latest record and saved state,
// and returns the status.
func (h *Host) recorded(run *hostRun) (string, error) {
	id := run.info.RunID
	// What cannot be read here is an error of Inspect, or of reopening.
	if saved, found, err := h.peek(id); err == nil && found {
		h.update(run, func(i *HostedRun) { i.State, i.Step = stateName(string(saved.State)), saved.Data.Step })
	}
	latest, _, err := latestRun(h.journal, id)
	if err != nil {
		return "", err
	}
	h.update(run, func(i *HostedRun) { i.Status, i.Error = latest.Status, latest.Error })
	return latest.Status, nil
}

// unopened lists a run that cannot be carried on with as failed. Nothing is
// written for it.
func (h *Host) unopened(run *hostRun, err error) {
	h.update(run, func(i *HostedRun) {
		i.Status, i.Error, i.WaitingFor = statusFailed, err.Error(), ""
		run.busy = false
	})
}

// options are those of one run.
func (h *Host) options() Options {
	o := Options{Catalog: h.o.Catalog, Journal: h.o.Journal, hosted: true,
		onRuntime: h.o.onRuntime, wrapJournal: h.o.wrapJournal}
	if h.daily != nil {
		o.countCall = h.daily.count
	}
	return o
}

// open prepares a saved run and takes its instance.
func (h *Host) open(ctx context.Context, runID string, first runRecord) (pending, error) {
	r, cleanup, err := prepareSaved(ctx, runID, first, h.options())
	defer cleanup() // There is no checkout to keep.
	if err != nil {
		// That the run has another owner is said first.
		if held := h.held(runID, first); held != nil {
			return pending{}, held
		}
		return pending{}, err
	}
	inst, err := r.open(runID)
	if err != nil {
		return pending{}, err
	}
	return pending{r: r, inst: inst, first: first}, nil
}

// held reports, with an error matching durable.ErrLocked, that a run that cannot
// be prepared has another owner. It writes nothing.
func (h *Host) held(runID string, first runRecord) error {
	if _, found, err := h.peek(runID); err != nil || !found {
		return nil
	}
	// The saved definition does not need the catalog.
	def, err := first.Bundle.Workflow.Compile()
	if err != nil {
		return nil
	}
	inst, err := (&runner{o: h.options(), def: def}).open(runID)
	if errors.Is(err, durable.ErrLocked) {
		return err
	}
	if err == nil {
		_ = inst.Close()
	}
	return nil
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
	if err := l.recover(id); err != nil {
		h.end(l, s, err) // It only fails, and its status says so on return.
		return nil
	}
	h.launch(l, s)
	return nil
}

func (h *Host) newLive(run *hostRun, r *runner, inst *durable.Runner[flow.Data]) *liveRun {
	l := &liveRun{run: run, r: r, inst: inst, done: make(chan struct{})}
	l.ctx, l.fail = context.WithCancelCause(h.ctx)
	r.admit = func(ctx context.Context) (func(), error) { return h.admit(ctx, run) }
	r.stepped = func() { h.refresh(l) }
	r.idle = func(ctx context.Context) error {
		s := inst.Status()
		// A decision may have been taken since the step.
		if len(s.Events) == 0 && !r.ended(s.State) &&
			!slices.ContainsFunc(s.Actions, func(a durable.PendingAction) bool { return a.Waiting || a.Lost }) {
			return fmt.Errorf("internal error: nothing left to do in state %q, which is no end state", s.State)
		}
		inst.Wait(ctx)
		return context.Cause(ctx)
	}
	r.hold = func() func() {
		run.decide.Lock()
		return run.decide.Unlock
	}
	return l
}

// recover completes an approval whose decision was recorded by a process that
// ended before it committed it.
func (l *liveRun) recover(runID string) error {
	a := adapter{r: l.r, runID: runID}
	for _, action := range l.inst.Status().Actions {
		if !action.Waiting || action.Action.Type != flow.ActionApproval {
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

// launch tells the status of a run and starts its goroutine.
func (h *Host) launch(l *liveRun, s session) {
	l.run.decide.Lock()
	l.run.live = l
	l.run.decide.Unlock()
	h.refresh(l)
	h.active.Add(1)
	go h.carry(l, s)
}

// refresh takes the summary of a run from its instance.
func (h *Host) refresh(l *liveRun) {
	l.view.Lock()
	defer l.view.Unlock()
	s := l.inst.Status()
	h.update(l.run, func(i *HostedRun) {
		i.State, i.Step, i.Error = stateName(string(s.State)), s.Data.Step, ""
		i.Status, i.WaitingFor = statusOf(s.Actions)
		// A decision or a report may be told after the run began to wait.
		if l.run.capped {
			i.Status, i.WaitingFor = statusWaiting, waitingForCap
		}
	})
}

// statusOf is the status of a run that is carried out, and what it waits for.
func statusOf(actions []durable.PendingAction) (status, waitingFor string) {
	for _, a := range actions {
		switch {
		case a.Lost:
			return statusLost, ""
		case !a.Waiting || a.Claim != nil:
		case a.Action.Type == flow.ActionWorker:
			return statusWaiting, waitingForWorker
		default:
			return statusWaiting, waitingForApproval
		}
	}
	return statusRunning, ""
}

// carry is the goroutine of a run.
func (h *Host) carry(l *liveRun, s session) {
	defer h.active.Done()
	h.end(l, s, l.r.drive(l.ctx, s.record.ID, l.inst))
}

// end finishes the session of a run that came to err, and releases its instance.
func (h *Host) end(l *liveRun, s session, err error) {
	id := s.record.ID
	defer close(l.done)

	// A decision under way ends first.
	l.run.decide.Lock()
	l.run.live = nil
	if l.failure != nil {
		err = l.failure
	}
	// A run that Close cut off has no final record, so that the next host takes
	// it up. One that had failed by then is not such a run.
	closing := err != nil && h.ctx.Err() != nil && l.failure == nil && l.r.journal.err() == nil &&
		(l.r.interrupted || errors.Is(err, context.Canceled))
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
		i.Status, i.Error, i.State, i.Step, i.WaitingFor = res.Status, res.Error, res.FinalState, step, ""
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
		h.tell(run)
	}
}

// tell notes a change for every watch. h.mu must be held.
func (h *Host) tell(run *hostRun) {
	h.changes++
	run.changed = h.changes
	for w := range h.watches {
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

// preparing is ctx, which Close cancels too. The caller calls stop.
func (h *Host) preparing(ctx context.Context) (_ context.Context, stop func()) {
	ctx, cancel := context.WithCancel(ctx)
	unhook := context.AfterFunc(h.ctx, cancel)
	return ctx, func() {
		unhook()
		cancel()
	}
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
	return h.start(ctx, h.o.Catalog.Bundles[i], false, input, nil)
}

// start begins a run of a bundle that nothing refused yet. request is that of
// StartOnce, or nil. The caller has called h.enter.
func (h *Host) start(ctx context.Context, bundle catalog.Bundle, registered bool, input json.RawMessage,
	request *requestRecord) (string, error) {
	o := h.options()
	o.Workflow, o.Input, o.registered = bundle.Workflow.ID, slices.Clone(input), registered
	ctx, stop := h.preparing(ctx)
	defer stop()
	r, cleanup, err := prepare(ctx, o, bundle, repo.Options{})
	defer cleanup() // There is no checkout to keep.
	if h.ctx.Err() != nil {
		return "", ErrHostClosed // Nothing begins once Close has.
	}
	if err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	r.request = request
	s, err := r.begin()
	if err != nil {
		return "", err
	}
	id := s.record.ID
	run := &hostRun{busy: true, info: HostedRun{RunID: id, Workflow: s.record.Workflow, Version: s.record.Version,
		Status: statusRunning, StartedAt: s.record.StartedAt.Round(0), Registered: s.record.Registered}}
	if err := r.openNew(&s); err != nil {
		r.runtime.FinishRun(id)
		// The record keeps the request, so a repeated one must find the run.
		if request != nil {
			run.busy, run.info.Status, run.info.Error = false, statusFailed, err.Error()
			h.add(run, request)
			return id, err // For StartOnce, it began and failed.
		}
		return "", err
	}
	if s.openErr != nil {
		res, err := r.conclude(context.Background(), s, s.openErr)
		if s.instance != nil {
			_ = s.instance.Close()
		}
		r.runtime.FinishRun(id)
		run.busy, run.info.Status, run.info.Error = false, res.Status, res.Error
		h.add(run, request)
		return id, err
	}
	l := h.newLive(run, r, s.instance)
	h.add(run, request)
	h.launch(l, s)
	return id, nil
}

// add makes a new run known, and the request that began it, if one did.
func (h *Host) add(run *hostRun, request *requestRecord) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.runs[run.info.RunID] = run
	if request != nil {
		h.requests[request.ID] = keptRequest{runID: run.info.RunID, sha256: request.SHA256}
	}
	h.tell(run)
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
	first, err := readFirst(h.journal, runID)
	if err != nil {
		return none, err
	}
	values := &runner{content: h.content, inputStored: first.InputStored}
	info, saved, err := h.snapshot(run, runID)
	if err != nil {
		return none, fmt.Errorf("run %s: %w", runID, err)
	}
	d := RunDetail{HostedRun: info}
	// All that changes as a run goes on is taken from the one saved state, which
	// may be ahead of the summary.
	d.State, d.Step = stateName(string(saved.State)), saved.Data.Step
	_, req, waiting, err := waitingAction(saved.Actions)
	if err != nil {
		return none, fmt.Errorf("run %s: %w", runID, err)
	}
	switch {
	case d.WaitingFor == waitingForCap: // The saved state does not know of it.
	case d.Status == statusRunning, d.Status == statusWaiting, d.Status == statusLost:
		d.Status, d.WaitingFor = statusOf(saved.Actions)
	}
	if d.Work, err = workDetail(saved.Actions); err != nil {
		return none, fmt.Errorf("run %s: %w", runID, err)
	}
	d.Input, d.Outputs, err = values.values(flow.Request{Input: first.Input, Outputs: maps.Clone(saved.Data.Outputs)})
	if err != nil {
		return none, fmt.Errorf("run %s: %w", runID, err)
	}
	if d.Outputs == nil {
		d.Outputs = map[string]json.RawMessage{}
	}
	if d.Status != statusWaiting || !waiting {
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

// snapshot returns the summary and saved state of a run, read while the summary
// did not change.
func (h *Host) snapshot(run *hostRun, runID string) (HostedRun, durable.Saved[flow.Data], error) {
	for {
		h.mu.Lock()
		info, changed := run.info, run.changed
		h.mu.Unlock()
		saved, _, err := h.peek(runID)
		h.mu.Lock()
		same := run.changed == changed
		h.mu.Unlock()
		if same || err != nil {
			return info, saved, err
		}
	}
}

// workDetail describes the unfinished worker step, or is nil.
func workDetail(actions []durable.PendingAction) (*WorkDetail, error) {
	i := slices.IndexFunc(actions, func(a durable.PendingAction) bool { return a.Action.Type == flow.ActionWorker })
	if i < 0 {
		return nil, nil
	}
	a := actions[i]
	var req flow.Request
	if err := json.Unmarshal(a.Action.Data, &req); err != nil {
		return nil, fmt.Errorf("internal error: request of action %q: %w", a.ID, err)
	}
	d := &WorkDetail{Name: req.Name, State: req.State, Step: req.Step, Outcomes: req.Outcomes,
		Attempts: a.Attempts, Lost: a.Lost, Settlements: a.Settlements}
	if c := a.Claim; c != nil {
		d.Worker, d.Expires = c.Worker, c.Expires
	}
	return d, nil
}

// waitingAction is the approval that waits, if one does.
func waitingAction(actions []durable.PendingAction) (durable.PendingAction, flow.Request, bool, error) {
	var req flow.Request
	i := slices.IndexFunc(actions, func(a durable.PendingAction) bool {
		return a.Waiting && a.Action.Type == flow.ActionApproval
	})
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

	// The approval that waits at the step, if one does.
	l := run.live
	var action durable.PendingAction
	var req flow.Request
	waiting := false
	if l != nil && l.failure == nil {
		if action, req, waiting, err = waitingAction(l.inst.Status().Actions); err != nil {
			return err
		}
		waiting = waiting && req.Step == step
	}
	// fail ends the run with the error of its decision.
	fail := func(err error) error {
		err = fmt.Errorf("step %d (%s): %w", req.Step, req.State, err)
		l.failure = err
		l.fail(err)
		return err
	}

	// The step record tells what was decided, however long ago.
	var rec stepRecord
	last, err := h.steps.Latest("step", stepID(runID, step))
	if err == nil {
		err = json.Unmarshal(last.Payload, &rec)
	}
	switch {
	case errors.Is(err, journal.ErrNotFound):
	case err != nil:
		err = fmt.Errorf("journal: %w", err)
		if waiting && slices.Contains(req.Outcomes, d.Outcome) {
			return fail(err)
		}
		return err
	case rec.Kind == kindApproval && rec.Status == stepSucceeded:
		if rec.Outcome == d.Outcome && rec.Reason != nil && *rec.Reason == d.Reason {
			return nil
		}
		return fmt.Errorf("%w: run %s, step %d", ErrDecided, runID, step)
	}

	if !waiting {
		return fmt.Errorf("%w: run %s, step %d", ErrNotWaiting, runID, step)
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
		return fail(err)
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
		return fmt.Errorf("run %s: %w: there is nothing to resume", runID, ErrNotFailed)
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
	ctx, stop := h.preparing(ctx)
	defer stop()
	p, err := h.open(ctx, runID, first)
	if h.ctx.Err() != nil {
		if err == nil {
			_ = p.inst.Close()
		}
		return ErrHostClosed // Nothing begins once Close has.
	}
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
		_ = h.unlock() // Nothing is written from here on.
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

	// seen is the number of the last change told, so that a watch that is not
	// read holds nothing more, however many runs change. Guarded by h.mu.
	seen uint64
}

// Watch returns a Watch of the changes from now on. Close it when it is no longer
// read.
func (h *Host) Watch() *Watch {
	w := &Watch{h: h, signal: make(chan struct{}, 1), done: make(chan struct{})}
	h.mu.Lock()
	defer h.mu.Unlock()
	w.seen = h.changes
	h.watches[w] = struct{}{}
	return w
}

// Next waits until runs changed and returns their IDs, sorted.
func (w *Watch) Next(ctx context.Context) ([]string, error) {
	for {
		w.h.mu.Lock()
		closed := w.h.closed
		var ids []string
		if !closed && w.seen != w.h.changes {
			for id, run := range w.h.runs {
				if run.changed > w.seen {
					ids = append(ids, id)
				}
			}
			slices.Sort(ids)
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
		if !closed {
			w.seen = w.h.changes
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
