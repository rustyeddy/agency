package flow_test

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/rustyeddy/agency/engine"
	"github.com/rustyeddy/agency/engine/durable"
	"github.com/rustyeddy/agency/engine/enginetest"
	"github.com/rustyeddy/agency/engine/flow"
)

// withAttempts is the example, whose worker step has n attempts.
func withAttempts(t *testing.T, n int) flow.Definition {
	t.Helper()
	d := example(t)
	d.States["checking"].Do.Attempts = n
	return d
}

func TestAttemptsRoundTrip(t *testing.T) {
	d := withAttempts(t, 3)
	data, err := json.Marshal(d)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if !strings.Contains(string(data), `"do":{"worker":"check-links","attempts":3}`) {
		t.Errorf("JSON = %s", data)
	}
	got, err := flow.Decode(strings.NewReader(string(data)))
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if !reflect.DeepEqual(got, d) {
		t.Errorf("Decode = %+v, want %+v", got, d)
	}
}

func TestDefinitionAttempts(t *testing.T) {
	request := func(actionType, data string) engine.ScheduledAction {
		return engine.ScheduledAction{Action: engine.Action{Type: actionType, Data: json.RawMessage(data)}}
	}
	d := withAttempts(t, 3)
	for name, test := range map[string]struct {
		d    flow.Definition
		a    engine.ScheduledAction
		want int
	}{
		"a worker":            {d, request(flow.ActionWorker, `{"state":"checking"}`), 3},
		"left out":            {example(t), request(flow.ActionWorker, `{"state":"checking"}`), 0},
		"an agent":            {d, request(flow.ActionWorker, `{"state":"drafting"}`), 0},
		"an end state":        {d, request(flow.ActionWorker, `{"state":"done"}`), 0},
		"another action type": {d, request(flow.ActionAgent, `{"state":"checking"}`), 0},
		"no request":          {d, request(flow.ActionWorker, `[]`), 0},
		"no data":             {d, request(flow.ActionWorker, ""), 0},
		"unknown state":       {d, request(flow.ActionWorker, `{"state":"nowhere"}`), 0},
	} {
		t.Run(name, func(t *testing.T) {
			if got := test.d.Attempts(test.a); got != test.want {
				t.Errorf("Attempts = %d, want %d", got, test.want)
			}
		})
	}
}

func TestAttemptsOnDurableRunner(t *testing.T) {
	for name, test := range map[string]struct {
		attempts int
		claims   int // Until the action is lost.
	}{
		"two":      {2, 2},
		"left out": {0, 1},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			d := withAttempts(t, test.attempts)
			store, err := durable.OpenStore(t.TempDir())
			if err != nil {
				t.Fatalf("OpenStore: %v", err)
			}
			clock := enginetest.NewClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
			r, err := durable.Open(durable.Config[flow.Data]{
				Store:      store,
				Instance:   "review",
				Version:    d.Version,
				Definition: compile(t, d),
				Initial:    flow.StateNew,
				External:   []string{flow.ActionAgent, flow.ActionWorker, flow.ActionApproval},
				Attempts:   d.Attempts,
				Clock:      clock,
			})
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			defer func() { _ = r.Close() }()
			drain := func() {
				t.Helper()
				for range 100 {
					progressed, err := r.Step(ctx)
					if err != nil {
						t.Fatalf("Step: %v", err)
					}
					if !progressed {
						return
					}
				}
				t.Fatal("instance does not become idle")
			}
			waiting := func() durable.PendingAction {
				t.Helper()
				s := r.Status()
				if len(s.Actions) != 1 {
					t.Fatalf("status = %+v", s)
				}
				return s.Actions[0]
			}

			if err := r.Submit(ctx, engine.Event{ID: "e1", Type: flow.EventStart, Target: "review"}); err != nil {
				t.Fatalf("Submit: %v", err)
			}
			drain()
			ready := engine.Result{Type: "ready", Data: json.RawMessage(`{"step":1}`)}
			if err := r.Complete(ctx, waiting().ID, durable.Completion{Result: ready}); err != nil {
				t.Fatalf("Complete: %v", err)
			}
			drain()

			id := waiting().ID
			for i := range test.claims {
				if _, err := r.Claim(ctx, id, "worker", time.Minute); err != nil {
					t.Fatalf("Claim %d: %v", i+1, err)
				}
				clock.Advance(time.Minute)
				if progressed, err := r.Step(ctx); !progressed || err != nil {
					t.Fatalf("Step = %v, %v", progressed, err)
				}
				if a, last := waiting(), i == test.claims-1; a.Lost != last || a.Waiting == last {
					t.Fatalf("after claim %d: %+v", i+1, a)
				}
			}
		})
	}
}
