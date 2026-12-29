package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
)

// Result is the outcome of an executed action, delivered back to the target as
// an event. An empty Type means there is no result event.
type Result struct {
	Type EventType
	Data json.RawMessage
}

// Executor performs one scheduled action. It must return when its context is
// cancelled, because the runtime cannot interrupt it. An expected operational
// failure, such as a refused connection, belongs in the [Result]; an error means
// the action could not be carried out, and produces no result event. The runtime
// does not recover from executor panics.
type Executor func(context.Context, ScheduledAction) (Result, error)

// Handling describes how a [Runtime] processed one event.
type Handling struct {
	// Event is the event that was processed.
	Event Event

	// Handled reports whether a transition matched the event.
	Handled bool

	// Actions are the actions scheduled by the committed decision.
	Actions []ScheduledAction

	// Err is the error that failed the target, or nil.
	Err error
}

// ActionFailure records an action whose executor returned an error, or whose
// result event could not be emitted.
type ActionFailure struct {
	Action ScheduledAction
	Err    error
}

// RuntimeReport describes the work a [Runtime] did not complete.
type RuntimeReport struct {
	// Dispatch reports failed targets and undelivered events.
	Dispatch DispatchReport

	// Unhandled counts, by target, the events that matched no transition.
	Unhandled map[string]int

	// ActionFailures lists the failed actions, including those that failed
	// because of shutdown.
	ActionFailures []ActionFailure

	// Abandoned counts, by target, the committed actions whose executor call
	// never began.
	Abandoned map[string]int

	// UndeliveredExpiries counts, by target, the timer expiries that could not
	// be emitted.
	UndeliveredExpiries map[string]int
}

// Runtime runs machines in memory: it delivers events to them, commits their
// decisions, executes the actions and routes the results back as events. Nothing
// is persisted, and nothing is retried.
//
// Each target's executor actions run one at a time, in submission order, apart
// from the handling of events, so a slow action delays only the later actions of
// its own target. The queue of waiting actions has no bound.
//
// Timer actions do not go through that queue, so a slow executor cannot delay a
// timeout or its cancellation. A timer action therefore takes effect when its
// decision is committed, possibly before executor actions listed ahead of it
// have started.
//
// A Runtime is used once: register the executors and attach the machines, call
// Run, and emit events after [Runtime.Ready] is closed. Its methods are safe for
// concurrent use. Create one with [NewRuntime].
type Runtime struct {
	clock      Clock
	dispatcher *Dispatcher
	timers     *Timers

	// mu guards the fields below. executors, queues and observer do not change
	// once started, so they are then read without it. It is never held while
	// calling application code.
	mu          sync.Mutex
	started     bool
	executors   map[string]Executor
	queues      map[string]*actionQueue
	observer    func(Handling)
	unhandled   map[string]int
	failures    []ActionFailure
	undelivered map[string]int // timer expiries
}

// actionQueue holds the actions of one target that are waiting to be executed.
// It is unbounded so that the handler never blocks: a handler waiting for room
// here could deadlock with an executor result waiting for room in the
// dispatcher.
type actionQueue struct {
	mu     sync.Mutex
	items  []ScheduledAction
	signal chan struct{} // capacity 1: items may have been added
}

func (q *actionQueue) push(a ScheduledAction) {
	q.mu.Lock()
	q.items = append(q.items, a)
	q.mu.Unlock()
	select {
	case q.signal <- struct{}{}:
	default:
	}
}

func (q *actionQueue) pop() (ScheduledAction, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.items) == 0 {
		return ScheduledAction{}, false
	}
	a := q.items[0]
	q.items[0] = ScheduledAction{}
	q.items = q.items[1:]
	return a, true
}

func (q *actionQueue) len() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.items)
}

// NewRuntime returns a runtime whose event queues hold queueCapacity waiting
// events per target, as for [NewDispatcher]. A nil clock means [SystemClock].
func NewRuntime(queueCapacity int, clock Clock) (*Runtime, error) {
	if clock == nil {
		clock = SystemClock{}
	}
	dispatcher, err := NewDispatcher(queueCapacity)
	if err != nil {
		return nil, err
	}
	r := &Runtime{
		clock:       clock,
		dispatcher:  dispatcher,
		executors:   make(map[string]Executor),
		queues:      make(map[string]*actionQueue),
		unhandled:   make(map[string]int),
		undelivered: make(map[string]int),
	}
	r.timers, err = NewTimers(clock, r.expire)
	if err != nil {
		return nil, err
	}
	return r, nil
}

// Register sets the executor for an action type. Each type has one, registered
// before [Runtime.Run]. The timer action types are reserved.
func (r *Runtime) Register(actionType string, ex Executor) error {
	switch {
	case actionType == "":
		return errors.New("engine: register: empty action type")
	case actionType == ActionStartTimer || actionType == ActionCancelTimer:
		return fmt.Errorf("engine: register action %q: reserved type", actionType)
	case ex == nil:
		return fmt.Errorf("engine: register action %q: nil executor", actionType)
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.started {
		return fmt.Errorf("engine: register action %q: runtime already run", actionType)
	}
	if _, ok := r.executors[actionType]; ok {
		return fmt.Errorf("engine: register action %q: already registered", actionType)
	}
	r.executors[actionType] = ex
	return nil
}

// Attach makes m the machine of a target. It must be called before
// [Runtime.Run], and a machine can be attached only once, to one runtime. The
// runtime owns m until Run returns: the caller must not use it meanwhile.
//
// An event that matches no transition is counted and ignored. A decision error,
// an action that cannot be scheduled or a commit error fails the target, and
// nothing from that decision runs.
func Attach[C any](r *Runtime, target string, m *Machine[C]) error {
	if m == nil {
		return fmt.Errorf("engine: attach target %q: nil machine", target)
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.started {
		return fmt.Errorf("engine: attach target %q: runtime already run", target)
	}
	// Claimed on the machine itself, because another runtime may be attaching it.
	if !m.attached.CompareAndSwap(false, true) {
		return fmt.Errorf("engine: attach target %q: machine already attached", target)
	}
	q := &actionQueue{signal: make(chan struct{}, 1)}
	err := r.dispatcher.Subscribe(target, func(_ context.Context, e Event) error {
		return handleEvent(r, q, m, e)
	})
	if err != nil {
		m.attached.Store(false)
		return err
	}
	r.queues[target] = q
	return nil
}

// Observe sets a function that is told how each event was processed. There is at
// most one, set before [Runtime.Run]. It is called while the event's target is
// being handled, so it must not block or call [Runtime.Emit].
func (r *Runtime) Observe(fn func(Handling)) error {
	if fn == nil {
		return errors.New("engine: observe: nil function")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.started {
		return errors.New("engine: observe: runtime already run")
	}
	if r.observer != nil {
		return errors.New("engine: observe: already observed")
	}
	r.observer = fn
	return nil
}

// Ready returns a channel that is closed once the runtime accepts events, as for
// [Dispatcher.Ready].
func (r *Runtime) Ready() <-chan struct{} {
	return r.dispatcher.Ready()
}

// Emit queues an event for the machine of event.Target, as for
// [Dispatcher.Emit].
func (r *Runtime) Emit(ctx context.Context, event Event) error {
	return r.dispatcher.Emit(ctx, event)
}

// Run processes events and executes actions until ctx is cancelled. It then
// waits for the handlers and executors in progress, drops the pending timers and
// reports the work not completed, with a nil error.
//
// Run returns an error only if it has already been called.
func (r *Runtime) Run(ctx context.Context) (RuntimeReport, error) {
	r.mu.Lock()
	if r.started {
		r.mu.Unlock()
		return RuntimeReport{}, errors.New("engine: runtime already run")
	}
	r.started = true
	r.mu.Unlock()

	var workers sync.WaitGroup
	for _, q := range r.queues {
		workers.Go(func() { r.work(ctx, q) })
	}
	dispatch, err := r.dispatcher.Run(ctx)
	if err != nil {
		return RuntimeReport{}, err
	}
	workers.Wait()
	r.timers.Close()

	r.mu.Lock()
	defer r.mu.Unlock()
	report := RuntimeReport{
		Dispatch:            dispatch,
		Unhandled:           maps.Clone(r.unhandled),
		ActionFailures:      slices.Clone(r.failures),
		Abandoned:           make(map[string]int),
		UndeliveredExpiries: maps.Clone(r.undelivered),
	}
	for target, q := range r.queues {
		if n := q.len(); n > 0 {
			report.Abandoned[target] = n
		}
	}
	return report, nil
}

// handleEvent decides and commits one event, then schedules its actions.
func handleEvent[C any](r *Runtime, q *actionQueue, m *Machine[C], e Event) error {
	decision, err := m.Decide(e, m.Snapshot().Revision)
	if err != nil {
		r.notify(Handling{Event: e, Err: err})
		return err
	}
	if !decision.Handled {
		r.mu.Lock()
		r.unhandled[e.Target]++
		r.mu.Unlock()
		r.notify(Handling{Event: e})
		return nil
	}

	// Every action is checked before the commit, so that a decision either
	// takes effect as a whole or not at all.
	timers, err := r.validate(decision.Actions)
	if err == nil {
		err = m.Commit(decision)
	}
	if err != nil {
		r.notify(Handling{Event: e, Handled: true, Err: err})
		return err
	}

	revision := decision.BaseRevision + 1
	scheduled := make([]ScheduledAction, len(decision.Actions))
	for i, action := range decision.Actions {
		a := ScheduledAction{
			ID:      fmt.Sprintf("%s/%d/%d", e.Target, revision, i),
			Target:  e.Target,
			CauseID: e.ID,
			Action:  action,
		}
		// The observer's copy is made before an executor can see the action.
		scheduled[i] = copyScheduled(a)

		var err error
		switch action.Type {
		case ActionStartTimer:
			err = r.timers.Start(a.Target, timers[i].Name, timers[i].Generation, timers[i].Deadline)
		case ActionCancelTimer:
			err = r.timers.Cancel(a.Target, timers[i].Name, timers[i].Generation)
		default:
			q.push(a)
		}
		if err != nil {
			r.fail(a, err)
		}
	}
	r.notify(Handling{Event: e, Handled: true, Actions: scheduled})
	return nil
}

// validate checks that every action can be scheduled. It returns the parameters
// of the timer actions, at their indexes.
func (r *Runtime) validate(actions []Action) ([]TimerExpiry, error) {
	timers := make([]TimerExpiry, len(actions))
	for i, a := range actions {
		switch a.Type {
		case ActionStartTimer, ActionCancelTimer:
			p, err := decodeTimer(a.Data)
			if err == nil && a.Type == ActionStartTimer {
				if p.Deadline.IsZero() {
					err = errors.New("zero deadline")
				} else {
					// Some timestamps decode but cannot be encoded again, as
					// Timers.Start must do for the expiry.
					_, err = json.Marshal(p)
				}
			}
			if err != nil {
				return nil, fmt.Errorf("engine: action %d (%q): %w", i, a.Type, err)
			}
			timers[i] = p
		default:
			if _, ok := r.executors[a.Type]; !ok {
				return nil, fmt.Errorf("engine: action %d (%q): no executor registered", i, a.Type)
			}
		}
	}
	return timers, nil
}

func (r *Runtime) notify(h Handling) {
	if r.observer == nil {
		return
	}
	h.Event = copyEvent(h.Event)
	r.observer(h)
}

// work executes the actions of one target, in order, until ctx is cancelled.
func (r *Runtime) work(ctx context.Context, q *actionQueue) {
	for ctx.Err() == nil {
		a, ok := q.pop()
		if !ok {
			select {
			case <-q.signal:
			case <-ctx.Done():
			}
			continue
		}
		if !r.execute(ctx, a) {
			q.push(a) // never begun, so counted as abandoned
		}
	}
}

// execute performs one action and emits its result. It reports false, without
// calling the executor, if ctx is cancelled.
func (r *Runtime) execute(ctx context.Context, a ScheduledAction) bool {
	ex, arg := r.executors[a.Action.Type], copyScheduled(a)
	// Checked last: shutdown may have begun since the action was queued or
	// while it was being taken and copied.
	if ctx.Err() != nil {
		return false
	}
	result, err := ex(ctx, arg)
	if err != nil {
		r.fail(a, err)
		return true
	}
	if result.Type == "" {
		return true
	}
	err = r.dispatcher.Emit(ctx, Event{
		ID:        a.ID + "/result",
		Type:      result.Type,
		Source:    a.Action.Type,
		Target:    a.Target,
		Timestamp: r.clock.Now(),
		CauseID:   a.ID,
		Data:      result.Data,
	})
	if err != nil {
		r.fail(a, fmt.Errorf("engine: emit result of action %q: %w", a.ID, err))
	}
	return true
}

func (r *Runtime) fail(a ScheduledAction, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.failures = append(r.failures, ActionFailure{Action: a, Err: err})
}

// expire emits a timer expiry. ctx is the timer's, so an expiry withdrawn by
// cancellation is not counted.
func (r *Runtime) expire(ctx context.Context, e Event) error {
	err := r.dispatcher.Emit(ctx, e)
	if err != nil && ctx.Err() == nil {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.undelivered[e.Target]++
	}
	return err
}

func copyScheduled(a ScheduledAction) ScheduledAction {
	a.Action = copyActions([]Action{a.Action})[0]
	return a
}
