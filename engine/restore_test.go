package engine_test

import (
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/rustyeddy/agency/engine"
)

func TestRestore(t *testing.T) {
	def, err := engine.NewDefinition(slices.Clone[[]string], []engine.Transition[[]string]{
		{From: "review", Event: "approve", To: "approved"},
	})
	if err != nil {
		t.Fatal(err)
	}
	data := []string{"a"}
	m := def.Restore("review", data, 7)
	data[0] = "changed"

	s := m.Snapshot()
	if s.State != "review" || s.Revision != 7 || !slices.Equal(s.Data, []string{"a"}) {
		t.Fatalf("snapshot = %+v", s)
	}
	d, err := m.Decide(engine.Event{Type: "approve"}, 7)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Commit(d); err != nil {
		t.Fatal(err)
	}
	if got := m.Snapshot().Revision; got != 8 {
		t.Fatalf("revision = %d, want 8", got)
	}
}

func TestDecodeTimerAction(t *testing.T) {
	deadline := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	p, err := engine.DecodeTimerAction(engine.StartTimer("review", 2, deadline))
	if err != nil || p.Name != "review" || p.Generation != 2 || !p.Deadline.Equal(deadline) {
		t.Fatalf("start = %+v, %v", p, err)
	}
	p, err = engine.DecodeTimerAction(engine.CancelTimer("review", 2))
	if err != nil || p.Name != "review" || p.Generation != 2 {
		t.Fatalf("cancel = %+v, %v", p, err)
	}

	for name, a := range map[string]engine.Action{
		"other type":    {Type: "document.publish", Data: json.RawMessage(`{"name":"review","generation":1}`)},
		"no data":       {Type: engine.ActionStartTimer},
		"no name":       engine.CancelTimer("", 1),
		"generation 0":  engine.CancelTimer("review", 0),
		"zero deadline": engine.StartTimer("review", 1, time.Time{}),
	} {
		if _, err := engine.DecodeTimerAction(a); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}
