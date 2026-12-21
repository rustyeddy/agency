package metrics

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/rustyeddy/agency/internal/journal"
)

func openJ(t *testing.T) journal.Journal {
	t.Helper()
	j, err := journal.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return j
}

func ms64(p *int64) any {
	if p == nil {
		return nil
	}
	return *p
}

// putRunElapsed writes a finished run whose wall-clock finish is finish after
// its start (negative after a correction) and whose measured elapsed time is
// elapsed; a nil elapsed is an older record.
func putRunElapsed(t *testing.T, j journal.Journal, id string, start time.Time, finish time.Duration, elapsed *time.Duration, status string) {
	run := map[string]any{"id": id, "workflow": "wf", "status": "running", "started_at": start}
	put(t, j, "run", id, 1, start, run)
	run["status"], run["finished_at"] = status, start.Add(finish)
	if elapsed != nil {
		run["elapsed_ns"] = int64(*elapsed)
	}
	put(t, j, "run", id, 2, start.Add(finish), run)
}

func dp(d time.Duration) *time.Duration { return &d }

// Model and tool time are cumulative work and can overlap each other and add
// up past the run's wall time; the wall time is the run's own measurement and
// is never inflated by its children.
func TestOverlappingChildrenDoNotInflateWallTime(t *testing.T) {
	j := openJ(t)
	s := time.Second
	putRunElapsed(t, j, "r1", t0, 10*s, dp(10*s), "succeeded")
	putCall(t, j, "r1", "a", 1, 1, t0, 8*s, map[string]any{"attempt_kind": "first", "elapsed_ns": int64(8 * s)})
	putCall(t, j, "r1", "b", 2, 1, t0.Add(s), 7*s, map[string]any{"attempt_kind": "first", "elapsed_ns": int64(7 * s)})
	put(t, j, "tool_call", "r1/a/tool-1", 1, t0, map[string]any{"run_id": "r1", "agent_id": "a", "model_call": 1,
		"started_at": t0.Add(2 * s), "finished_at": t0.Add(8 * s), "elapsed_ns": int64(6 * s)})
	row := mustCollect(t, j, Filter{}).Totals
	if ms64(row.WallMS) != int64(10000) || ms64(row.ModelMS) != int64(15000) || ms64(row.ToolMS) != int64(6000) {
		t.Fatalf("wall %v model %v tool %v", ms64(row.WallMS), ms64(row.ModelMS), ms64(row.ToolMS))
	}
}

// A recorded elapsed time wins over timestamps a clock correction distorted,
// including on failed and canceled runs. An older record falls back to its
// timestamps, counted as such, and is unknown when they run backwards.
func TestElapsedWinsOverCorrectedTimestamps(t *testing.T) {
	j := openJ(t)
	s := time.Second
	putRunElapsed(t, j, "measured", t0, -time.Hour, dp(5*s), "failed")                 // Clock set back an hour.
	putRunElapsed(t, j, "canceled", t0.Add(time.Hour), time.Hour, dp(2*s), "canceled") // Clock set forward.
	putRunElapsed(t, j, "legacy", t0.Add(2*time.Hour), 3*s, nil, "succeeded")
	putRunElapsed(t, j, "legacy-backwards", t0.Add(3*time.Hour), -s, nil, "succeeded")
	rep := mustCollect(t, j, Filter{})
	row := rep.Totals
	if ms64(row.WallMS) != int64(10000) || row.WallCoverage != (Coverage{Known: 3, Of: 4}) || row.WallFromTimestamps != 1 {
		t.Fatalf("wall %v %+v, %d from timestamps", ms64(row.WallMS), row.WallCoverage, row.WallFromTimestamps)
	}
	var tbl bytes.Buffer
	if err := rep.WriteTable(&tbl); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(tbl.String(), "10s (3/4, 1 from timestamps)") {
		t.Errorf("table:\n%s", tbl.String())
	}
}

// A measured zero is a known 0; a duration with neither elapsed time nor
// usable timestamps is unknown, never 0.
func TestMeasuredZeroAndMissingDurations(t *testing.T) {
	j := openJ(t)
	putRunElapsed(t, j, "r1", t0, 0, dp(0), "succeeded")
	putCall(t, j, "r1", "a", 1, 1, t0, 0, map[string]any{"attempt_kind": "first", "elapsed_ns": 0})
	putCall(t, j, "r1", "a", 2, 1, time.Time{}, 0, map[string]any{"attempt_kind": "first", "started_at": nil, "finished_at": nil})
	put(t, j, "tool_call", "r1/a/tool-1", 1, t0, map[string]any{"run_id": "r1", "agent_id": "a", "model_call": 1, "elapsed_ns": 0})
	put(t, j, "tool_call", "r1/a/tool-2", 1, t0, map[string]any{"run_id": "r1", "agent_id": "a", "model_call": 1, "status": "canceled"})
	row := mustCollect(t, j, Filter{}).Totals
	if ms64(row.WallMS) != int64(0) || row.WallCoverage != (Coverage{1, 1}) {
		t.Errorf("wall %v %+v", ms64(row.WallMS), row.WallCoverage)
	}
	if ms64(row.ModelMS) != int64(0) || row.ModelCoverage != (Coverage{1, 2}) {
		t.Errorf("model %v %+v", ms64(row.ModelMS), row.ModelCoverage)
	}
	if ms64(row.ToolMS) != int64(0) || row.ToolCoverage != (Coverage{1, 2}) {
		t.Errorf("tool %v %+v", ms64(row.ToolMS), row.ToolCoverage)
	}
}

// Records written before attempt_kind are classified from what they say: a
// later attempt that a fallback served right after an attempt it did not is a
// switch, anything else after the first is a retry.
func TestOlderRecordsAttemptKindsAreInferred(t *testing.T) {
	j := openJ(t)
	putRun(t, j, "r1", t0, time.Second)
	fb := map[string]any{"fallback_from": "plan/m"}
	putCall(t, j, "r1", "a", 1, 1, t0, 0, map[string]any{"billing": "plan", "status": "error"})
	putCall(t, j, "r1", "a", 2, 2, t0, 0, fb)                                                           // Switch.
	putCall(t, j, "r1", "b", 3, 1, t0, 0, map[string]any{"status": "error"})                            // First.
	putCall(t, j, "r1", "b", 4, 2, t0, 0, nil)                                                          // Retry.
	putCall(t, j, "r1", "c", 5, 1, t0, 0, map[string]any{"fallback_from": "plan/m", "status": "error"}) // Switched before the call.
	putCall(t, j, "r1", "c", 6, 2, t0, 0, fb)                                                           // Retry on the fallback.
	row := mustCollect(t, j, Filter{}).Totals
	if row.Calls != 3 || row.Retries != 2 || row.FallbackSwitches != 1 || row.Attempts != 6 || row.FallbackAttempts != 3 {
		t.Fatalf("row = %+v", row)
	}
}

// Each token count has its own coverage. In records without usage_complete a
// 0 next to a positive count may have been a missing count, so it is unknown;
// with usage_complete a 0 is a reported 0 and an absent count is unknown.
func TestTokenCountsKeepTheirOwnCoverage(t *testing.T) {
	j := openJ(t)
	putRun(t, j, "r1", t0, time.Second)
	putCall(t, j, "r1", "a", 1, 1, t0, 0, map[string]any{"usage_reported": true, "input_tokens": 0, "output_tokens": 5})
	putCall(t, j, "r1", "a", 2, 1, t0, 0, map[string]any{"usage_reported": true, "usage_complete": false, "input_tokens": 0})
	putCall(t, j, "r1", "a", 3, 1, t0, 0, map[string]any{"usage_reported": true, "usage_complete": true, "input_tokens": 0, "output_tokens": 0, "cost_usd": 0})
	row := mustCollect(t, j, Filter{}).Totals
	if ms64(row.InputTokens) != int64(0) || row.InputTokenCoverage != (Coverage{2, 3}) ||
		ms64(row.OutputTokens) != int64(5) || row.OutputTokenCoverage != (Coverage{2, 3}) ||
		row.TokenCoverage != (Coverage{1, 3}) || row.EstimateCoverage != (Coverage{1, 3}) {
		t.Fatalf("row = %+v", row)
	}
}

func mustCollect(t *testing.T, j journal.Journal, f Filter) Report {
	t.Helper()
	rep, err := Collect(j, f)
	if err != nil {
		t.Fatal(err)
	}
	return rep
}
