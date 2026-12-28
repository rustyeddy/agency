package engine_test

import (
	"encoding/json"
	"errors"
	"maps"
	"reflect"
	"slices"
	"testing"

	"github.com/rustyeddy/agency/engine"
)

type data struct {
	Tags  map[string]int
	Items []string
}

func cloneData(d data) data {
	return data{Tags: maps.Clone(d.Tags), Items: slices.Clone(d.Items)}
}

func initial() data {
	return data{Tags: map[string]int{"a": 1}, Items: []string{"x"}}
}

func mutate(d data) {
	d.Tags["a"] = 99
	d.Items[0] = "mutated"
}

func define(t *testing.T, rows ...engine.Transition[data]) *engine.Definition[data] {
	t.Helper()
	def, err := engine.NewDefinition(cloneData, rows)
	if err != nil {
		t.Fatalf("NewDefinition: %v", err)
	}
	return def
}

func event(typ engine.EventType) engine.Event {
	return engine.Event{ID: "1", Type: typ, Data: json.RawMessage(`{"n":1}`)}
}

func decide(t *testing.T, m *engine.Machine[data], typ engine.EventType) engine.Decision[data] {
	t.Helper()
	d, err := m.Decide(event(typ), m.Snapshot().Revision)
	if err != nil {
		t.Fatalf("Decide: %v", err)
	}
	return d
}

func commit(t *testing.T, m *engine.Machine[data], d engine.Decision[data]) {
	t.Helper()
	if err := m.Commit(d); err != nil {
		t.Fatalf("Commit: %v", err)
	}
}

func checkSnapshot(t *testing.T, m *engine.Machine[data], want engine.Snapshot[data]) {
	t.Helper()
	if got := m.Snapshot(); !reflect.DeepEqual(got, want) {
		t.Fatalf("snapshot = %+v, want %+v", got, want)
	}
}

func checkZero(t *testing.T, d engine.Decision[data]) {
	t.Helper()
	if !reflect.DeepEqual(d, engine.Decision[data]{}) {
		t.Fatalf("decision = %+v, want zero", d)
	}
}

func TestNormalTransitions(t *testing.T) {
	payload := json.RawMessage(`{"to":"team"}`)
	def := define(t,
		engine.Transition[data]{
			From:  "draft",
			Event: "submit",
			Guard: func(d data, _ engine.Event) bool { return len(d.Items) > 0 },
			To:    "review",
			Callback: func(d *data, e engine.Event) ([]engine.Action, error) {
				d.Items = append(d.Items, e.ID)
				d.Tags["submitted"] = 1
				return []engine.Action{{Type: "notify", Data: payload}}, nil
			},
		},
		engine.Transition[data]{From: "review", Event: "approve", To: "approved"},
		engine.Transition[data]{From: "approved", Event: "touch", To: "approved"},
	)
	m := def.New("draft", initial())
	before := engine.Snapshot[data]{State: "draft", Data: initial()}

	d := decide(t, m, "submit")
	checkSnapshot(t, m, before)
	edited := data{Tags: map[string]int{"a": 1, "submitted": 1}, Items: []string{"x", "1"}}
	if !d.Handled || d.From != "draft" || d.To != "review" || d.BaseRevision != 0 {
		t.Fatalf("decision = %+v", d)
	}
	if !reflect.DeepEqual(d.Data, edited) {
		t.Fatalf("data = %+v, want %+v", d.Data, edited)
	}
	want := []engine.Action{{Type: "notify", Data: json.RawMessage(`{"to":"team"}`)}}
	if !reflect.DeepEqual(d.Actions, want) {
		t.Fatalf("actions = %+v, want %+v", d.Actions, want)
	}
	payload[0] = '!'
	if !reflect.DeepEqual(d.Actions, want) {
		t.Fatalf("actions share the callback's bytes: %s", d.Actions[0].Data)
	}
	commit(t, m, d)
	checkSnapshot(t, m, engine.Snapshot[data]{State: "review", Data: edited, Revision: 1})

	commit(t, m, decide(t, m, "approve"))
	checkSnapshot(t, m, engine.Snapshot[data]{State: "approved", Data: edited, Revision: 2})

	commit(t, m, decide(t, m, "touch"))
	checkSnapshot(t, m, engine.Snapshot[data]{State: "approved", Data: edited, Revision: 3})
}

func TestGuardsAreIsolated(t *testing.T) {
	check := func(name string, d data, e engine.Event) {
		if !reflect.DeepEqual(d, initial()) || string(e.Data) != `{"n":1}` {
			t.Errorf("%s saw data %+v, event %s", name, d, e.Data)
		}
	}
	var followed bool
	def := define(t,
		engine.Transition[data]{From: "s", Event: "go", To: "no", Guard: func(d data, e engine.Event) bool {
			mutate(d)
			e.Data[0] = '!'
			return false
		}},
		engine.Transition[data]{
			From:  "s",
			Event: "go",
			To:    "yes",
			Guard: func(d data, e engine.Event) bool {
				check("winning guard", d, e)
				mutate(d)
				e.Data[0] = '!'
				return true
			},
			Callback: func(d *data, e engine.Event) ([]engine.Action, error) {
				check("callback", *d, e)
				return nil, nil
			},
		},
		engine.Transition[data]{From: "s", Event: "go", To: "no", Guard: func(d data, e engine.Event) bool {
			followed = true
			check("following guard", d, e)
			return false
		}},
	)
	m := def.New("s", initial())
	e := event("go")
	d, err := m.Decide(e, 0)
	if err != nil {
		t.Fatalf("Decide: %v", err)
	}
	if !followed {
		t.Fatal("guard after the winning guard was not called")
	}
	if !d.Handled || d.To != "yes" || !reflect.DeepEqual(d.Data, initial()) {
		t.Fatalf("decision = %+v", d)
	}
	if string(e.Data) != `{"n":1}` {
		t.Fatalf("caller's event data changed: %s", e.Data)
	}
	checkSnapshot(t, m, engine.Snapshot[data]{State: "s", Data: initial()})
}

func TestNoMatch(t *testing.T) {
	never := func(data, engine.Event) bool { return false }
	def := define(t,
		engine.Transition[data]{From: "s", Event: "go", Guard: never, To: "a"},
		engine.Transition[data]{From: "s", Event: "go", Guard: never, To: "b"},
	)
	m := def.New("s", initial())
	for _, typ := range []engine.EventType{"unknown", "go"} {
		d := decide(t, m, typ)
		if want := (engine.Decision[data]{From: "s"}); !reflect.DeepEqual(d, want) {
			t.Fatalf("%s: decision = %+v, want %+v", typ, d, want)
		}
		if err := m.Commit(d); !errors.Is(err, engine.ErrInvalidDecision) {
			t.Fatalf("%s: Commit = %v", typ, err)
		}
		d.Handled = true
		if err := m.Commit(d); !errors.Is(err, engine.ErrInvalidDecision) {
			t.Fatalf("%s: Commit of edited decision = %v", typ, err)
		}
	}
	checkSnapshot(t, m, engine.Snapshot[data]{State: "s", Data: initial()})
}

func TestAmbiguous(t *testing.T) {
	always := func(data, engine.Event) bool { return true }
	called := func(*data, engine.Event) ([]engine.Action, error) {
		t.Error("callback called")
		return nil, nil
	}
	def := define(t,
		engine.Transition[data]{From: "s", Event: "go", Guard: always, To: "a", Callback: called},
		engine.Transition[data]{From: "s", Event: "go", Guard: always, To: "b", Callback: called},
	)
	m := def.New("s", initial())
	d, err := m.Decide(event("go"), 0)
	if !errors.Is(err, engine.ErrAmbiguous) {
		t.Fatalf("Decide = %v", err)
	}
	checkZero(t, d)
	checkSnapshot(t, m, engine.Snapshot[data]{State: "s", Data: initial()})
}

func TestStaleRevision(t *testing.T) {
	var calls int
	def := define(t, engine.Transition[data]{
		From:  "s",
		Event: "go",
		To:    "s",
		Guard: func(data, engine.Event) bool {
			calls++
			return true
		},
		Callback: func(d *data, _ engine.Event) ([]engine.Action, error) {
			calls++
			d.Items = append(d.Items, "again")
			return nil, nil
		},
	})
	m := def.New("s", initial())

	d, err := m.Decide(event("go"), 1)
	if !errors.Is(err, engine.ErrStaleRevision) {
		t.Fatalf("Decide = %v", err)
	}
	checkZero(t, d)
	if calls != 0 {
		t.Fatalf("guard or callback called %d times", calls)
	}

	first := decide(t, m, "go")
	second := decide(t, m, "go")
	commit(t, m, first)
	want := m.Snapshot()
	for _, stale := range []engine.Decision[data]{second, first} {
		if err := m.Commit(stale); !errors.Is(err, engine.ErrStaleRevision) {
			t.Fatalf("Commit = %v", err)
		}
		stale.BaseRevision = want.Revision
		if err := m.Commit(stale); !errors.Is(err, engine.ErrStaleRevision) {
			t.Fatalf("Commit of edited decision = %v", err)
		}
		checkSnapshot(t, m, want)
	}
}

func TestCallbackFailure(t *testing.T) {
	boom := errors.New("boom")
	def := define(t, engine.Transition[data]{
		From:  "s",
		Event: "go",
		To:    "t",
		Callback: func(d *data, _ engine.Event) ([]engine.Action, error) {
			mutate(*d)
			return []engine.Action{{Type: "escape"}}, boom
		},
	})
	m := def.New("s", initial())
	d, err := m.Decide(event("go"), 0)
	if !errors.Is(err, boom) {
		t.Fatalf("Decide = %v", err)
	}
	checkZero(t, d)
	checkSnapshot(t, m, engine.Snapshot[data]{State: "s", Data: initial()})
}

func TestDataIsolation(t *testing.T) {
	def := define(t, engine.Transition[data]{From: "s", Event: "go", To: "t"})
	given := initial()
	m := def.New("s", given)
	mutate(given)
	mutate(m.Snapshot().Data)
	checkSnapshot(t, m, engine.Snapshot[data]{State: "s", Data: initial()})

	d := decide(t, m, "go")
	commit(t, m, d)
	mutate(d.Data)
	checkSnapshot(t, m, engine.Snapshot[data]{State: "t", Data: initial(), Revision: 1})
}

func TestIndependentInstances(t *testing.T) {
	def := define(t, engine.Transition[data]{From: "s", Event: "go", To: "t"})
	a := def.New("s", initial())
	b := def.New("s", initial())
	d := decide(t, a, "go")
	if err := b.Commit(d); !errors.Is(err, engine.ErrInvalidDecision) {
		t.Fatalf("Commit on other machine = %v", err)
	}
	if err := b.Commit(engine.Decision[data]{}); !errors.Is(err, engine.ErrInvalidDecision) {
		t.Fatalf("Commit of zero decision = %v", err)
	}
	commit(t, a, d)
	checkSnapshot(t, a, engine.Snapshot[data]{State: "t", Data: initial(), Revision: 1})
	checkSnapshot(t, b, engine.Snapshot[data]{State: "s", Data: initial()})

	commit(t, b, decide(t, b, "go"))
	checkSnapshot(t, b, engine.Snapshot[data]{State: "t", Data: initial(), Revision: 1})
	checkSnapshot(t, a, engine.Snapshot[data]{State: "t", Data: initial(), Revision: 1})
}

func TestTableOwnership(t *testing.T) {
	rows := []engine.Transition[data]{{From: "s", Event: "go", To: "t"}}
	def := define(t, rows...)
	rows[0].To = "changed"
	got := def.Transitions()
	if len(got) != 1 || got[0].To != "t" {
		t.Fatalf("Transitions = %+v", got)
	}
	got[0].To = "changed"
	if to := def.Transitions()[0].To; to != "t" {
		t.Fatalf("To = %q after editing the returned table", to)
	}

	m := def.New("s", initial())
	d := decide(t, m, "go")
	if d.To != "t" {
		t.Fatalf("To = %q", d.To)
	}
	d.To = "elsewhere"
	commit(t, m, d)
	if state := m.Snapshot().State; state != "t" {
		t.Fatalf("state = %q, want t", state)
	}
}

func TestConstructionErrors(t *testing.T) {
	valid := engine.Transition[data]{From: "s", Event: "go", To: "t"}
	noFrom, noEvent, noTo := valid, valid, valid
	noFrom.From = ""
	noEvent.Event = ""
	noTo.To = ""
	tests := []struct {
		name  string
		clone func(data) data
		row   engine.Transition[data]
	}{
		{"nil clone", nil, valid},
		{"empty From", cloneData, noFrom},
		{"empty Event", cloneData, noEvent},
		{"empty To", cloneData, noTo},
	}
	for _, tt := range tests {
		def, err := engine.NewDefinition(tt.clone, []engine.Transition[data]{tt.row})
		if err == nil || def != nil {
			t.Errorf("%s: NewDefinition = %v, %v; want an error", tt.name, def, err)
		}
	}
}
