package metrics

import (
	"bytes"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rustyeddy/agency/internal/journal"
)

var t0 = time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)

func put(t *testing.T, j journal.Journal, kind, id string, rev int, at time.Time, payload map[string]any) {
	t.Helper()
	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	r := journal.Record{ID: id, Kind: kind, Revision: rev, RevisionID: journal.RevisionID(id, rev), SchemaVersion: 1, CreatedAt: at, Payload: data}
	if rev > 1 {
		r.SupersedesRevisionID = journal.RevisionID(id, rev-1)
	}
	if err := j.Append(r); err != nil {
		t.Fatal(err)
	}
}

func putRun(t *testing.T, j journal.Journal, id string, start time.Time, finish time.Duration) {
	run := map[string]any{"id": id, "workflow": "wf", "status": "running", "started_at": start}
	put(t, j, "run", id, 1, start, run)
	if finish >= 0 {
		run["status"], run["finished_at"] = "succeeded", start.Add(finish)
		put(t, j, "run", id, 2, start.Add(finish), run)
	}
}

// putCall writes a model_call; extra fields override the defaults.
func putCall(t *testing.T, j journal.Journal, run, agent string, n, attempt int, start time.Time, dur time.Duration, extra map[string]any) {
	p := map[string]any{"run_id": run, "agent_id": agent, "role": "role-" + agent, "provider": "p1", "model": "m1",
		"call": n, "attempt": attempt, "status": "ok", "started_at": start, "finished_at": start.Add(dur)}
	for k, v := range extra {
		if v == nil {
			delete(p, k)
		} else {
			p[k] = v
		}
	}
	if start.IsZero() {
		start = t0
	}
	put(t, j, "model_call", run+"/"+agent+"/call-"+itoa(n), 1, start, p)
}

func itoa(n int) string { return string(rune('0' + n)) }

// fixture builds a journal with old-style, unknown-usage, refused, reported-cost
// (with and without tokens), BYOK, retried and unfinished-run records.
func fixture(t *testing.T) (string, *journal.Files) {
	dir := t.TempDir()
	j, err := journal.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	s := time.Second
	putRun(t, j, "r1", t0, 10*s)
	putRun(t, j, "r2", t0.AddDate(0, 0, 1), -1) // Never finished.
	putRun(t, j, "r3", t0.AddDate(0, 0, 2), 0)  // Dry run: no calls.

	// Connection failure: unknown usage; then the retry succeeds.
	putCall(t, j, "r1", "a", 1, 1, t0, s, map[string]any{"status": "error", "usage_reported": false})
	putCall(t, j, "r1", "a", 2, 2, t0.Add(s), 2*s, map[string]any{"usage_reported": true, "input_tokens": 100, "output_tokens": 50, "cost_usd": 0.001,
		"served_model": "s1", "served_provider": "up1"})
	// Refused response: billed usage, status error.
	putCall(t, j, "r1", "b", 3, 1, t0, s, map[string]any{"status": "error", "usage_reported": true, "input_tokens": 10, "output_tokens": 5, "cost_usd": 0.0002,
		"served_model": "s1", "served_provider": "up1"})
	// Reported cost without tokens.
	putCall(t, j, "r1", "b", 4, 1, t0, s, map[string]any{"status": "error", "usage_reported": false, "reported_cost": 0.5, "reported_cost_unit": "credits",
		"served_model": "s2", "served_provider": "up2"})
	// Old records: zeros mean zero or unknown; no timestamps.
	putCall(t, j, "r1", "c", 5, 0, time.Time{}, 0, map[string]any{"usage_reported": nil, "started_at": nil, "finished_at": nil, "input_tokens": 0, "output_tokens": 0, "cost_usd": 0})
	putCall(t, j, "r1", "c", 6, 0, time.Time{}, 0, map[string]any{"usage_reported": nil, "started_at": nil, "finished_at": nil, "input_tokens": 40, "output_tokens": 20, "cost_usd": 0.0003})
	// BYOK with tokens, reported cost but no price for an estimate.
	putCall(t, j, "r1", "d", 7, 1, t0, s, map[string]any{"usage_reported": true, "input_tokens": 5, "output_tokens": 5, "reported_cost": 0.2,
		"reported_cost_unit": "credits", "byok": true, "served_model": "s2", "served_provider": "up2"})
	// The unfinished run's call.
	putCall(t, j, "r2", "a", 8, 1, t0.AddDate(0, 0, 1), s, map[string]any{"usage_reported": true, "input_tokens": 7, "output_tokens": 3})

	put(t, j, "tool_call", "r1/a/tool-1", 1, t0, map[string]any{"run_id": "r1", "agent_id": "a", "tool": "x", "model_call": 2,
		"arguments": map[string]any{"secret": "do-not-print"}, "started_at": t0, "finished_at": t0.Add(3 * s)})
	return dir, j
}

func TestCollectCoverageAndAttempts(t *testing.T) {
	_, j := fixture(t)
	rep, err := Collect(j, Filter{})
	if err != nil {
		t.Fatal(err)
	}
	tot := rep.Totals
	want := func(name string, got, want any) {
		t.Helper()
		if got != want {
			t.Errorf("%s = %v, want %v", name, got, want)
		}
	}
	want("runs", tot.Runs, 3)
	want("unfinished", tot.UnfinishedRuns, 1)
	want("calls", tot.Calls, 7)
	want("attempts", tot.Attempts, 8)
	want("retries", tot.Retries, 1)
	want("failures", tot.Failures, 3)
	want("tokens coverage", tot.TokenCoverage, Coverage{5, 8})
	want("input", *tot.InputTokens, int64(162))
	want("output", *tot.OutputTokens, int64(83))
	want("estimate coverage", tot.EstimateCoverage, Coverage{3, 8})
	if d := *tot.EstimatedUSD - 0.0015; d > 1e-12 || d < -1e-12 {
		t.Errorf("estimate = %v", *tot.EstimatedUSD)
	}
	want("reported coverage", tot.ReportedCoverage, Coverage{2, 8})
	if len(tot.Reported) != 1 || tot.Reported[0].Unit != "credits" || tot.Reported[0].Total != 0.7 || tot.Reported[0].Calls != 2 {
		t.Errorf("reported = %+v", tot.Reported)
	}
	want("model coverage", tot.ModelCoverage, Coverage{6, 8})
	want("model ms", *tot.ModelMS, int64(7000))
	want("tool", *tot.ToolMS, int64(3000))
	want("tool calls", tot.ToolCalls, 1)
	want("wall coverage", tot.WallCoverage, Coverage{2, 3})
	if tot.WallMS == nil || *tot.WallMS != 10000 {
		t.Errorf("wall = %v", tot.WallMS)
	}

	// Groups are sorted; the unfinished run has no made-up wall time.
	if len(rep.Groups) != 3 || rep.Groups[0].Group != "r1" || rep.Groups[1].Group != "r2" || rep.Groups[2].Group != "r3" {
		t.Fatalf("groups = %+v", rep.Groups)
	}
	r2 := rep.Groups[1]
	if r2.UnfinishedRuns != 1 || r2.WallCoverage != (Coverage{0, 1}) || r2.WallMS != nil {
		t.Errorf("r2 = %+v", r2)
	}
	if g := rep.Groups[2]; g.InputTokens != nil || g.EstimatedUSD != nil || g.ModelMS != nil {
		t.Errorf("dry run reports sums for nothing recorded: %+v", g)
	}
	if rep.Groups[2].Attempts != 0 || rep.Groups[2].Runs != 1 {
		t.Errorf("dry run = %+v", rep.Groups[2])
	}
}

func TestGroupingAndFilters(t *testing.T) {
	_, j := fixture(t)
	keys := func(f Filter) []string {
		rep, err := Collect(j, f)
		if err != nil {
			t.Fatal(err)
		}
		var k []string
		for _, g := range rep.Groups {
			k = append(k, g.Group)
		}
		return k
	}
	eq := func(got []string, want ...string) {
		t.Helper()
		if strings.Join(got, "|") != strings.Join(want, "|") {
			t.Errorf("groups = %v, want %v", got, want)
		}
	}
	eq(keys(Filter{By: ByServed}), "(unknown)", "up1 / s1", "up2 / s2")
	eq(keys(Filter{By: ByModel}), "p1 / m1")
	eq(keys(Filter{By: ByAgent}), "a", "b", "c", "d")
	eq(keys(Filter{By: ByRole}), "role-a", "role-b", "role-c", "role-d")
	eq(keys(Filter{By: ByWorkflow}), "wf")
	eq(keys(Filter{Run: "r2"}), "r2")
	eq(keys(Filter{Since: t0.AddDate(0, 0, 1), Until: t0.AddDate(0, 0, 2)}), "r2")
	eq(keys(Filter{Until: t0.AddDate(0, 0, 1)}), "r1")

	rep, _ := Collect(j, Filter{By: ByServed})
	for _, g := range rep.Groups {
		if g.WallMS != nil {
			t.Errorf("%s has wall time %d for a call grouping", g.Group, *g.WallMS)
		}
	}
	// The tool call is placed by the model call that asked for it.
	if up1 := rep.Groups[1]; up1.Group != "up1 / s1" || up1.ToolCalls != 1 || *up1.ToolMS != 3000 {
		t.Errorf("up1 = %+v", up1)
	}
	if _, err := Collect(j, Filter{By: "nope"}); err == nil {
		t.Error("unknown grouping accepted")
	}
}

func TestTableNeverShowsUnknownAsZero(t *testing.T) {
	_, j := fixture(t)
	rep, _ := Collect(j, Filter{Run: "r1"})
	var b bytes.Buffer
	if err := rep.WriteTable(&b); err != nil {
		t.Fatal(err)
	}
	out := b.String()
	for _, want := range []string{"155 (4/7)", "80 (4/7)", "0.001500 (3/7)", "0.700000 credits (2/7)", "ESTIMATED COST (USD)", "MODEL TIME"} {
		if !strings.Contains(out, want) {
			t.Errorf("table lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "do-not-print") {
		t.Error("table leaks tool arguments")
	}
	// A group with nothing recorded says unknown, not 0.
	rep, _ = Collect(j, Filter{By: ByServed})
	b.Reset()
	_ = rep.WriteTable(&b)
	for _, line := range strings.Split(b.String(), "\n") {
		if strings.HasPrefix(line, "up2 / s2") && !strings.Contains(line, "unknown (0/") {
			t.Errorf("up2 should show unknown estimate: %q", line)
		}
	}
}

func TestJSONKeepsUnknownDistinct(t *testing.T) {
	_, j := fixture(t)
	rep, _ := Collect(j, Filter{By: ByServed})
	data, err := json.Marshal(rep)
	if err != nil {
		t.Fatal(err)
	}
	var back Report
	if err := json.Unmarshal(data, &back); err != nil || back.Totals.Attempts != 8 || back.Totals.EstimateCoverage != (Coverage{3, 8}) {
		t.Fatalf("round trip: %v %+v", err, back.Totals)
	}
	for _, key := range []string{`"estimated_cost_coverage"`, `"reported_cost_coverage"`, `"token_coverage"`, `"unit":"credits"`, `"wall_time_ms":null`} {
		if !strings.Contains(string(data), key) {
			t.Errorf("JSON lacks %s", key)
		}
	}
}

func TestReadOnly(t *testing.T) {
	dir, _ := fixture(t)
	before := snapshot(t, dir)
	j, err := journal.OpenReadOnly(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Collect(j, Filter{}); err != nil {
		t.Fatal(err)
	}
	if after := snapshot(t, dir); after != before {
		t.Fatalf("journal changed:\n%s\n---\n%s", before, after)
	}
	missing := filepath.Join(t.TempDir(), "none")
	if _, err := journal.OpenReadOnly(missing); err == nil {
		t.Fatal("missing directory accepted")
	}
	if _, err := os.Stat(missing); err == nil {
		t.Fatal("missing directory was created")
	}
}

// snapshot lists every path with its mode, modification time and content.
func snapshot(t *testing.T, dir string) string {
	t.Helper()
	var b strings.Builder
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, _ := d.Info()
		b.WriteString(p + " " + info.Mode().String() + " " + info.ModTime().String())
		if !d.IsDir() {
			data, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			b.Write(data)
		}
		b.WriteString("\n")
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return b.String()
}

func TestReadsOldEngineJournal(t *testing.T) {
	// OpenReadOnly writes nothing, so the frozen fixture is read in place.
	j, err := journal.OpenReadOnly("../journal/testdata/old-engine")
	if err != nil {
		t.Fatal(err)
	}
	rep, err := Collect(j, Filter{})
	if err != nil {
		t.Fatal(err)
	}
	tot := rep.Totals
	if tot.Runs != 1 || tot.UnfinishedRuns != 0 || tot.Attempts != 0 || tot.WallCoverage != (Coverage{1, 1}) || tot.WallMS == nil {
		t.Fatalf("totals = %+v", tot)
	}
	var b bytes.Buffer
	if err := rep.WriteTable(&b); err != nil || !strings.Contains(b.String(), "total") {
		t.Fatalf("table: %v\n%s", err, b.String())
	}
}

// A cancelled run and a call with no configured prices: the run is finished
// (its wall time counts), the call's tokens are known and its estimate unknown.
func TestCancelledRunAndMissingPrice(t *testing.T) {
	dir := t.TempDir()
	j, err := journal.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	s := time.Second
	put(t, j, "run", "c1", 1, t0, map[string]any{"id": "c1", "workflow": "wf", "status": "running", "started_at": t0})
	put(t, j, "run", "c1", 2, t0.Add(4*s), map[string]any{"id": "c1", "workflow": "wf", "status": "canceled", "started_at": t0, "finished_at": t0.Add(4 * s)})
	putCall(t, j, "c1", "a", 1, 1, t0, s, map[string]any{"usage_reported": true, "input_tokens": 7, "output_tokens": 3})
	putCall(t, j, "c1", "a", 2, 1, t0.Add(2*s), s, map[string]any{"status": "error", "error": "context canceled", "usage_reported": false})

	rep, err := Collect(j, Filter{})
	if err != nil {
		t.Fatal(err)
	}
	tot := rep.Totals
	if tot.Runs != 1 || tot.UnfinishedRuns != 0 || tot.WallMS == nil || *tot.WallMS != 4000 || tot.WallCoverage != (Coverage{1, 1}) {
		t.Errorf("cancelled run: %+v", tot)
	}
	if tot.Calls != 2 || tot.Failures != 1 || tot.TokenCoverage != (Coverage{1, 2}) || *tot.InputTokens != 7 || *tot.OutputTokens != 3 {
		t.Errorf("calls: %+v", tot)
	}
	if tot.EstimatedUSD != nil || tot.EstimateCoverage != (Coverage{0, 2}) {
		t.Errorf("a call without prices must leave the estimate unknown: %v %+v", tot.EstimatedUSD, tot.EstimateCoverage)
	}
}

// A provider-only and a model-only record of the same name stay apart, and a
// slash inside a model name cannot be confused with the separator.
func TestPairKeepsMissingPartsDistinct(t *testing.T) {
	keys := map[string]bool{}
	for _, p := range [][2]string{{"x", ""}, {"", "x"}, {"a/b", "c"}, {"a", "b/c"}, {"x", "y"}} {
		k := pair(p[0], p[1])
		if keys[k] {
			t.Errorf("pair%q collides: %q", p, k)
		}
		keys[k] = true
	}
	if pair("", "") != unknown {
		t.Errorf("empty pair = %q", pair("", ""))
	}
}

// TestBillingKeepsPlanCallsApartFromMeteredOnes: a plan call has tokens and
// time but no cost, and is grouped on its own; records written before plans
// count as metered API use.
func TestBillingKeepsPlanCallsApartFromMeteredOnes(t *testing.T) {
	j, err := journal.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := time.Second
	putRun(t, j, "r1", t0, 10*s)
	// Plan attempt that hit its limit, then the fallback call that replaced it.
	putCall(t, j, "r1", "a", 1, 1, t0, s, map[string]any{"billing": "plan", "provider": "codex", "status": "error", "usage_reported": false})
	putCall(t, j, "r1", "a", 2, 2, t0, s, map[string]any{"provider": "openrouter", "usage_reported": true, "input_tokens": 100, "output_tokens": 50,
		"cost_usd": 0.01, "fallback_from": "codex/m"})
	putCall(t, j, "r1", "b", 3, 1, t0, s, map[string]any{"billing": "plan", "provider": "codex", "usage_reported": true, "input_tokens": 1000, "output_tokens": 500,
		"notional_cost_usd": 7})
	// A plan provider's call that did not confirm plan billing, and an old record.
	putCall(t, j, "r1", "c", 4, 1, t0, s, map[string]any{"billing": "unknown", "provider": "claude-code", "status": "error", "usage_reported": false})
	rep, err := Collect(j, Filter{By: ByBilling})
	if err != nil {
		t.Fatal(err)
	}
	rows := map[string]Row{}
	for _, g := range rep.Groups {
		rows[g.Group] = g
	}
	plan, api := rows["plan"], rows["api"]
	if len(rows) != 3 || rows["unknown"].Attempts != 1 || rows["unknown"].PlanAttempts != 0 || plan.Attempts != 2 || plan.PlanAttempts != 2 || api.Attempts != 1 || api.PlanAttempts != 0 || api.FallbackAttempts != 1 {
		t.Fatalf("rows = %+v", rows)
	}
	if plan.EstimatedUSD != nil || len(plan.Reported) != 0 || *plan.InputTokens != 1000 {
		t.Errorf("plan row has tokens but no cost: %+v", plan)
	}
	if api.EstimatedUSD == nil || *api.EstimatedUSD != 0.01 {
		t.Errorf("api row = %+v", api)
	}
	if rep.Totals.PlanAttempts != 2 || rep.Totals.FallbackAttempts != 1 || *rep.Totals.EstimatedUSD != 0.01 {
		t.Errorf("totals = %+v", rep.Totals)
	}
	var b bytes.Buffer
	if err := rep.WriteTable(&b); err != nil || !strings.Contains(b.String(), "PLAN") || !strings.Contains(b.String(), "FALLBACK") {
		t.Errorf("table = %s", b.String())
	}
}

// A plan-backed review: agency's own evidence reads (model_call 0) belong to
// the plan call they served, not to metered API use.
func TestEvidenceReadsAreAttributedToThePlanCallTheyServed(t *testing.T) {
	j, err := journal.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := time.Second
	putRun(t, j, "r1", t0, 10*s)
	putCall(t, j, "r1", "a", 1, 1, t0, s, map[string]any{"billing": "plan", "provider": "codex", "model": "m", "role": "Reviewer",
		"usage_reported": true, "input_tokens": 10, "output_tokens": 5})
	put(t, j, "tool_call", "r1/a/tool-1", 1, t0, map[string]any{"run_id": "r1", "agent_id": "a", "tool": "pr-diff", "model_call": 0,
		"started_at": t0, "finished_at": t0.Add(s), "evidence": true, "billing": "plan", "provider": "codex", "model": "m", "role": "Reviewer"})
	// A tool call a metered model asked for keeps its own call's attribution.
	putCall(t, j, "r1", "b", 2, 1, t0, s, map[string]any{"provider": "openrouter", "usage_reported": true, "input_tokens": 1, "output_tokens": 1})
	put(t, j, "tool_call", "r1/b/tool-2", 1, t0, map[string]any{"run_id": "r1", "agent_id": "b", "tool": "pr-diff", "model_call": 2,
		"started_at": t0, "finished_at": t0.Add(s)})
	rep, err := Collect(j, Filter{By: ByBilling})
	if err != nil {
		t.Fatal(err)
	}
	rows := map[string]Row{}
	for _, g := range rep.Groups {
		rows[g.Group] = g
	}
	if len(rows) != 2 || rows["plan"].ToolCalls != 1 || rows["api"].ToolCalls != 1 {
		t.Fatalf("rows = %+v", rows)
	}
	rep, _ = Collect(j, Filter{By: ByModel})
	got := map[string]int{}
	for _, g := range rep.Groups {
		got[g.Group] = g.ToolCalls
	}
	if got["codex / m"] != 1 {
		t.Errorf("by model = %v", got)
	}
}

// A negative count in a journal is invalid: never known, never summed.
func TestNegativeCountIsNeverKnown(t *testing.T) {
	neg, zero := int64(-10), int64(0)
	if countKnown(&neg, true) || countKnown(&neg, false) {
		t.Error("a negative count must not be known")
	}
	if !countKnown(&zero, true) || countKnown(&zero, false) {
		t.Error("a 0 is known only in records that tell it apart from missing")
	}
}

// Attempts with usage_complete false are counted with the tokens the runtime
// charged for them (its lower bound); complete attempts and older records that
// cannot say are not.
func TestIncompleteUsageAttempts(t *testing.T) {
	j, err := journal.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := time.Second
	putRun(t, j, "r1", t0, 10*s)
	inc := map[string]any{"status": "error", "usage_reported": false, "usage_complete": false}
	with := func(m map[string]any, kv ...any) map[string]any {
		out := map[string]any{}
		for k, v := range m {
			out[k] = v
		}
		for i := 0; i < len(kv); i += 2 {
			out[kv[i].(string)] = kv[i+1]
		}
		return out
	}
	// Cache-only failed call: both totals missing, cache details charged.
	putCall(t, j, "r1", "a", 1, 1, t0, s, with(inc, "cache_read_tokens", 100, "cache_write_tokens", 20, "reasoning_tokens", 7))
	// Negative input dropped (usage_invalid): output plus the input's cache
	// detail; the output's reasoning is already inside the output total.
	putCall(t, j, "r1", "a", 2, 1, t0, s, with(inc, "usage_reported", true, "usage_invalid", []string{"input_tokens"},
		"output_tokens", 5, "cache_read_tokens", 30, "reasoning_tokens", 3))
	// No usage at all: incomplete, nothing charged.
	putCall(t, j, "r1", "a", 3, 1, t0, s, inc)
	// Complete call with details: not counted.
	putCall(t, j, "r1", "b", 4, 1, t0, s, map[string]any{"usage_reported": true, "usage_complete": true,
		"input_tokens": 50, "output_tokens": 10, "cache_read_tokens": 40})
	// Older record without usage_complete: left out, not guessed.
	putCall(t, j, "r1", "b", 5, 1, t0, s, map[string]any{"status": "error", "usage_reported": true, "input_tokens": 9, "cache_read_tokens": 9})

	rep, err := Collect(j, Filter{By: ByAgent})
	if err != nil {
		t.Fatal(err)
	}
	tot := rep.Totals
	if tot.IncompleteUsageAttempts != 3 || tot.IncompleteUsageTokens != 127+35 || tot.IncompleteUsageCoverage != (Coverage{4, 5}) {
		t.Errorf("totals: %d attempts, %d tokens, %+v", tot.IncompleteUsageAttempts, tot.IncompleteUsageTokens, tot.IncompleteUsageCoverage)
	}
	a, b := rep.Groups[0], rep.Groups[1]
	if a.IncompleteUsageAttempts != 3 || a.IncompleteUsageTokens != 162 || a.IncompleteUsageCoverage != (Coverage{3, 3}) {
		t.Errorf("a: %+v", a)
	}
	if b.IncompleteUsageAttempts != 0 || b.IncompleteUsageTokens != 0 || b.IncompleteUsageCoverage != (Coverage{1, 2}) {
		t.Errorf("b: %+v", b)
	}

	var out bytes.Buffer
	if err := rep.WriteTable(&out); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"INCOMPLETE USAGE", "3, 162 tokens (3/3)", "0, 0 tokens (1/2)", "3, 162 tokens (4/5)"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("table lacks %q:\n%s", want, out.String())
		}
	}
	data, err := json.Marshal(rep)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"incomplete_usage_attempts":3`, `"incomplete_usage_tokens":162`, `"incomplete_usage_coverage":{"known":4,"of":5}`} {
		if !strings.Contains(string(data), want) {
			t.Errorf("JSON lacks %s", want)
		}
	}
}
