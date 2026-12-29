// Command gardener simulates a watering check with the engine package. It
// controls no hardware and waits for no real time.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/rustyeddy/agency/engine"
	"github.com/rustyeddy/agency/engine/enginetest"
)

const (
	target = "gardener"

	soilMoisture  engine.EventType = "soil.moisture"
	pumpStatus    engine.EventType = "pump.status"
	alertRecorded engine.EventType = "alert.recorded"

	ineffectiveAction = "watering_ineffective"

	// wateringTimer names the timer of the watering period.
	wateringTimer  = "watering"
	wateringPeriod = 3 * time.Minute

	// minimumRise is the rise in moisture, in percentage points, below which
	// watering counts as ineffective. It is illustrative, not agronomic advice.
	minimumRise = 5

	// timeout bounds every wait of one cycle.
	timeout = 5 * time.Second
)

// watering is the data of the machine: moisture readings in percent, and the
// generation of the watering timer.
type watering struct {
	Baseline   int // the latest reading when the pump turned on
	Latest     int
	Generation uint64
}

// clone needs no deep copy, because watering holds no references.
func clone(w watering) watering { return w }

// recordMoisture keeps the reading of a soil.moisture event.
func recordMoisture(w *watering, e engine.Event) ([]engine.Action, error) {
	var p struct {
		Percent *int `json:"percent"`
	}
	if err := json.Unmarshal(e.Data, &p); err != nil {
		return nil, fmt.Errorf("malformed %s payload: %w", e.Type, err)
	}
	if p.Percent == nil || *p.Percent < 0 || *p.Percent > 100 {
		return nil, fmt.Errorf("malformed %s payload: percent must be from 0 to 100", e.Type)
	}
	w.Latest = *p.Percent
	return nil, nil
}

// startWatering records the baseline when the pump turns on, and starts the
// timer of the watering period.
func startWatering(w *watering, e engine.Event) ([]engine.Action, error) {
	var p struct {
		On *bool `json:"on"`
	}
	if err := json.Unmarshal(e.Data, &p); err != nil {
		return nil, fmt.Errorf("malformed %s payload: %w", e.Type, err)
	}
	if p.On == nil || !*p.On {
		return nil, fmt.Errorf("malformed %s payload: on must be true to start watering", e.Type)
	}
	w.Baseline = w.Latest
	w.Generation++
	return []engine.Action{engine.StartTimer(wateringTimer, w.Generation, e.Timestamp.Add(wateringPeriod))}, nil
}

// currentWatering reports whether an expiry is that of the current watering
// period.
func currentWatering(w watering, e engine.Event) bool {
	p, err := engine.DecodeTimerExpiry(e)
	return err == nil && p.Name == wateringTimer && p.Generation == w.Generation
}

// checkRise requests an alert if the moisture has not risen enough.
func checkRise(w *watering, _ engine.Event) ([]engine.Action, error) {
	if w.Latest-w.Baseline < minimumRise {
		return []engine.Action{{Type: ineffectiveAction}}, nil
	}
	return nil, nil
}

func newDefinition() (*engine.Definition[watering], error) {
	return engine.NewDefinition(clone, []engine.Transition[watering]{
		{From: "idle", Event: soilMoisture, To: "ready", Callback: recordMoisture},
		{From: "ready", Event: soilMoisture, To: "ready", Callback: recordMoisture},
		{From: "ready", Event: pumpStatus, To: "watering", Callback: startWatering},
		{From: "watering", Event: soilMoisture, To: "watering", Callback: recordMoisture},
		{From: "watering", Event: engine.TimerExpired, Guard: currentWatering, To: "checked", Callback: checkRise},
		{From: "checked", Event: alertRecorded, To: "reported"},
	})
}

// recorder is a fake executor that only remembers the actions requested of it.
type recorder struct {
	mu      sync.Mutex
	actions []engine.Action
}

func (r *recorder) execute(_ context.Context, a engine.ScheduledAction) (engine.Result, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.actions = append(r.actions, a.Action)
	return engine.Result{Type: alertRecorded}, nil
}

func (r *recorder) recorded() []engine.Action {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.actions)
}

// runCycle delivers the events of one watering cycle, through a new runtime, to
// a new machine, and then lets the watering period expire. It returns the
// actions recorded, including those recorded before an error.
func runCycle(ctx context.Context, events []engine.Event) ([]engine.Action, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	if len(events) == 0 {
		return nil, errors.New("no events")
	}
	def, err := newDefinition()
	if err != nil {
		return nil, err
	}
	clock := enginetest.NewClock(events[0].Timestamp)
	runtime, err := engine.NewRuntime(1, clock)
	if err != nil {
		return nil, err
	}
	r := &recorder{}
	if err := runtime.Register(ineffectiveAction, r.execute); err != nil {
		return nil, err
	}
	if err := engine.Attach(runtime, target, def.New("idle", watering{})); err != nil {
		return nil, err
	}
	// The driver has at most one event and one result outstanding, so there is
	// always room. The observer must not block.
	handled := make(chan engine.Handling, 2)
	err = runtime.Observe(func(h engine.Handling) {
		select {
		case handled <- h:
		default:
		}
	})
	if err != nil {
		return nil, err
	}

	runCtx, stop := context.WithCancel(ctx)
	defer stop()
	type runResult struct {
		report engine.RuntimeReport
		err    error
	}
	stopped := make(chan runResult, 1)
	go func() {
		report, err := runtime.Run(runCtx)
		stopped <- runResult{report, err}
	}()

	driveErr := drive(ctx, runtime, clock, handled, events)

	// Run is joined even if ctx has expired, so this wait has its own bound.
	stop()
	stopCtx, cancelStop := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	defer cancelStop()
	var result runResult
	select {
	case result = <-stopped:
	case <-stopCtx.Done():
		return r.recorded(), errors.Join(driveErr, fmt.Errorf("waiting for the runtime to stop: %w", stopCtx.Err()))
	}
	report := result.report

	errs := []error{driveErr, result.err}
	// If drive gave up early, a handling may still be waiting.
	for len(handled) > 0 {
		if err := check(<-handled); err != nil {
			errs = append(errs, err)
		}
	}
	for name, f := range report.Dispatch.Failures {
		// Add only a failure that did not already arrive through handled.
		if !errors.Is(errors.Join(errs...), f.Err) {
			errs = append(errs, fmt.Errorf("target %q failed on event %q: %w", name, f.EventID, f.Err))
		}
	}
	for name, n := range report.Dispatch.Undelivered {
		errs = append(errs, fmt.Errorf("target %q: %d undelivered events", name, n))
	}
	for _, f := range report.ActionFailures {
		errs = append(errs, fmt.Errorf("action %q: %w", f.Action.ID, f.Err))
	}
	for name, n := range report.Abandoned {
		errs = append(errs, fmt.Errorf("target %q: %d abandoned actions", name, n))
	}
	for name, n := range report.UndeliveredExpiries {
		errs = append(errs, fmt.Errorf("target %q: %d undelivered timer expiries", name, n))
	}
	return r.recorded(), errors.Join(errs...)
}

// check returns the error of a handling: the one that failed the target, or
// that the event was not handled.
func check(h engine.Handling) error {
	if h.Err != nil {
		return fmt.Errorf("event %q: %w", h.Event.ID, h.Err)
	}
	if !h.Handled {
		return fmt.Errorf("event %q: unhandled %s", h.Event.ID, h.Event.Type)
	}
	return nil
}

// await waits for the next event to be handled successfully.
func await(ctx context.Context, handled <-chan engine.Handling, what string) (engine.Handling, error) {
	select {
	case h := <-handled:
		return h, check(h)
	case <-ctx.Done():
		return engine.Handling{}, fmt.Errorf("waiting for %s: %w", what, ctx.Err())
	}
}

// drive emits the events in order, waiting for each to be handled, then advances
// the clock to the end of the watering period and waits for what follows. Emit
// alone only acknowledges that an event was queued.
func drive(ctx context.Context, r *engine.Runtime, clock *enginetest.Clock, handled <-chan engine.Handling, events []engine.Event) error {
	select {
	case <-r.Ready():
	case <-ctx.Done():
		return fmt.Errorf("waiting for the runtime: %w", ctx.Err())
	}
	var deadline time.Time
	for _, e := range events {
		if err := r.Emit(ctx, e); err != nil {
			return fmt.Errorf("emit event %q: %w", e.ID, err)
		}
		h, err := await(ctx, handled, fmt.Sprintf("event %q", e.ID))
		if err != nil {
			return err
		}
		for _, a := range h.Actions {
			if a.Action.Type != engine.ActionStartTimer {
				continue
			}
			var p engine.TimerExpiry
			if err := json.Unmarshal(a.Action.Data, &p); err != nil {
				return fmt.Errorf("action %q: %w", a.ID, err)
			}
			deadline = p.Deadline
		}
	}
	if deadline.IsZero() {
		return errors.New("the events started no watering period")
	}

	clock.Advance(deadline.Sub(clock.Now()))
	h, err := await(ctx, handled, "the end of the watering period")
	if err != nil {
		return err
	}
	// The only action of an expiry is for an executor, whose result returns as
	// an event.
	if len(h.Actions) > 0 {
		if _, err := await(ctx, handled, "the alert result"); err != nil {
			return err
		}
	}
	return nil
}

// cycle builds the sensor events of one watering cycle: a reading of 20%, the
// pump turning on and two more readings.
func cycle(name string, start time.Time, first, second int) []engine.Event {
	event := func(n int, typ engine.EventType, data string) engine.Event {
		return engine.Event{
			ID:        fmt.Sprintf("%s-%d", name, n),
			Type:      typ,
			Source:    "simulation",
			Target:    target,
			Timestamp: start.Add(time.Duration(n-1) * time.Minute),
			Data:      json.RawMessage(data),
		}
	}
	reading := func(n, percent int) engine.Event {
		return event(n, soilMoisture, fmt.Sprintf(`{"percent":%d}`, percent))
	}
	return []engine.Event{
		reading(1, 20),
		event(2, pumpStatus, `{"on":true}`),
		reading(3, first),
		reading(4, second),
	}
}

func normalCycle() []engine.Event {
	return cycle("normal", time.Date(2026, 6, 1, 6, 0, 0, 0, time.UTC), 23, 27)
}

func ineffectiveCycle() []engine.Event {
	return cycle("ineffective", time.Date(2026, 6, 2, 6, 0, 0, 0, time.UTC), 20, 20)
}

func run(ctx context.Context) error {
	normal, err := runCycle(ctx, normalCycle())
	if err != nil {
		return fmt.Errorf("normal cycle: %w", err)
	}
	ineffective, err := runCycle(ctx, ineffectiveCycle())
	if err != nil {
		return fmt.Errorf("ineffective cycle: %w", err)
	}
	_, err = fmt.Printf("normal cycle alerts: %d\nineffective cycle alerts: %d\n", len(normal), len(ineffective))
	return err
}

func main() {
	if err := run(context.Background()); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
