package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"
)

// Clock tells the time and raises alarms. A test can supply one that it
// advances itself. Its methods must be safe for concurrent use.
type Clock interface {
	// Now returns the current time.
	Now() time.Time

	// Alarm returns a channel that receives once the clock reaches deadline,
	// immediately if it already has, and a function that releases the alarm.
	// Alarm must not call back into the [Timers] using the clock.
	Alarm(deadline time.Time) (fired <-chan time.Time, stop func())
}

// SystemClock is the [Clock] of the operating system.
type SystemClock struct{}

// Now returns [time.Now].
func (SystemClock) Now() time.Time { return time.Now() }

// Alarm sets a [time.Timer] for the time remaining until deadline.
func (SystemClock) Alarm(deadline time.Time) (<-chan time.Time, func()) {
	t := time.NewTimer(time.Until(deadline))
	return t.C, func() { t.Stop() }
}

// TimerExpired is the type of the event a timer sends when it expires.
const TimerExpired EventType = "timer.expired"

// The action types a [Runtime] applies to its timers.
const (
	ActionStartTimer  = "timer.start"
	ActionCancelTimer = "timer.cancel"
)

// TimerExpiry is the payload of a [TimerExpired] event.
type TimerExpiry struct {
	Name       string    `json:"name"`
	Generation uint64    `json:"generation"`
	Deadline   time.Time `json:"deadline"`
}

type timerCancellation struct {
	Name       string `json:"name"`
	Generation uint64 `json:"generation"`
}

// StartTimer returns the action that starts a generation of the named timer of
// the requesting target. If the parameters cannot be encoded, the action has no
// Data and a [Runtime] rejects it.
func StartTimer(name string, generation uint64, deadline time.Time) Action {
	return timerAction(ActionStartTimer, TimerExpiry{Name: name, Generation: generation, Deadline: deadline})
}

// CancelTimer returns the action that cancels a generation of the named timer of
// the requesting target.
func CancelTimer(name string, generation uint64) Action {
	return timerAction(ActionCancelTimer, timerCancellation{Name: name, Generation: generation})
}

func timerAction(typ string, params any) Action {
	data, err := json.Marshal(params)
	if err != nil {
		data = nil
	}
	return Action{Type: typ, Data: data}
}

// DecodeTimerExpiry returns the payload of a [TimerExpired] event. It returns an
// error for an event of another type or a malformed payload. A guard can use it
// to ignore a stale expiry.
func DecodeTimerExpiry(e Event) (TimerExpiry, error) {
	if e.Type != TimerExpired {
		return TimerExpiry{}, fmt.Errorf("engine: event type %q is not %q", e.Type, TimerExpired)
	}
	p, err := decodeTimer(e.Data)
	if err == nil && p.Deadline.IsZero() {
		err = errors.New("zero deadline")
	}
	if err != nil {
		return TimerExpiry{}, fmt.Errorf("engine: malformed %s payload: %w", TimerExpired, err)
	}
	return p, nil
}

// DecodeTimerAction returns the parameters of an [ActionStartTimer] or
// [ActionCancelTimer] action. It returns an error for an action of another type,
// malformed parameters, or a start whose deadline is zero or cannot be encoded
// again. A cancellation needs no deadline.
func DecodeTimerAction(a Action) (TimerExpiry, error) {
	if a.Type != ActionStartTimer && a.Type != ActionCancelTimer {
		return TimerExpiry{}, fmt.Errorf("engine: action type %q is not a timer action", a.Type)
	}
	p, err := decodeTimer(a.Data)
	if err == nil && a.Type == ActionStartTimer {
		if p.Deadline.IsZero() {
			err = errors.New("zero deadline")
		} else {
			// Some timestamps decode but cannot be encoded again, as is
			// necessary for the expiry.
			_, err = json.Marshal(p)
		}
	}
	if err != nil {
		return TimerExpiry{}, err
	}
	return p, nil
}

// decodeTimer decodes the parameters common to timer actions and expiries.
func decodeTimer(data []byte) (TimerExpiry, error) {
	var p TimerExpiry
	if err := json.Unmarshal(data, &p); err != nil {
		return TimerExpiry{}, err
	}
	if p.Name == "" {
		return TimerExpiry{}, errors.New("empty timer name")
	}
	if p.Generation == 0 {
		return TimerExpiry{}, errors.New("timer generation 0")
	}
	return p, nil
}

// ErrTimersStopped reports a call after [Timers.Close].
var ErrTimersStopped = errors.New("engine: timers stopped")

// Timers runs named timers in memory. A timer is identified by its target and
// name. The caller numbers its generations, starting above 0: starting a higher
// generation resets the timer, and a generation that is repeated, older or
// already cancelled never arms it. A record of each timer is kept for the life
// of the service. Nothing is persisted.
//
// An expiry that emit has accepted cannot be withdrawn, so it carries its
// generation for the receiver to check. The methods are safe for concurrent
// use. Create one with [NewTimers].
type Timers struct {
	clock Clock
	emit  func(context.Context, Event) error

	mu      sync.Mutex
	timers  map[timerKey]*timerState
	closed  bool
	waiting sync.WaitGroup
}

type timerKey struct {
	target, name string
}

type timerState struct {
	latest    uint64              // highest generation started
	cancel    context.CancelFunc  // cancels latest; nil if none was started
	cancelled map[uint64]struct{} // generations above latest, cancelled early
}

// NewTimers returns a timer service that passes each expiry to emit. A nil clock
// means [SystemClock].
//
// The context given to emit is cancelled when the timer is cancelled, reset or
// closed, and emit must then return. The service ignores the error from emit, so
// emit should report it. emit must not call [Timers.Close].
func NewTimers(clock Clock, emit func(context.Context, Event) error) (*Timers, error) {
	if emit == nil {
		return nil, errors.New("engine: nil emit function")
	}
	if clock == nil {
		clock = SystemClock{}
	}
	return &Timers{clock: clock, emit: emit, timers: make(map[timerKey]*timerState)}, nil
}

// Start arms a generation of a timer to expire at deadline, replacing an older
// generation. It does nothing if the generation is not above the latest one
// started, or was cancelled. It never blocks on emit.
func (t *Timers) Start(target, name string, generation uint64, deadline time.Time) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return ErrTimersStopped
	}
	if err := checkTimer(target, name, generation); err != nil {
		return err
	}
	if deadline.IsZero() {
		return fmt.Errorf("engine: timer %q of target %q: zero deadline", name, target)
	}
	s := t.state(target, name)
	if generation <= s.latest {
		return nil
	}
	if _, ok := s.cancelled[generation]; ok {
		return nil
	}
	// Encoded only now, so that an ignored start never fails, and before any
	// change, so that a failed one leaves the older generation armed.
	payload, err := json.Marshal(TimerExpiry{Name: name, Generation: generation, Deadline: deadline})
	if err != nil {
		return fmt.Errorf("engine: timer %q of target %q: %w", name, target, err)
	}
	if s.cancel != nil {
		s.cancel()
	}
	s.latest = generation
	for g := range s.cancelled {
		if g <= generation {
			delete(s.cancelled, g)
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	s.cancel = cancel
	fired, stop := t.clock.Alarm(deadline)
	event := Event{
		ID:     fmt.Sprintf("%s/timer/%s/%d", target, name, generation),
		Type:   TimerExpired,
		Source: "timer",
		Target: target,
		Data:   payload,
	}
	t.waiting.Go(func() {
		defer cancel()
		defer stop()
		select {
		case <-ctx.Done():
			return
		case <-fired:
		}
		if ctx.Err() != nil {
			return
		}
		event.Timestamp = t.clock.Now()
		// The error is for emit to report.
		_ = t.emit(ctx, event)
	})
	return nil
}

// Cancel cancels one generation of a timer, whether or not it has been started.
// No other generation is affected. It also withdraws an expiry still waiting in
// emit. It never blocks on emit.
func (t *Timers) Cancel(target, name string, generation uint64) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return ErrTimersStopped
	}
	if err := checkTimer(target, name, generation); err != nil {
		return err
	}
	s := t.state(target, name)
	switch {
	case generation == s.latest:
		s.cancel()
	case generation > s.latest:
		if s.cancelled == nil {
			s.cancelled = make(map[uint64]struct{})
		}
		s.cancelled[generation] = struct{}{}
	}
	return nil
}

// Close cancels every timer and waits for their goroutines, including calls to
// emit in progress. It is safe to call more than once.
func (t *Timers) Close() {
	t.mu.Lock()
	t.closed = true
	for _, s := range t.timers {
		if s.cancel != nil {
			s.cancel()
		}
	}
	t.mu.Unlock()
	t.waiting.Wait()
}

// state returns the record of a timer, creating it if needed. t.mu must be held.
func (t *Timers) state(target, name string) *timerState {
	k := timerKey{target, name}
	s := t.timers[k]
	if s == nil {
		s = &timerState{}
		t.timers[k] = s
	}
	return s
}

func checkTimer(target, name string, generation uint64) error {
	if target == "" || name == "" || generation == 0 {
		return fmt.Errorf("engine: invalid timer: target %q, name %q, generation %d", target, name, generation)
	}
	return nil
}
