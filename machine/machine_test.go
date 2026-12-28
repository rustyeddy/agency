package machine_test

import (
	"encoding/json"
	"errors"
	"maps"
	"reflect"
	"slices"
	"testing"

	"github.com/rustyeddy/agency/action"
	"github.com/rustyeddy/agency/event"
	"github.com/rustyeddy/agency/machine"
)

type data struct {
	Counts map[string]int
	Log    []string
}

func clone(d data) data {
	return data{Counts: maps.Clone(d.Counts), Log: slices.Clone(d.Log)}
}

func initial() data {
	return data{Counts: map[string]int{"n": 1}, Log: []string{"start"}}
}

// scribble mutates both the map and the slice in place.
func scribble(d data) {
	d.Counts["n"] = 99
	d.Log[0] = "scribbled"
}

func define(t *testing.T, rows ...machine.Transition[data]) *machine.Definition[data] {
	t.Helper()
	def, err := machine.NewDefinition(clone, rows)
	if err != nil {
		t.Fatalf("NewDefinition: %v", err)
	}
	return def
}

func decide(t *testing.T, m *machine.Machine[data], typ event.Type) machine.Decision[data] {
	t.Helper()
	d, err := m.Decide(event.Event{Type: typ}, m.Snapshot().Revision)
	if err != nil {
		t.Fatalf("Decide(%q): %v", typ, err)
	}
	return d
}

func commit(t *testing.T, m *machine.Machine[data], d machine.Decision[data]) {
	t.Helper()
	if err := m.Commit(d); err != nil {
		t.Fatalf("Commit: %v", err)
	}
}

func wantSnapshot(t *testing.T, m *machine.Machine[data], state machine.State, d data, revision uint64) {
	t.Helper()
	want := machine.Snapshot[data]{State: state, Data: d, Revision: revision}
	if got := m.Snapshot(); !reflect.DeepEqual(got, want) {
		t.Fatalf("Snapshot = %+v, want %+v", got, want)
	}
}

func wantZero(t *testing.T, d machine.Decision[data]) {
	t.Helper()
	if !reflect.DeepEqual(d, machine.Decision[data]{}) {
		t.Fatalf("decision = %+v, want zero", d)
	}
}

func record(d *data, e event.Event) ([]action.Action, error) {
	d.Counts["n"]++
	d.Log = append(d.Log, string(e.Type))
	return []action.Action{{Type: "note", Data: json.RawMessage(`{"ok":true}`)}}, nil
}

func always(data, event.Event) bool { return true }

func never(data, event.Event) bool { return false }

func TestNormalTransitions(t *testing.T) {
	m := define(t,
		machine.Transition[data]{From: "a", Event: "go", Guard: always, To: "b", Callback: record},
		machine.Transition[data]{From: "a", Event: "go", Guard: never, To: "z"},
		machine.Transition[data]{From: "b", Event: "stay", To: "b", Callback: record},
		machine.Transition[data]{From: "b", Event: "next", To: "c"},
	).New("a", initial())

	d := decide(t, m, "go")
	wantSnapshot(t, m, "a", initial(), 0)
	after := data{Counts: map[string]int{"n": 2}, Log: []string{"start", "go"}}
	actions := []action.Action{{Type: "note", Data: json.RawMessage(`{"ok":true}`)}}
	if !d.Handled || d.From != "a" || d.To != "b" || d.BaseRevision != 0 {
		t.Fatalf("decision = %+v", d)
	}
	if !reflect.DeepEqual(d.Data, after) || !reflect.DeepEqual(d.Actions, actions) {
		t.Fatalf("data = %+v, actions = %+v", d.Data, d.Actions)
	}
	commit(t, m, d)
	wantSnapshot(t, m, "b", after, 1)

	commit(t, m, decide(t, m, "stay"))
	after = data{Counts: map[string]int{"n": 3}, Log: []string{"start", "go", "stay"}}
	wantSnapshot(t, m, "b", after, 2)

	d = decide(t, m, "next")
	if d.BaseRevision != 2 || len(d.Actions) != 0 {
		t.Fatalf("decision = %+v", d)
	}
	commit(t, m, d)
	wantSnapshot(t, m, "c", after, 3)
}

func TestGuardsAreIsolated(t *testing.T) {
	check := func(name string, d data, e event.Event) {
		if !reflect.DeepEqual(d, initial()) || string(e.Data) != "abc" {
			t.Errorf("%s saw data %+v, event data %q", name, d, e.Data)
		}
	}
	mutate := func(result bool) machine.Guard[data] {
		return func(d data, e event.Event) bool {
			check("guard", d, e)
			scribble(d)
			e.Data[0] = 'x'
			return result
		}
	}
	m := define(t,
		machine.Transition[data]{From: "a", Event: "go", Guard: mutate(false), To: "z"},
		machine.Transition[data]{From: "a", Event: "go", Guard: mutate(true), To: "b",
			Callback: func(d *data, e event.Event) ([]action.Action, error) {
				check("callback", *d, e)
				return nil, nil
			}},
		machine.Transition[data]{From: "a", Event: "go", Guard: mutate(false), To: "z"},
	).New("a", initial())

	e := event.Event{Type: "go", Data: json.RawMessage("abc")}
	d, err := m.Decide(e, 0)
	if err != nil || !d.Handled || d.To != "b" {
		t.Fatalf("decision = %+v, err = %v", d, err)
	}
	if string(e.Data) != "abc" || !reflect.DeepEqual(d.Data, initial()) {
		t.Fatalf("event data = %q, data = %+v", e.Data, d.Data)
	}
	wantSnapshot(t, m, "a", initial(), 0)
}

func TestNoMatch(t *testing.T) {
	def := define(t,
		machine.Transition[data]{From: "a", Event: "go", Guard: never, To: "b"},
		machine.Transition[data]{From: "a", Event: "go", Guard: never, To: "c"},
	)
	for _, typ := range []event.Type{"unknown", "go"} {
		m := def.New("a", initial())
		d := decide(t, m, typ)
		if d.Handled || d.From != "a" || d.BaseRevision != 0 {
			t.Fatalf("%s: decision = %+v", typ, d)
		}
		if err := m.Commit(d); !errors.Is(err, machine.ErrInvalidDecision) {
			t.Fatalf("%s: Commit = %v", typ, err)
		}
		d.Handled = true
		if err := m.Commit(d); !errors.Is(err, machine.ErrInvalidDecision) {
			t.Fatalf("%s: Commit of edited decision = %v", typ, err)
		}
		wantSnapshot(t, m, "a", initial(), 0)
	}
}

func TestAmbiguous(t *testing.T) {
	called := false
	callback := func(*data, event.Event) ([]action.Action, error) {
		called = true
		return nil, nil
	}
	// A nil guard also always matches, so it overlaps a matching guard.
	for name, second := range map[string]machine.Guard[data]{"two guards": always, "nil guard": nil} {
		m := define(t,
			machine.Transition[data]{From: "a", Event: "go", Guard: always, To: "b", Callback: callback},
			machine.Transition[data]{From: "a", Event: "go", Guard: second, To: "c", Callback: callback},
		).New("a", initial())

		d, err := m.Decide(event.Event{Type: "go"}, 0)
		if !errors.Is(err, machine.ErrAmbiguous) {
			t.Fatalf("%s: Decide error = %v", name, err)
		}
		wantZero(t, d)
		if called {
			t.Fatalf("%s: a callback ran", name)
		}
		wantSnapshot(t, m, "a", initial(), 0)
	}
}

func TestStaleRevision(t *testing.T) {
	guards, callbacks := 0, 0
	m := define(t, machine.Transition[data]{From: "a", Event: "go", To: "a",
		Guard: func(data, event.Event) bool {
			guards++
			return true
		},
		Callback: func(d *data, e event.Event) ([]action.Action, error) {
			callbacks++
			return record(d, e)
		}},
	).New("a", initial())

	d, err := m.Decide(event.Event{Type: "go"}, 1)
	if !errors.Is(err, machine.ErrStaleRevision) {
		t.Fatalf("Decide error = %v", err)
	}
	wantZero(t, d)
	if guards != 0 || callbacks != 0 {
		t.Fatalf("guards = %d, callbacks = %d, want none", guards, callbacks)
	}

	first, second := decide(t, m, "go"), decide(t, m, "go")
	commit(t, m, first)
	want := m.Snapshot()

	edited := second
	edited.BaseRevision = want.Revision
	for name, stale := range map[string]machine.Decision[data]{"second": second, "twice": first, "edited": edited} {
		if err := m.Commit(stale); !errors.Is(err, machine.ErrStaleRevision) {
			t.Fatalf("%s: Commit = %v", name, err)
		}
		wantSnapshot(t, m, want.State, want.Data, want.Revision)
	}
}

func TestCallbackError(t *testing.T) {
	failure := errors.New("failure")
	m := define(t, machine.Transition[data]{From: "a", Event: "go", To: "b",
		Callback: func(d *data, _ event.Event) ([]action.Action, error) {
			scribble(*d)
			return []action.Action{{Type: "note"}}, failure
		}},
	).New("a", initial())

	d, err := m.Decide(event.Event{Type: "go"}, 0)
	if !errors.Is(err, failure) {
		t.Fatalf("Decide error = %v", err)
	}
	wantZero(t, d)
	wantSnapshot(t, m, "a", initial(), 0)
}

func TestIsolation(t *testing.T) {
	shared := json.RawMessage("abc")
	produced := []action.Action{{Type: "note", Data: shared}}
	def := define(t, machine.Transition[data]{From: "a", Event: "go", To: "a",
		Callback: func(*data, event.Event) ([]action.Action, error) {
			return produced, nil
		}},
	)
	input := initial()
	m := def.New("a", input)

	scribble(input)
	wantSnapshot(t, m, "a", initial(), 0)

	scribble(m.Snapshot().Data)
	wantSnapshot(t, m, "a", initial(), 0)

	d := decide(t, m, "go")
	produced[0].Type = "changed"
	shared[0] = 'x'
	if d.Actions[0].Type != "note" || string(d.Actions[0].Data) != "abc" {
		t.Fatalf("actions = %+v", d.Actions)
	}
	commit(t, m, d)
	scribble(d.Data)
	wantSnapshot(t, m, "a", initial(), 1)
}

func TestIndependentMachines(t *testing.T) {
	def := define(t, machine.Transition[data]{From: "a", Event: "go", To: "b", Callback: record})
	one, two := def.New("a", initial()), def.New("a", initial())

	d := decide(t, one, "go")
	if err := two.Commit(d); !errors.Is(err, machine.ErrInvalidDecision) {
		t.Fatalf("Commit on another machine = %v", err)
	}
	if err := two.Commit(machine.Decision[data]{}); !errors.Is(err, machine.ErrInvalidDecision) {
		t.Fatalf("Commit of zero decision = %v", err)
	}
	wantSnapshot(t, two, "a", initial(), 0)

	commit(t, one, d)
	wantSnapshot(t, one, "b", d.Data, 1)
	wantSnapshot(t, two, "a", initial(), 0)
}

func TestTableOwnership(t *testing.T) {
	rows := []machine.Transition[data]{{From: "a", Event: "go", To: "b"}}
	def := define(t, rows...)
	rows[0].To = "z"
	def.Transitions()[0].To = "z"
	if got := def.Transitions()[0].To; got != "b" {
		t.Fatalf("To = %q, want b", got)
	}

	m := def.New("a", initial())
	d := decide(t, m, "go")
	if d.To != "b" {
		t.Fatalf("Decision.To = %q, want b", d.To)
	}
	d.To = "z"
	commit(t, m, d)
	wantSnapshot(t, m, "b", initial(), 1)
}

func TestNewDefinitionErrors(t *testing.T) {
	row := machine.Transition[data]{From: "a", Event: "go", To: "b"}
	noFrom, noEvent, noTo := row, row, row
	noFrom.From, noEvent.Event, noTo.To = "", "", ""

	tests := map[string]struct {
		clone func(data) data
		row   machine.Transition[data]
	}{
		"nil clone":   {nil, row},
		"empty From":  {clone, noFrom},
		"empty Event": {clone, noEvent},
		"empty To":    {clone, noTo},
	}
	for name, tt := range tests {
		def, err := machine.NewDefinition(tt.clone, []machine.Transition[data]{tt.row})
		if err == nil || def != nil {
			t.Errorf("%s: definition = %v, error = %v", name, def, err)
		}
	}
}
