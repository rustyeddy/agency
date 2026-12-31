package flow_test

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/rustyeddy/agency/engine"
	"github.com/rustyeddy/agency/engine/flow"
)

type machine = engine.Machine[flow.Data]

func compile(t *testing.T, d flow.Definition) *engine.Definition[flow.Data] {
	t.Helper()
	def, err := d.Compile()
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	return def
}

func newInstance(t *testing.T) *machine {
	t.Helper()
	return compile(t, example(t)).New(flow.StateNew, flow.Data{})
}

func event(typ engine.EventType, data string) engine.Event {
	e := engine.Event{Type: typ}
	if data != "" {
		e.Data = json.RawMessage(data)
	}
	return e
}

func decide(t *testing.T, m *machine, e engine.Event) engine.Decision[flow.Data] {
	t.Helper()
	d, err := m.Decide(e, m.Snapshot().Revision)
	if err != nil {
		t.Fatalf("Decide %q: %v", e.Type, err)
	}
	return d
}

// apply commits the decision for an event that must be handled.
func apply(t *testing.T, m *machine, typ engine.EventType, data string) engine.Decision[flow.Data] {
	t.Helper()
	d := decide(t, m, event(typ, data))
	if !d.Handled {
		t.Fatalf("%q with %s matched no row in %q", typ, data, d.From)
	}
	if err := m.Commit(d); err != nil {
		t.Fatalf("Commit %q: %v", typ, err)
	}
	return d
}

// report applies an outcome of the current step.
func report(t *testing.T, m *machine, outcome engine.EventType, output string) engine.Decision[flow.Data] {
	t.Helper()
	data, err := json.Marshal(flow.Report{Step: m.Snapshot().Data.Step, Output: json.RawMessage(output)})
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	return apply(t, m, outcome, string(data))
}

func TestRunExample(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	r, err := engine.NewRuntime(1, nil)
	if err != nil {
		t.Fatalf("NewRuntime: %v", err)
	}
	// What the fake executors report, in order.
	replies := []struct {
		outcome engine.EventType
		output  string
	}{
		{"ready", `{"draft":1}`},
		{"failed", `{"broken":1}`},
		{"ready", `{"draft":2}`},
		{"passed", ""},
		{"granted", ""},
	}
	var types []string
	var requests []flow.Request
	fake := func(_ context.Context, a engine.ScheduledAction) (engine.Result, error) {
		var req flow.Request
		if err := json.Unmarshal(a.Action.Data, &req); err != nil {
			return engine.Result{}, err
		}
		reply := replies[len(requests)]
		types = append(types, a.Action.Type)
		requests = append(requests, req)
		data, err := json.Marshal(flow.Report{Step: req.Step, Output: json.RawMessage(reply.output)})
		return engine.Result{Type: reply.outcome, Data: data}, err
	}
	for _, typ := range []string{flow.ActionAgent, flow.ActionWorker, flow.ActionApproval} {
		if err := r.Register(typ, fake); err != nil {
			t.Fatalf("Register: %v", err)
		}
	}
	handled := make(chan engine.Handling, 100)
	if err := r.Observe(func(h engine.Handling) { handled <- h }); err != nil {
		t.Fatalf("Observe: %v", err)
	}
	m := newInstance(t)
	if err := engine.Attach(r, "review/1", m); err != nil {
		t.Fatalf("Attach: %v", err)
	}

	runCtx, stop := context.WithCancel(ctx)
	defer stop()
	var runReport engine.RuntimeReport
	var runErr error
	done := make(chan struct{})
	go func() {
		defer close(done)
		runReport, runErr = r.Run(runCtx)
	}()
	select {
	case <-r.Ready():
	case <-ctx.Done():
		t.Fatal("the runtime is not ready")
	}
	start := event(flow.EventStart, `{"doc":"a.md"}`)
	start.Target = "review/1"
	if err := r.Emit(ctx, start); err != nil {
		t.Fatalf("Emit: %v", err)
	}
	// Only entering an end state requests no action.
	for running := true; running; {
		select {
		case h := <-handled:
			if !h.Handled || h.Err != nil {
				t.Fatalf("event %q: handled %v, error %v", h.Event.Type, h.Handled, h.Err)
			}
			running = len(h.Actions) > 0
		case <-ctx.Done():
			t.Fatal("the workflow did not end")
		}
	}
	stop()
	<-done
	if runErr != nil {
		t.Fatalf("Run: %v", runErr)
	}
	if len(runReport.ActionFailures) > 0 {
		t.Fatalf("action failures: %v", runReport.ActionFailures)
	}

	type outputs = map[string]json.RawMessage
	first := json.RawMessage(`{"draft":1}`)
	second := json.RawMessage(`{"draft":2}`)
	broken := json.RawMessage(`{"broken":1}`)
	input := json.RawMessage(`{"doc":"a.md"}`)
	ready := []string{"blocked", "ready"}
	checked := []string{"failed", "passed"}
	want := []flow.Request{
		{Name: "writer", State: "drafting", Step: 1, Outcomes: ready, Input: input},
		{Name: "check-links", State: "checking", Step: 2, Outcomes: checked, Input: input,
			Outputs: outputs{"drafting": first}},
		{Name: "writer", State: "drafting", Step: 3, Outcomes: ready, Input: input,
			Outputs: outputs{"drafting": first, "checking": broken}},
		{Name: "check-links", State: "checking", Step: 4, Outcomes: checked, Input: input,
			Outputs: outputs{"drafting": second, "checking": broken}},
		// The check passed with no output, so its old one is gone.
		{Name: "release", State: "approval", Step: 5, Outcomes: []string{"changes", "granted"}, Input: input,
			Outputs: outputs{"drafting": second}},
	}
	if !reflect.DeepEqual(requests, want) {
		t.Errorf("requests:\n got %+v\nwant %+v", requests, want)
	}
	wantTypes := []string{"agent", "worker", "agent", "worker", "approval"}
	if !slices.Equal(types, wantTypes) {
		t.Errorf("action types %q, want %q", types, wantTypes)
	}
	s := m.Snapshot()
	if s.State != "done" || s.Data.Step != 6 {
		t.Errorf("state %q at step %d, want done at step 6", s.State, s.Data.Step)
	}
}

func TestVisitLimit(t *testing.T) {
	m := newInstance(t)
	apply(t, m, flow.EventStart, "")
	for range 2 {
		report(t, m, "ready", "")
		report(t, m, "failed", "")
	}
	if s := m.Snapshot(); s.State != "drafting" || s.Data.Visits["drafting"] != 3 {
		t.Fatalf("state %q, visits %v, want the third visit to drafting", s.State, s.Data.Visits)
	}
	report(t, m, "ready", "")
	d := report(t, m, "failed", "")
	if len(d.Actions) != 0 {
		t.Errorf("actions %v, want none", d.Actions)
	}
	s := m.Snapshot()
	if s.State != "stopped" || s.Data.Visits["drafting"] != 3 || s.Data.Visits["stopped"] != 1 {
		t.Errorf("state %q, visits %v, want stopped", s.State, s.Data.Visits)
	}
}

func TestRejectedEvents(t *testing.T) {
	m := newInstance(t)
	if d := decide(t, m, event(flow.EventStart, "{")); d.Handled {
		t.Error("start with invalid input was handled")
	}
	apply(t, m, flow.EventStart, "")
	report(t, m, "ready", "") // Now checking, at step 2.
	before := m.Snapshot()

	for name, e := range map[string]engine.Event{
		"old step":             event("failed", `{"step":1}`),
		"future step":          event("failed", `{"step":3}`),
		"no report":            event("failed", ""),
		"not JSON":             event("failed", `{`),
		"not an object":        event("failed", `2`),
		"step of a wrong type": event("failed", `{"step":"2"}`),
		"another state's":      event("ready", `{"step":2}`),
		"start again":          event(flow.EventStart, ""),
	} {
		t.Run(name, func(t *testing.T) {
			if d := decide(t, m, e); d.Handled {
				t.Errorf("%q with %s was handled", e.Type, e.Data)
			}
			if after := m.Snapshot(); !reflect.DeepEqual(after, before) {
				t.Errorf("the machine changed: %+v", after)
			}
		})
	}
}

func TestDataRoundTrip(t *testing.T) {
	def := compile(t, example(t))
	m := def.New(flow.StateNew, flow.Data{})
	apply(t, m, flow.EventStart, `{"doc":"a.md"}`)
	report(t, m, "ready", `null`)
	report(t, m, "failed", `["x"]`)
	s := m.Snapshot()

	encoded, err := json.Marshal(s.Data)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	var data flow.Data
	if err := json.Unmarshal(encoded, &data); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if !reflect.DeepEqual(data, s.Data) {
		t.Errorf("data %+v, want %+v", data, s.Data)
	}
	restored := def.Restore(s.State, data, s.Revision)
	got := report(t, restored, "ready", `2`)
	want := report(t, m, "ready", `2`)
	if !reflect.DeepEqual(got.Actions, want.Actions) || !reflect.DeepEqual(got.Data, want.Data) {
		t.Errorf("restored machine decided %+v, want %+v", got, want)
	}
}

func TestDecisionIsIsolated(t *testing.T) {
	m := newInstance(t)
	apply(t, m, flow.EventStart, `{"doc":"a.md"}`)
	report(t, m, "ready", `{"draft":1}`)
	before := m.Snapshot()

	d := decide(t, m, event("failed", `{"step":2}`))
	d.Data.Visits["drafting"] = 100
	d.Data.Input[0] = 'x'
	d.Data.Outputs["drafting"][0] = 'x'
	d.Data.Outputs["added"] = json.RawMessage(`1`)

	if after := m.Snapshot(); !reflect.DeepEqual(after, before) {
		t.Errorf("the machine changed: %+v, want %+v", after, before)
	}
}

func TestCompileCopiesDefinition(t *testing.T) {
	d := example(t)
	def := compile(t, d)

	d.Initial = "done"
	d.States["drafting"].Do.Agent = "other"
	d.States["drafting"].On["ready"] = "done"
	delete(d.States["drafting"].On, "blocked")
	edit(&d, "drafting", func(s *flow.State) { s.MaxVisits, s.Exhausted = 1, "done" })
	delete(d.States, "checking")

	m := def.New(flow.StateNew, flow.Data{})
	var req flow.Request
	if err := json.Unmarshal(apply(t, m, flow.EventStart, "").Actions[0].Data, &req); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if req.Name != "writer" || req.State != "drafting" || !slices.Equal(req.Outcomes, []string{"blocked", "ready"}) {
		t.Errorf("request %+v", req)
	}
	report(t, m, "ready", "")
	report(t, m, "failed", "")
	if s := m.Snapshot(); s.State != "drafting" {
		t.Errorf("state %q, want drafting", s.State)
	}
}
