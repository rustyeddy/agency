package engine

import (
	"context"
	"errors"
	"fmt"
	"sync"
)

// Handler processes one event delivered by a [Dispatcher]. It receives the
// context given to [Dispatcher.Run] and must return when that context is
// cancelled, because the dispatcher cannot interrupt it. A non-nil error
// while the dispatcher is running fails the target.
//
// A handler must not synchronously call a blocking [Dispatcher.Emit] on the
// dispatcher that called it: room in a full queue may depend on that handler
// returning. The dispatcher does not recover from handler panics.
type Handler func(context.Context, Event) error

// DeliveryFailure records the delivery that failed a target.
type DeliveryFailure struct {
	// EventID is the ID of the event whose handler returned the error.
	EventID string

	// Err is the error the handler returned.
	Err error
}

// DispatchReport describes the work a [Dispatcher] did not complete.
type DispatchReport struct {
	// Failures holds the first handler failure of each failed target.
	Failures map[string]DeliveryFailure

	// Undelivered counts, by target, the accepted events for which a handler
	// call never began. Targets with none are omitted. An event whose handler
	// returned an error is not counted.
	Undelivered map[string]int
}

var (
	// ErrUnknownTarget reports an event for a target with no handler.
	ErrUnknownTarget = errors.New("engine: unknown target")

	// ErrTargetFailed reports an event for a target whose handler has failed.
	ErrTargetFailed = errors.New("engine: target failed")

	// ErrDispatcherNotRunning reports an emission before [Dispatcher.Run] has
	// opened admission.
	ErrDispatcherNotRunning = errors.New("engine: dispatcher not running")

	// ErrDispatcherStopped reports an emission after shutdown began.
	ErrDispatcherStopped = errors.New("engine: dispatcher stopped")
)

// Dispatcher delivers events in memory to the handler registered for their
// target. Calls for one target are serialized, in the order their events were
// accepted; different targets run concurrently. Nothing is persisted.
//
// A Dispatcher is used once: subscribe the handlers, call Run, and emit events
// after [Dispatcher.Ready] is closed. Its methods are safe for concurrent use.
// Create one with [NewDispatcher].
type Dispatcher struct {
	capacity int
	ready    chan struct{} // closed, never sent on

	// mu guards the fields below and those of every dispatchTarget. It is
	// never held while waiting or while calling a handler.
	mu      sync.Mutex
	targets map[string]*dispatchTarget
	started bool // Run has been called

	// done is the Done channel of Run's context. It is nil before Run, and
	// stays nil if that context can never be cancelled.
	done    <-chan struct{}
	stopped bool
}

type dispatchTarget struct {
	handler Handler

	// queue is sent to only with mu held, and is never closed.
	queue chan Event

	// space is closed, never sent on, to wake all producers waiting on a full
	// queue. It is nil when none are waiting.
	space chan struct{}

	accepted int // events enqueued
	invoked  int // handler calls begun
	failure  *DeliveryFailure
}

// wake releases the producers waiting on t. The dispatcher's mu must be held.
func (t *dispatchTarget) wake() {
	if t.space != nil {
		close(t.space)
		t.space = nil
	}
}

// NewDispatcher returns a dispatcher that holds at most queueCapacity waiting
// events per target, in addition to the one its handler is processing. It
// returns an error if queueCapacity is not positive.
func NewDispatcher(queueCapacity int) (*Dispatcher, error) {
	if queueCapacity <= 0 {
		return nil, fmt.Errorf("engine: queue capacity %d is not positive", queueCapacity)
	}
	return &Dispatcher{
		capacity: queueCapacity,
		ready:    make(chan struct{}),
		targets:  make(map[string]*dispatchTarget),
	}, nil
}

// Subscribe registers the handler for a target. Each target has one handler,
// and all registrations must happen before [Dispatcher.Run].
func (d *Dispatcher) Subscribe(target string, handler Handler) error {
	if target == "" {
		return errors.New("engine: subscribe: empty target")
	}
	if handler == nil {
		return fmt.Errorf("engine: subscribe target %q: nil handler", target)
	}

	d.mu.Lock()
	defer d.mu.Unlock()
	if d.started {
		return fmt.Errorf("engine: subscribe target %q: dispatcher already run", target)
	}
	if _, ok := d.targets[target]; ok {
		return fmt.Errorf("engine: subscribe target %q: already subscribed", target)
	}
	d.targets[target] = &dispatchTarget{handler: handler, queue: make(chan Event, d.capacity)}
	return nil
}

// Ready returns a channel that is closed once [Dispatcher.Run] accepts events.
// It is never closed if the context given to Run is already cancelled.
func (d *Dispatcher) Ready() <-chan struct{} {
	return d.ready
}

// Emit queues an event for the handler of event.Target. A nil error means the
// event was accepted, not that it was or will be handled. Event.Data is copied,
// so the caller may reuse it after Emit returns.
//
// While the target's queue is full, Emit waits until there is room, ctx is
// cancelled, the dispatcher stops or the target fails. Cancelling ctx after
// Emit has returned does not withdraw the event.
//
// Errors match [ErrDispatcherNotRunning], [ErrDispatcherStopped],
// [ErrUnknownTarget], [ErrTargetFailed] or ctx.Err() with [errors.Is].
func (d *Dispatcher) Emit(ctx context.Context, event Event) error {
	for {
		space, stop, err := d.admit(ctx, event)
		if err != nil || space == nil {
			return err
		}
		select {
		case <-space:
		case <-ctx.Done():
		case <-stop:
		}
	}
}

// admit makes one attempt to enqueue an event. If the queue is full it returns
// the channels to wait on before trying again; otherwise space is nil.
func (d *Dispatcher) admit(ctx context.Context, event Event) (space, stop <-chan struct{}, err error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	if !d.started {
		return nil, nil, ErrDispatcherNotRunning
	}
	if d.stopped || d.runDone() {
		return nil, nil, ErrDispatcherStopped
	}
	t, ok := d.targets[event.Target]
	if !ok {
		return nil, nil, fmt.Errorf("%w: %q", ErrUnknownTarget, event.Target)
	}
	if t.failure != nil {
		return nil, nil, fmt.Errorf("%w: %q", ErrTargetFailed, event.Target)
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, fmt.Errorf("engine: emit to target %q: %w", event.Target, err)
	}

	// Only admit sends, with mu held, so a send with room cannot block.
	if len(t.queue) < cap(t.queue) {
		queued := copyEvent(event)
		// Copying a large payload takes time: either context may have been
		// cancelled meanwhile.
		if d.runDone() {
			return nil, nil, ErrDispatcherStopped
		}
		if err := ctx.Err(); err != nil {
			return nil, nil, fmt.Errorf("engine: emit to target %q: %w", event.Target, err)
		}
		t.queue <- queued
		t.accepted++
		return nil, nil, nil
	}
	if t.space == nil {
		t.space = make(chan struct{})
	}
	return t.space, d.done, nil
}

// runDone reports whether Run's context has been cancelled. The dispatcher's mu
// must be held.
func (d *Dispatcher) runDone() bool {
	select {
	case <-d.done:
		return true
	default:
		return false
	}
}

// Run delivers events until ctx is cancelled. It then stops accepting events,
// waits for the handlers in progress to return, and reports the failures and
// the accepted events that were never handled, with a nil error. A failed
// target does not end Run.
//
// Run returns an error only if it has already been called.
func (d *Dispatcher) Run(ctx context.Context) (DispatchReport, error) {
	var workers sync.WaitGroup

	d.mu.Lock()
	if d.started {
		d.mu.Unlock()
		return DispatchReport{}, errors.New("engine: dispatcher already run")
	}
	done := ctx.Done()
	d.started, d.done = true, done
	for _, t := range d.targets {
		workers.Go(func() { d.work(ctx, t) })
	}
	if ctx.Err() == nil {
		close(d.ready)
	}
	d.mu.Unlock()

	<-done

	d.mu.Lock()
	d.stopped = true
	d.mu.Unlock()
	workers.Wait()

	d.mu.Lock()
	defer d.mu.Unlock()
	report := DispatchReport{
		Failures:    make(map[string]DeliveryFailure),
		Undelivered: make(map[string]int),
	}
	for name, t := range d.targets {
		if t.failure != nil {
			report.Failures[name] = *t.failure
		}
		if n := t.accepted - t.invoked; n > 0 {
			report.Undelivered[name] = n
		}
	}
	return report, nil
}

// work delivers the events of one target until ctx is cancelled or the target
// fails.
func (d *Dispatcher) work(ctx context.Context, t *dispatchTarget) {
	for {
		select {
		case <-ctx.Done():
			return
		case event := <-t.queue:
			if !d.claim(ctx, t) {
				return
			}
			// Read the ID first: the handler owns the event it is given.
			id := event.ID
			if err := t.handler(ctx, event); err != nil {
				// Decide this as the handler returns, not once mu is held:
				// shutdown during that wait must not discard the failure.
				if ctx.Err() == nil {
					d.fail(t, DeliveryFailure{EventID: id, Err: err})
				}
				// Either the target has failed or the dispatcher is stopping.
				return
			}
		}
	}
}

// claim records that a handler call is about to begin for a dequeued event,
// unless the dispatcher is stopping. It also wakes producers, since the queue
// has room.
func (d *Dispatcher) claim(ctx context.Context, t *dispatchTarget) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	t.wake()
	if ctx.Err() != nil || t.failure != nil {
		return false
	}
	t.invoked++
	return true
}

// fail fails a target and wakes its producers.
func (d *Dispatcher) fail(t *dispatchTarget, failure DeliveryFailure) {
	d.mu.Lock()
	defer d.mu.Unlock()
	t.failure = &failure
	t.wake()
}
