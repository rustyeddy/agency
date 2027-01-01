package metrics

import (
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/rustyeddy/agency/internal/journal"
)

func TestByStep(t *testing.T) {
	j, err := journal.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := time.Second
	at := map[string]any{"step": 1, "state": "drafting"}
	putCall(t, j, "r1", "a", 1, 1, t0, s, at)
	putCall(t, j, "r1", "a", 2, 1, t0, s, map[string]any{"step": 2, "state": "reviewing"})
	putCall(t, j, "r1", "a", 3, 1, t0, s, nil) // An old record, with no step.
	tool := func(n string, extra map[string]any) {
		p := map[string]any{"run_id": "r1", "agent_id": "a", "started_at": t0, "finished_at": t0.Add(s)}
		maps.Copy(p, extra)
		put(t, j, "tool_call", "r1/a/tool-"+n, 1, t0, p)
	}
	// A matched tool call takes its model call's step, not its own.
	tool("1", map[string]any{"model_call": 1, "step": 9, "state": "other"})
	// An unmatched one, as a read before a plan call, uses its own.
	tool("2", map[string]any{"model_call": 0, "step": 2, "state": "reviewing"})
	tool("3", map[string]any{"model_call": 0})

	rep, err := Collect(j, Filter{By: ByStep})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string][2]int{}
	for _, row := range rep.Groups {
		got[row.Group] = [2]int{row.Calls, row.ToolCalls}
	}
	want := map[string][2]int{"(unknown)": {1, 1}, "r1 / 1 / drafting": {1, 1}, "r1 / 2 / reviewing": {1, 1}}
	if !maps.Equal(got, want) {
		t.Errorf("groups = %v, want %v", got, want)
	}
	if !slices.Contains(Dimensions, ByStep) || Dimensions[len(Dimensions)-1] != ByStep {
		t.Errorf("Dimensions = %v", Dimensions)
	}
}
