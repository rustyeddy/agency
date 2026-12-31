package engine_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/rustyeddy/agency/engine"
	"github.com/rustyeddy/agency/engine/enginetest"
)

// job is the data of the machines in these tests.
type job struct {
	Generation uint64
	Armed      bool
}

type row = engine.Transition[job]

func newMachine(t *testing.T, rows ...row) *engine.Machine[job] {
	t.Helper()
	def, err := engine.NewDefinition(func(j job) job { return j }, rows)
	if err != nil {
		t.Fatalf("NewDefinition: %v", err)
	}
	return def.New("idle", job{})
}

// request returns a callback that asks for the given actions.
func request(actions ...engine.Action) engine.Callback[job] {
	return func(*job, engine.Event) ([]engine.Action, error) { return actions, nil }
}

type harness struct {
	r       *engine.Runtime
	clock   *enginetest.Clock
	handled chan engine.Handling
}

func newHarness(t *testing.T, capacity int) *harness {
	t.Helper()
	h := &harness{clock: newClock(), handled: make(chan engine.Handling, 100)}
	r, err := engine.NewRuntime(capacity, h.clock)
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}
	if err := r.Observe(func(x engine.Handling) { h.handled <- x }); err != nil {
		t.Fatalf("Observe: %v", err)
	}
	h.r = r
	return h
}

func (h *harness) register(t *testing.T, actionType string, ex engine.Executor) {
	t.Helper()
	if err := h.r.Register(actionType, ex); err != nil {
		t.Fatalf("Register %q: %v", actionType, err)
	}
}

func (h *harness) attach(t *testing.T, target string, m *engine.Machine[job]) {
	t.Helper()
	if err := engine.Attach(h.r, target, m); err != nil {
		t.Fatalf("Attach %q: %v", target, err)
	}
}

// run runs the runtime until the returned function is called, which cancels Run
// and returns its report.
func (h *harness) run(t *testing.T, ctx context.Context) func() engine.RuntimeReport {
	t.Helper()
	runCtx, cancel := context.WithCancel(ctx)
	t.Cleanup(cancel)
	type result struct {
		report engine.RuntimeReport
		err    error
	}
	done := make(chan result, 1)
	go func() {
		report, err := h.r.Run(runCtx)
		done <- result{report, err}
	}()
	receive(t, ctx, h.r.Ready())
	return func() engine.RuntimeReport {
		t.Helper()
		cancel()
		x := receive(t, ctx, done)
		if x.err != nil {
			t.Fatalf("Run: %v", x.err)
		}
		return x.report
	}
}

func (h *harness) emit(t *testing.T, ctx context.Context, id string, typ engine.EventType, target string) {
	t.Helper()
	e := engine.Event{ID: id, Type: typ, Target: target, Timestamp: h.clock.Now()}
	if err := h.r.Emit(ctx, e); err != nil {
		t.Fatalf("Emit %q: %v", id, err)
	}
}

// next returns the next handling, which must be of the given target and type.
func (h *harness) next(t *testing.T, ctx context.Context, target string, typ engine.EventType) engine.Handling {
	t.Helper()
	x := receive(t, ctx, h.handled)
	if x.Event.Target != target || x.Event.Type != typ {
		t.Fatalf("handled %s for %q, want %s for %q", x.Event.Type, x.Event.Target, typ, target)
	}
	return x
}

// recordActions returns an executor that sends each action to a channel.
func recordActions(result engine.EventType) (engine.Executor, <-chan engine.ScheduledAction) {
	calls := make(chan engine.ScheduledAction, 100)
	return func(_ context.Context, a engine.ScheduledAction) (engine.Result, error) {
		calls <- a
		return engine.Result{Type: result}, nil
	}, calls
}

func TestRuntimeRejectedDecisions(t *testing.T) {
	boom := errors.New("boom")
	work := engine.Action{Type: "work"}
	for name, rows := range map[string][]row{
		"callback error": {{From: "idle", Event: "go", To: "busy", Callback: func(*job, engine.Event) ([]engine.Action, error) {
			return []engine.Action{work}, boom
		}}},
		"ambiguous": {
			{From: "idle", Event: "go", To: "busy", Callback: request(work)},
			{From: "idle", Event: "go", To: "other", Callback: request(work)},
		},
		"unregistered action": {{From: "idle", Event: "go", To: "busy", Callback: request(work, engine.Action{Type: "unknown"})}},
		"bad timer action":    {{From: "idle", Event: "go", To: "busy", Callback: request(work, engine.Action{Type: engine.ActionStartTimer})}},
		// The deadline decodes, but cannot be encoded again.
		"unencodable deadline": {{From: "idle", Event: "go", To: "busy", Callback: request(work, engine.Action{
			Type: engine.ActionStartTimer,
			Data: json.RawMessage(`{"name":"t","generation":1,"deadline":"2026-01-01T00:00:00+24:00"}`),
		})}},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := deadline(t)
			h := newHarness(t, 1)
			ex, calls := recordActions("")
			h.register(t, "work", ex)
			m := newMachine(t, rows...)
			h.attach(t, "job", m)
			stop := h.run(t, ctx)

			h.emit(t, ctx, "e1", "go", "job")
			x := h.next(t, ctx, "job", "go")
			if x.Err == nil || len(x.Actions) != 0 {
				t.Errorf("handling = %+v", x)
			}
			// The observer can report before the dispatcher records the
			// failure, so probe until Emit sees it. A first probe may fill
			// the queue; a second then waits for the failure.
			probe := engine.Event{ID: "probe", Type: "go", Target: "job", Timestamp: h.clock.Now()}
			err := h.r.Emit(ctx, probe)
			if err == nil {
				err = h.r.Emit(ctx, probe)
			}
			if !errors.Is(err, engine.ErrTargetFailed) {
				t.Fatalf("probe error = %v, want %v", err, engine.ErrTargetFailed)
			}
			report := stop()
			if f := report.Dispatch.Failures["job"]; f.EventID != "e1" {
				t.Errorf("failures = %+v", report.Dispatch.Failures)
			}
			if len(report.Abandoned) != 0 || len(calls) != 0 {
				t.Errorf("abandoned = %v, calls = %d", report.Abandoned, len(calls))
			}
			if s := m.Snapshot(); s.State != "idle" || s.Revision != 0 {
				t.Errorf("machine = %+v", s)
			}
		})
	}
}

func TestRuntimeActionsAndResults(t *testing.T) {
	ctx := deadline(t)
	h := newHarness(t, 4)
	ex, calls := recordActions("done")
	h.register(t, "work", ex)
	h.attach(t, "job", newMachine(t,
		row{From: "idle", Event: "go", To: "busy", Callback: request(engine.Action{Type: "work"}, engine.Action{Type: "work"})},
		row{From: "busy", Event: "done", To: "busy"},
	))
	stop := h.run(t, ctx)

	h.emit(t, ctx, "e1", "go", "job")
	x := h.next(t, ctx, "job", "go")
	if !x.Handled || x.Err != nil || len(x.Actions) != 2 {
		t.Fatalf("handling = %+v", x)
	}
	for i, id := range []string{"job/1/0", "job/1/1"} {
		for _, a := range []engine.ScheduledAction{x.Actions[i], receive(t, ctx, calls)} {
			if a.ID != id || a.Target != "job" || a.CauseID != "e1" {
				t.Errorf("action = %+v, want ID %q", a, id)
			}
		}
		e := h.next(t, ctx, "job", "done").Event
		if e.ID != id+"/result" || e.CauseID != id || e.Source != "work" {
			t.Errorf("result event = %+v", e)
		}
	}
	if report := stop(); len(report.ActionFailures) != 0 || len(report.Unhandled) != 0 {
		t.Errorf("report = %+v", report)
	}
}

func TestRuntimeOrdersActions(t *testing.T) {
	ctx := deadline(t)
	h := newHarness(t, 2)
	ex, calls := recordActions("")
	h.register(t, "work", ex)
	var want []string
	var actions []engine.Action
	for i := range 10 {
		want = append(want, strconv.Itoa(i))
		actions = append(actions, engine.Action{Type: "work", Data: json.RawMessage(strconv.Itoa(i))})
	}
	h.attach(t, "job", newMachine(t,
		row{From: "idle", Event: "go", To: "busy", Callback: request(actions[:5]...)},
		row{From: "busy", Event: "go", To: "busy", Callback: request(actions[5:]...)},
	))
	stop := h.run(t, ctx)

	h.emit(t, ctx, "e1", "go", "job")
	h.emit(t, ctx, "e2", "go", "job")
	var got []string
	for range want {
		got = append(got, string(receive(t, ctx, calls).Action.Data))
	}
	if !slices.Equal(got, want) {
		t.Errorf("order = %v, want %v", got, want)
	}
	stop()
}

func TestRuntimeSlowExecutor(t *testing.T) {
	ctx := deadline(t)
	h := newHarness(t, 1)
	blocked := make(chan struct{}, 1)
	release := make(chan struct{})
	h.register(t, "block", func(ctx context.Context, _ engine.ScheduledAction) (engine.Result, error) {
		blocked <- struct{}{}
		select {
		case <-release:
			return engine.Result{}, nil
		case <-ctx.Done():
			return engine.Result{}, ctx.Err()
		}
	})
	ex, _ := recordActions("done")
	h.register(t, "work", ex)
	h.attach(t, "slow", newMachine(t,
		row{From: "idle", Event: "go", To: "busy", Callback: request(
			engine.Action{Type: "block"},
			engine.StartTimer("limit", 1, epoch.Add(time.Minute)),
		)},
		row{From: "busy", Event: engine.TimerExpired, To: "expired"},
	))
	h.attach(t, "fast", newMachine(t,
		row{From: "idle", Event: "go", To: "busy", Callback: request(engine.Action{Type: "work"})},
		row{From: "busy", Event: "done", To: "finished"},
	))
	stop := h.run(t, ctx)

	h.emit(t, ctx, "s1", "go", "slow")
	h.next(t, ctx, "slow", "go")
	receive(t, ctx, blocked)

	h.emit(t, ctx, "f1", "go", "fast")
	h.next(t, ctx, "fast", "go")
	h.next(t, ctx, "fast", "done")

	h.clock.Advance(time.Minute)
	if x := h.next(t, ctx, "slow", engine.TimerExpired); !x.Handled || x.Err != nil {
		t.Errorf("handling = %+v", x)
	}
	select {
	case release <- struct{}{}:
	case <-ctx.Done():
		t.Fatalf("releasing: %v", ctx.Err())
	}
	stop()
}

func TestRuntimeBackpressure(t *testing.T) {
	ctx := deadline(t)
	h := newHarness(t, 1)
	ex, _ := recordActions("done")
	h.register(t, "work", ex)
	work := engine.Action{Type: "work"}
	h.attach(t, "job", newMachine(t,
		row{From: "idle", Event: "go", To: "busy", Callback: request(work, work, work, work, work)},
		row{From: "busy", Event: "done", To: "busy"},
	))
	stop := h.run(t, ctx)

	h.emit(t, ctx, "e1", "go", "job")
	h.next(t, ctx, "job", "go")
	for range 5 {
		if x := h.next(t, ctx, "job", "done"); !x.Handled {
			t.Errorf("handling = %+v", x)
		}
	}
	if report := stop(); len(report.ActionFailures) != 0 || len(report.Abandoned) != 0 {
		t.Errorf("report = %+v", report)
	}
}

// timerMachine arms timer "t" on "arm" and cancels it on "disarm". An expiry is
// accepted only for the generation that is armed.
func timerMachine(t *testing.T) *engine.Machine[job] {
	t.Helper()
	arm := func(j *job, e engine.Event) ([]engine.Action, error) {
		j.Generation++
		j.Armed = true
		return []engine.Action{engine.StartTimer("t", j.Generation, e.Timestamp.Add(time.Minute))}, nil
	}
	disarm := func(j *job, _ engine.Event) ([]engine.Action, error) {
		j.Armed = false
		return []engine.Action{engine.CancelTimer("t", j.Generation)}, nil
	}
	current := func(j job, e engine.Event) bool {
		p, err := engine.DecodeTimerExpiry(e)
		return err == nil && j.Armed && p.Name == "t" && p.Generation == j.Generation
	}
	return newMachine(t,
		row{From: "idle", Event: "arm", To: "waiting", Callback: arm},
		row{From: "waiting", Event: "arm", To: "waiting", Callback: arm},
		row{From: "waiting", Event: "disarm", To: "waiting", Callback: disarm},
		row{From: "waiting", Event: engine.TimerExpired, Guard: current, To: "expired"},
	)
}

// emitStale emits an expiry of generation 1, as if it had been queued before the
// timer was reset or cancelled.
func (h *harness) emitStale(t *testing.T, ctx context.Context) {
	t.Helper()
	err := h.r.Emit(ctx, engine.Event{
		ID:     "stale",
		Type:   engine.TimerExpired,
		Target: "job",
		Data:   engine.StartTimer("t", 1, epoch.Add(time.Minute)).Data,
	})
	if err != nil {
		t.Fatalf("Emit: %v", err)
	}
	if x := h.next(t, ctx, "job", engine.TimerExpired); x.Handled || x.Err != nil {
		t.Errorf("stale expiry: %+v", x)
	}
}

// expire advances past every deadline and checks that only generation 2 expires,
// and is handled.
func (h *harness) expire(t *testing.T, ctx context.Context) {
	t.Helper()
	h.clock.Advance(time.Hour)
	x := h.next(t, ctx, "job", engine.TimerExpired)
	if p := expiry(t, x.Event); p.Generation != 2 || !x.Handled {
		t.Errorf("expiry = %+v, handled %v", p, x.Handled)
	}
}

func checkStaleReport(t *testing.T, report engine.RuntimeReport) {
	t.Helper()
	if report.Unhandled["job"] != 1 || len(report.Dispatch.Failures) != 0 || len(report.UndeliveredExpiries) != 0 {
		t.Errorf("report = %+v", report)
	}
}

func TestRuntimeStaleExpiryAfterReset(t *testing.T) {
	ctx := deadline(t)
	h := newHarness(t, 2)
	h.attach(t, "job", timerMachine(t))
	stop := h.run(t, ctx)

	for _, id := range []string{"e1", "e2"} {
		h.emit(t, ctx, id, "arm", "job")
		h.next(t, ctx, "job", "arm")
	}
	h.emitStale(t, ctx)
	h.expire(t, ctx)
	checkStaleReport(t, stop())
}

func TestRuntimeCancelledTimer(t *testing.T) {
	ctx := deadline(t)
	h := newHarness(t, 2)
	h.attach(t, "job", timerMachine(t))
	stop := h.run(t, ctx)

	h.emit(t, ctx, "e1", "arm", "job")
	h.next(t, ctx, "job", "arm")
	h.emit(t, ctx, "e2", "disarm", "job")
	h.next(t, ctx, "job", "disarm")
	h.emitStale(t, ctx)

	h.emit(t, ctx, "e3", "arm", "job")
	h.next(t, ctx, "job", "arm")
	h.expire(t, ctx)
	checkStaleReport(t, stop())
}

func TestRuntimeExecutorError(t *testing.T) {
	ctx := deadline(t)
	h := newHarness(t, 1)
	boom := errors.New("boom")
	h.register(t, "fail", func(context.Context, engine.ScheduledAction) (engine.Result, error) {
		return engine.Result{Type: "done"}, boom
	})
	ex, calls := recordActions("done")
	h.register(t, "work", ex)
	h.attach(t, "job", newMachine(t,
		row{From: "idle", Event: "go", To: "busy", Callback: request(engine.Action{Type: "fail"}, engine.Action{Type: "work"})},
		row{From: "busy", Event: "done", To: "finished"},
	))
	stop := h.run(t, ctx)

	h.emit(t, ctx, "e1", "go", "job")
	h.next(t, ctx, "job", "go")
	receive(t, ctx, calls)
	// The only result is that of the second action.
	if x := h.next(t, ctx, "job", "done"); x.Event.CauseID != "job/1/1" {
		t.Errorf("result event = %+v", x.Event)
	}
	report := stop()
	if len(report.ActionFailures) != 1 || report.ActionFailures[0].Action.ID != "job/1/0" || !errors.Is(report.ActionFailures[0].Err, boom) {
		t.Errorf("failures = %+v", report.ActionFailures)
	}
	if len(report.Dispatch.Failures) != 0 {
		t.Errorf("dispatch failures = %+v", report.Dispatch.Failures)
	}
}

func TestRuntimeShutdown(t *testing.T) {
	ctx := deadline(t)
	h := newHarness(t, 1)
	started := make(chan struct{}, 3)
	h.register(t, "block", func(ctx context.Context, _ engine.ScheduledAction) (engine.Result, error) {
		started <- struct{}{}
		<-ctx.Done()
		return engine.Result{}, ctx.Err()
	})
	block := engine.Action{Type: "block"}
	h.attach(t, "job", newMachine(t,
		row{From: "idle", Event: "go", To: "busy", Callback: request(block, block, block)},
	))
	stop := h.run(t, ctx)

	h.emit(t, ctx, "e1", "go", "job")
	h.next(t, ctx, "job", "go")
	receive(t, ctx, started)
	report := stop()
	if report.Abandoned["job"] != 2 {
		t.Errorf("abandoned = %v", report.Abandoned)
	}
	if len(report.ActionFailures) != 1 || !errors.Is(report.ActionFailures[0].Err, context.Canceled) {
		t.Errorf("failures = %+v", report.ActionFailures)
	}
	if len(started) != 0 {
		t.Errorf("%d actions started after shutdown", len(started))
	}
}

func TestRuntimeArgumentsAndLifecycle(t *testing.T) {
	ctx := deadline(t)
	if r, err := engine.NewRuntime(0, nil); err == nil || r != nil {
		t.Errorf("NewRuntime(0) = %v, %v", r, err)
	}
	h := newHarness(t, 1)
	ex, _ := recordActions("")

	for _, typ := range []string{"", engine.ActionStartTimer, engine.ActionCancelTimer} {
		if err := h.r.Register(typ, ex); err == nil {
			t.Errorf("Register %q accepted", typ)
		}
	}
	if err := h.r.Register("work", nil); err == nil {
		t.Error("nil executor accepted")
	}
	h.register(t, "work", ex)
	if err := h.r.Register("work", ex); err == nil {
		t.Error("duplicate executor accepted")
	}

	// A rejected attachment leaves the machine free to be attached.
	m := newMachine(t)
	if err := engine.Attach(h.r, "", m); err == nil {
		t.Error("empty target accepted")
	}
	if err := engine.Attach[job](h.r, "a", nil); err == nil {
		t.Error("nil machine accepted")
	}
	h.attach(t, "a", m)
	if err := engine.Attach(h.r, "a", newMachine(t)); err == nil {
		t.Error("duplicate target accepted")
	}
	if err := engine.Attach(h.r, "b", m); err == nil {
		t.Error("machine attached twice")
	}
	if err := engine.Attach(newHarness(t, 1).r, "a", m); err == nil {
		t.Error("machine attached to a second runtime")
	}
	if err := h.r.Observe(func(engine.Handling) {}); err == nil {
		t.Error("second observer accepted")
	}

	stop := h.run(t, ctx)
	if err := h.r.Register("late", ex); err == nil {
		t.Error("late executor accepted")
	}
	if err := engine.Attach(h.r, "late", newMachine(t)); err == nil {
		t.Error("late machine accepted")
	}
	if err := h.r.Observe(func(engine.Handling) {}); err == nil {
		t.Error("late observer accepted")
	}
	if _, err := h.r.Run(ctx); err == nil {
		t.Error("concurrent Run accepted")
	}
	stop()
	if _, err := h.r.Run(ctx); err == nil {
		t.Error("repeated Run accepted")
	}
}
