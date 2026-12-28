// Command gardener simulates a watering check with the engine package. It
// controls no hardware and waits for no real time.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/rustyeddy/agency/engine"
)

const (
	target = "gardener"

	soilMoisture    engine.EventType = "soil.moisture"
	pumpStatus      engine.EventType = "pump.status"
	wateringElapsed engine.EventType = "watering.elapsed"

	ineffectiveAction = "watering_ineffective"

	// minimumRise is the rise in moisture, in percentage points, below which
	// watering counts as ineffective. It is illustrative, not agronomic advice.
	minimumRise = 5

	// timeout bounds every wait of one cycle.
	timeout = 5 * time.Second
)

// watering is the data of the machine: moisture readings in percent.
type watering struct {
	Baseline int // the latest reading when the pump turned on
	Latest   int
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

// startWatering records the baseline when the pump turns on.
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
	return nil, nil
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
		{From: "watering", Event: wateringElapsed, To: "checked", Callback: checkRise},
	})
}

// recorder is a fake that only remembers the actions requested of it.
type recorder struct {
	actions []engine.Action
}

func (r *recorder) record(actions []engine.Action) {
	r.actions = append(r.actions, actions...)
}

// handle applies one event to the machine, then records the requested actions.
func handle(m *engine.Machine[watering], r *recorder, e engine.Event) error {
	d, err := m.Decide(e, m.Snapshot().Revision)
	if err != nil {
		return fmt.Errorf("event %q: %w", e.ID, err)
	}
	if !d.Handled {
		return fmt.Errorf("event %q: unhandled %s in state %q", e.ID, e.Type, d.From)
	}
	if err := m.Commit(d); err != nil {
		return fmt.Errorf("event %q: %w", e.ID, err)
	}
	r.record(d.Actions)
	return nil
}

// runCycle delivers the events of one watering cycle, through a new dispatcher,
// to a new machine. It returns the actions recorded, including those recorded
// before an error.
func runCycle(ctx context.Context, events []engine.Event) ([]engine.Action, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	def, err := newDefinition()
	if err != nil {
		return nil, err
	}
	m := def.New("idle", watering{})
	r := &recorder{}

	dispatcher, err := engine.NewDispatcher(1)
	if err != nil {
		return nil, err
	}
	// Only one event is outstanding at a time, so a send never blocks.
	handled := make(chan error, 1)
	err = dispatcher.Subscribe(target, func(_ context.Context, e engine.Event) error {
		err := handle(m, r, e)
		handled <- err
		return err
	})
	if err != nil {
		return nil, err
	}

	runCtx, stop := context.WithCancel(ctx)
	defer stop()
	var report engine.DispatchReport
	var runErr error
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		report, runErr = dispatcher.Run(runCtx)
	}()

	deliverErr := deliver(ctx, dispatcher, handled, events)

	// Run is always joined. It returns once the handler has, and the handler
	// never blocks: it does no I/O and handled has room for its one result.
	stop()
	<-stopped

	// If deliver gave up at the deadline, a handler error may still be waiting.
	// The report omits an error returned after that deadline.
	var handlerErr error
	select {
	case handlerErr = <-handled:
	default:
	}

	errs := []error{deliverErr, handlerErr, runErr}
	for name, f := range report.Failures {
		// Add only a failure that did not already arrive through handled.
		if !errors.Is(errors.Join(errs...), f.Err) {
			errs = append(errs, fmt.Errorf("target %q failed on event %q: %w", name, f.EventID, f.Err))
		}
	}
	for name, n := range report.Undelivered {
		errs = append(errs, fmt.Errorf("target %q: %d undelivered events", name, n))
	}
	return r.actions, errors.Join(errs...)
}

// deliver emits the events in order, waiting for the handler to finish each one.
// Emit alone only acknowledges that an event was queued.
func deliver(ctx context.Context, d *engine.Dispatcher, handled <-chan error, events []engine.Event) error {
	select {
	case <-d.Ready():
	case <-ctx.Done():
		return fmt.Errorf("waiting for the dispatcher: %w", ctx.Err())
	}
	for _, e := range events {
		if err := d.Emit(ctx, e); err != nil {
			return fmt.Errorf("emit event %q: %w", e.ID, err)
		}
		select {
		case err := <-handled:
			if err != nil {
				return err
			}
		case <-ctx.Done():
			return fmt.Errorf("waiting for event %q: %w", e.ID, ctx.Err())
		}
	}
	return nil
}

// cycle builds the events of one watering cycle: a reading of 20%, the pump
// turning on, two more readings and the end of the watering period.
func cycle(name string, start time.Time, first, second int) []engine.Event {
	event := func(n int, typ engine.EventType, data string) engine.Event {
		e := engine.Event{
			ID:        fmt.Sprintf("%s-%d", name, n),
			Type:      typ,
			Source:    "simulation",
			Target:    target,
			Timestamp: start.Add(time.Duration(n-1) * time.Minute),
		}
		if data != "" {
			e.Data = json.RawMessage(data)
		}
		return e
	}
	reading := func(n, percent int) engine.Event {
		return event(n, soilMoisture, fmt.Sprintf(`{"percent":%d}`, percent))
	}
	return []engine.Event{
		reading(1, 20),
		event(2, pumpStatus, `{"on":true}`),
		reading(3, first),
		reading(4, second),
		// Synthetic: the simulation supplies it, and no timer runs.
		event(5, wateringElapsed, ""),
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
