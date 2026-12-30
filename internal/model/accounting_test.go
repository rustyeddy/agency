package model

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rustyeddy/agency/internal/journal"
	"github.com/rustyeddy/agency/internal/llm"
	"github.com/rustyeddy/agency/internal/llm/claude"
	"github.com/rustyeddy/agency/internal/metrics"
	"github.com/rustyeddy/agency/internal/workflow"
)

// gatewayEntry is an entry on the real OpenRouter adapter, backed by a local
// server that always answers with body. No network or credentials are used.
func gatewayEntry(t *testing.T, body string) entry {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	a := claude.NewOpenRouter("test-key", "vendor/m")
	a.Endpoint, a.Client = server.URL, server.Client()
	e := ent(a)
	e.llm = workflow.LLM{Provider: "openrouter", Model: "vendor/m", InputUSDPerMTok: 2, OutputUSDPerMTok: 4}
	return e
}

func newJournal(t *testing.T) journal.Journal {
	t.Helper()
	j, err := journal.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return j
}

func collect(t *testing.T, j journal.Journal) metrics.Report {
	t.Helper()
	rep, err := metrics.Collect(j, metrics.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	return rep
}

func i64(p *int64) any {
	if p == nil {
		return nil
	}
	return *p
}

func f64(p *float64) any {
	if p == nil {
		return nil
	}
	return *p
}

// Usage as a provider states it travels unchanged from the adapter through the
// journal into the report: absent, explicit zero, partial, refused and a charge
// without counts each keep their own coverage, amounts and budget effect, and
// missing usage still fails the call.
func TestUsagePresenceFromAdapterToJournalToMetrics(t *testing.T) {
	answer := `"content":[{"type":"text","text":` + jsonString(goodJSON) + `}]`
	for name, tc := range map[string]struct {
		body    string
		wantErr error // nil: success.
		// Journal.
		reported, complete bool
		in, out            any    // Journaled counts; nil means omitted.
		cost               any    // Journaled cost_usd.
		charge             any    // Journaled reported_cost.
		cacheRead          any    // Journaled cache_read_tokens.
		invalid            string // Journaled usage_invalid, printed; "" means omitted.
		// Ledger and budget.
		tokens    int
		spent     float64
		wantLimit bool
		// Report.
		inCov, outCov, bothCov, estCov, chargeCov int
		failures                                  int
	}{
		"absent": {body: `{"stop_reason":"end_turn",` + answer + `}`, wantErr: ErrNoUsage,
			failures: 1},
		"explicit zero": {body: `{"stop_reason":"end_turn",` + answer + `,"usage":{"input_tokens":0,"output_tokens":0}}`,
			reported: true, complete: true, in: 0.0, out: 0.0, cost: 0.0,
			inCov: 1, outCov: 1, bothCov: 1, estCov: 1},
		"partial": {body: `{"stop_reason":"end_turn",` + answer + `,"usage":{"input_tokens":12}}`, wantErr: ErrNoUsage,
			reported: true, in: 12.0, tokens: 12, inCov: 1, failures: 1},
		"refused": {body: `{"stop_reason":"max_tokens",` + answer + `,"usage":{"input_tokens":1000,"output_tokens":2000}}`, wantErr: errors.New("incomplete"),
			reported: true, complete: true, in: 1000.0, out: 2000.0, cost: 0.01, tokens: 3000, spent: 0.01, wantLimit: true,
			inCov: 1, outCov: 1, bothCov: 1, estCov: 1, failures: 1},
		"charge without counts": {body: `{"stop_reason":"end_turn",` + answer + `,"usage":{"cost":0.02}}`, wantErr: ErrNoUsage,
			charge: 0.02, spent: 0.02, wantLimit: true, chargeCov: 1, failures: 1},
		// Negative counts are invalid: unknown, never a credit to the budget.
		"all negative": {body: `{"stop_reason":"end_turn",` + answer + `,"usage":{"input_tokens":-10,"output_tokens":-10}}`, wantErr: ErrNoUsage,
			invalid: "[input_tokens output_tokens]", failures: 1},
		"negative beside a valid count and a charge": {body: `{"stop_reason":"end_turn",` + answer + `,"usage":{"input_tokens":-10,"output_tokens":5,"cost":0.02}}`, wantErr: ErrNoUsage,
			reported: true, out: 5.0, charge: 0.02, tokens: 5, spent: 0.02, wantLimit: true, invalid: "[input_tokens]",
			outCov: 1, chargeCov: 1, failures: 1},
		"negative input not masked by cache": {body: `{"stop_reason":"end_turn",` + answer + `,"usage":{"input_tokens":-200,"cache_read_input_tokens":123,"output_tokens":5}}`, wantErr: ErrNoUsage,
			reported: true, out: 5.0, cacheRead: 123.0, tokens: 128, invalid: "[input_tokens]", outCov: 1, failures: 1},
		// Details are kept, and count as a lower bound, without the totals.
		"cache detail only": {body: `{"stop_reason":"end_turn",` + answer + `,"usage":{"cache_read_input_tokens":123}}`, wantErr: ErrNoUsage,
			cacheRead: 123.0, tokens: 123, failures: 1},
		"cache inside a complete total": {body: `{"stop_reason":"end_turn",` + answer + `,"usage":{"input_tokens":10,"cache_read_input_tokens":123,"output_tokens":5}}`,
			reported: true, complete: true, in: 133.0, out: 5.0, cost: 0.000286, cacheRead: 123.0, tokens: 138, spent: 0.000286,
			inCov: 1, outCov: 1, bothCov: 1, estCov: 1},
	} {
		t.Run(name, func(t *testing.T) {
			j := newJournal(t)
			r := newRT(map[string]entry{"R": gatewayEntry(t, tc.body)})
			r.Journal = j
			r.limits.MaxCostUSDPerRun = 0.01
			_, err := r.Execute(context.Background(), task("R"), nil)
			switch {
			case tc.wantErr == nil && err != nil:
				t.Fatalf("err = %v", err)
			case tc.wantErr != nil && err == nil:
				t.Fatalf("err = nil, want %v", tc.wantErr)
			case errors.Is(tc.wantErr, ErrNoUsage) && !errors.Is(err, ErrNoUsage):
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}

			c := readCall(t, j, 1)
			if c["usage_reported"] != tc.reported || c["usage_complete"] != tc.complete || c["input_tokens"] != tc.in ||
				c["output_tokens"] != tc.out || c["cost_usd"] != tc.cost || c["reported_cost"] != tc.charge || c["cache_read_tokens"] != tc.cacheRead {
				t.Errorf("journal = %v", c)
			}
			if inv, ok := c["usage_invalid"]; ok != (tc.invalid != "") || ok && fmt.Sprint(inv) != tc.invalid {
				t.Errorf("usage_invalid = %v, want %q", inv, tc.invalid)
			}
			if u := r.ledgerLocked("run1").models.Totals(); u.Tokens != tc.tokens || u.SpentUSD != tc.spent {
				t.Errorf("totals = %+v, want %d tokens, $%v", u, tc.tokens, tc.spent)
			}

			row := collect(t, j).Totals
			cov := func(c metrics.Coverage) int {
				if c.Of != 1 {
					t.Errorf("coverage of %d attempts, want 1", c.Of)
				}
				return c.Known
			}
			if cov(row.InputTokenCoverage) != tc.inCov || cov(row.OutputTokenCoverage) != tc.outCov || cov(row.TokenCoverage) != tc.bothCov ||
				cov(row.EstimateCoverage) != tc.estCov || cov(row.ReportedCoverage) != tc.chargeCov || row.Failures != tc.failures {
				t.Errorf("row = %+v", row)
			}
			wantIn, wantOut := tc.in, tc.out
			if wantIn != nil {
				wantIn = int64(wantIn.(float64))
			}
			if wantOut != nil {
				wantOut = int64(wantOut.(float64))
			}
			if i64(row.InputTokens) != wantIn || i64(row.OutputTokens) != wantOut || f64(row.EstimatedUSD) != tc.cost {
				t.Errorf("amounts: in %v out %v est %v", i64(row.InputTokens), i64(row.OutputTokens), f64(row.EstimatedUSD))
			}
			// The report's incomplete-usage figures match what the runtime
			// charged for the attempt.
			wantInc, wantIncTokens := 0, int64(0)
			if !tc.complete {
				wantInc, wantIncTokens = 1, int64(tc.tokens)
			}
			if row.IncompleteUsageAttempts != wantInc || row.IncompleteUsageTokens != wantIncTokens || cov(row.IncompleteUsageCoverage) != 1 {
				t.Errorf("incomplete usage: %d attempts, %d tokens, %+v", row.IncompleteUsageAttempts, row.IncompleteUsageTokens, row.IncompleteUsageCoverage)
			}
			if tc.charge != nil && (len(row.Reported) != 1 || row.Reported[0].Total != tc.charge || row.Reported[0].Unit != llm.CostUnitCredits) {
				t.Errorf("reported = %+v", row.Reported)
			}

			// The budget: the next call is refused only once the run's
			// counted spend reached the cap.
			_, err = r.Execute(context.Background(), task("R"), nil)
			if hit := errors.Is(err, ErrBudgetExceeded); hit != tc.wantLimit {
				t.Errorf("limit hit = %v (%v), want %v", hit, err, tc.wantLimit)
			}
		})
	}
}

// Explicit zero counts are tokens for the token limit, and a partial count
// still counts what it says.
func TestReportedZeroAndPartialCountsAgainstTheTokenLimit(t *testing.T) {
	r := newRT(map[string]entry{"R": ent(served(llm.Usage{InputTokens: llm.Count(0), OutputTokens: llm.Count(0)}, nil))})
	r.limits.MaxTokensPerRun = 10
	for range 3 {
		if _, err := r.Execute(context.Background(), task("R"), nil); err != nil {
			t.Fatalf("zero-token calls stay within the token limit: %v", err)
		}
	}
	r = newRT(map[string]entry{"R": ent(served(llm.Usage{OutputTokens: llm.Count(10)}, nil))})
	r.limits.MaxTokensPerRun = 10
	if _, err := r.Execute(context.Background(), task("R"), nil); !errors.Is(err, ErrNoUsage) {
		t.Fatalf("partial usage: err = %v", err)
	}
	if _, err := r.Execute(context.Background(), task("R"), nil); !errors.Is(err, ErrBudgetExceeded) {
		t.Fatalf("the reported output count counts: err = %v", err)
	}
}

func jsonString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// fakeClock has a wall clock and a monotonic clock that tests move apart.
type fakeClock struct {
	mu   sync.Mutex
	wall time.Time
	mono time.Duration
}

func newClock() *fakeClock {
	return &fakeClock{wall: time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC), mono: time.Hour}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.wall
}

func (c *fakeClock) Monotonic() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.mono
}

// step moves the wall clock by wall (a correction may be negative) and the
// monotonic clock by elapsed.
func (c *fakeClock) step(wall, elapsed time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.wall, c.mono = c.wall.Add(wall), c.mono+elapsed
}

// A model attempt and a tool call each record their monotonic elapsed time
// next to UTC endpoints, so a clock correction during the call distorts the
// endpoints but not the duration, and the report uses the duration.
func TestAttemptAndToolTimesSurviveClockCorrections(t *testing.T) {
	clk := newClock()
	j := newJournal(t)
	calls := 0
	a := &fakeAgent{run: func(context.Context, llm.Request) (llm.Response, error) {
		calls++
		u := llm.Usage{InputTokens: llm.Count(1), OutputTokens: llm.Count(1)}
		if calls == 1 {
			clk.step(-time.Hour, 2*time.Second) // The wall clock is set back an hour.
			return llm.Response{Calls: []llm.ToolCall{{ID: "c1", Name: "read", Input: json.RawMessage(`{}`)}}, State: json.RawMessage(`[]`), Usage: u}, nil
		}
		// No time passes at all: a measured zero.
		return llm.Response{Text: goodJSON, Usage: u}, nil
	}}
	r := newRT(map[string]entry{"R": ent(a)})
	r.Journal, r.Clock = j, clk
	r.tools = map[string]llm.ToolDef{"read": {Name: "read"}}
	tk := task("R")
	tk.Agent.Tools = []string{"read"}
	callTool := func(context.Context, string, json.RawMessage) (json.RawMessage, error) {
		clk.step(5*time.Minute, 300*time.Millisecond) // Jumps forward during the tool.
		return json.RawMessage(`{}`), nil
	}
	if _, err := r.Execute(context.Background(), tk, callTool); err != nil {
		t.Fatal(err)
	}
	first, second := readCall(t, j, 1), readCall(t, j, 2)
	if first["elapsed_ns"] != float64(2*time.Second) || !strings.HasPrefix(first["finished_at"].(string), "2026-03-01T09:") {
		t.Errorf("first attempt = %v", first)
	}
	if second["elapsed_ns"] != 0.0 {
		t.Errorf("measured zero = %v", second["elapsed_ns"])
	}
	rec, err := j.Latest("tool_call", "run1/analyst/tool-1")
	if err != nil {
		t.Fatal(err)
	}
	var tool map[string]any
	_ = json.Unmarshal(rec.Payload, &tool)
	if tool["elapsed_ns"] != float64(300*time.Millisecond) || tool["duration_ms"] != 300.0 {
		t.Errorf("tool = %v", tool)
	}
	row := collect(t, j).Totals
	if i64(row.ModelMS) != int64(2000) || row.ModelCoverage != (metrics.Coverage{Known: 2, Of: 2}) || row.ModelFromTimestamps != 0 {
		t.Errorf("model time %v %+v (%d from timestamps)", i64(row.ModelMS), row.ModelCoverage, row.ModelFromTimestamps)
	}
	if i64(row.ToolMS) != int64(300) || row.ToolCoverage != (metrics.Coverage{Known: 1, Of: 1}) || row.ToolFromTimestamps != 0 {
		t.Errorf("tool time %v %+v", i64(row.ToolMS), row.ToolCoverage)
	}
}

// Cancellation during a tool still records the tool's measured duration, and
// a timed-out model attempt records its own.
func TestFailureAndCancellationPathsRecordElapsed(t *testing.T) {
	clk := newClock()
	j := newJournal(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	a := &fakeAgent{run: func(context.Context, llm.Request) (llm.Response, error) {
		clk.step(0, 40*time.Millisecond)
		return llm.Response{Calls: []llm.ToolCall{{ID: "c1", Name: "read", Input: json.RawMessage(`{}`)}}, State: json.RawMessage(`[]`),
			Usage: llm.Usage{InputTokens: llm.Count(1), OutputTokens: llm.Count(1)}}, nil
	}}
	r := newRT(map[string]entry{"R": ent(a)})
	r.Journal, r.Clock = j, clk
	r.tools = map[string]llm.ToolDef{"read": {Name: "read"}}
	tk := task("R")
	tk.Agent.Tools = []string{"read"}
	_, err := r.Execute(ctx, tk, func(context.Context, string, json.RawMessage) (json.RawMessage, error) {
		clk.step(0, 70*time.Millisecond)
		cancel()
		return nil, context.Canceled
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	rec, err := j.Latest("tool_call", "run1/analyst/tool-1")
	if err != nil {
		t.Fatal(err)
	}
	var tool map[string]any
	_ = json.Unmarshal(rec.Payload, &tool)
	if tool["status"] != "canceled" || tool["elapsed_ns"] != float64(70*time.Millisecond) {
		t.Errorf("canceled tool = %v", tool)
	}

	// A failed attempt (a provider error) is timed too.
	j = newJournal(t)
	failing := &fakeAgent{run: func(context.Context, llm.Request) (llm.Response, error) {
		clk.step(time.Second, 15*time.Millisecond)
		return llm.Response{}, errors.New("provider unavailable")
	}}
	r = newRT(map[string]entry{"R": ent(failing)})
	r.Journal, r.Clock = j, clk
	if _, err := r.Execute(context.Background(), task("R"), nil); err == nil {
		t.Fatal("want an error")
	}
	if c := readCall(t, j, 1); c["status"] != "error" || c["elapsed_ns"] != float64(15*time.Millisecond) {
		t.Errorf("failed attempt = %v", c)
	}
}

// The three ways a logical call can have more than one attempt are told apart
// in the journal, and the report reconciles calls, attempts, retries, fallback
// switches, fallback attempts and charges in JSON and in the table.
func TestRetriesAndFallbackSwitchesAreReportedApart(t *testing.T) {
	busy := &llm.StatusError{Provider: "openrouter", Status: 503, Body: "busy"}
	limit := func(context.Context, llm.Request) (llm.Response, error) {
		// The plan reports its usage with the limit error: billed, not retried.
		return llm.Response{Billing: llm.BillingPlan, Usage: llm.Usage{InputTokens: llm.Count(7), OutputTokens: llm.Count(0)}}, wrapQuota("hit your usage limit")
	}
	for name, tc := range map[string]struct {
		plan                                                                  func(context.Context, llm.Request) (llm.Response, error) // nil: plain metered entry, no plan.
		fbFailures                                                            int                                                      // 503s from the metered agent before it answers.
		kinds                                                                 []string
		calls, attempts, retries, switches, fallbackAttempts, failures, plan_ int
		estimates                                                             int // Attempts with an estimated cost.
	}{
		"quota switch without a retry": {plan: limit, kinds: []string{"first", "fallback_switch"},
			calls: 1, attempts: 2, switches: 1, fallbackAttempts: 1, failures: 1, plan_: 1, estimates: 1},
		"same-route retry": {fbFailures: 2, kinds: []string{"first", "retry", "retry"},
			calls: 1, attempts: 3, retries: 2, failures: 2, estimates: 1},
		"switch then retry on the fallback": {plan: limit, fbFailures: 1, kinds: []string{"first", "fallback_switch", "retry"},
			calls: 1, attempts: 3, retries: 1, switches: 1, fallbackAttempts: 2, failures: 2, plan_: 1, estimates: 1},
	} {
		t.Run(name, func(t *testing.T) {
			j := newJournal(t)
			metered := flakyUsage(tc.fbFailures, busy)
			var r *Runtime
			if tc.plan != nil {
				p := newPlan(goodJSON, used(10, 10))
				p.run = tc.plan
				r, j = planRT(t, p, metered)
				fb := r.roles["R"].fallback
				fb.retries = 2
			} else {
				e := ent(metered)
				e.retries = 2
				e.llm = workflow.LLM{Provider: "openrouter", Model: "fb-model", InputUSDPerMTok: 3, OutputUSDPerMTok: 15}
				r = newRT(map[string]entry{"R": e})
				r.Journal = j
			}
			if _, err := r.Execute(context.Background(), task("R"), nil); err != nil {
				t.Fatal(err)
			}
			for i, want := range tc.kinds {
				if c := readCall(t, j, i+1); c["attempt_kind"] != want || c["attempt"] != float64(i+1) {
					t.Errorf("attempt %d: kind %v, attempt %v, want %s", i+1, c["attempt_kind"], c["attempt"], want)
				}
			}
			rep := collect(t, j)
			row := rep.Totals
			if row.Calls != tc.calls || row.Attempts != tc.attempts || row.Retries != tc.retries || row.FallbackSwitches != tc.switches ||
				row.FallbackAttempts != tc.fallbackAttempts || row.Failures != tc.failures || row.PlanAttempts != tc.plan_ {
				t.Errorf("row = %+v", row)
			}
			if row.Attempts != row.Calls+row.Retries+row.FallbackSwitches {
				t.Errorf("attempts %d != calls %d + retries %d + switches %d", row.Attempts, row.Calls, row.Retries, row.FallbackSwitches)
			}
			// Charges: every attempt's reported usage counts once; only the
			// metered success has an estimate, and the plan attempt's tokens
			// count with no cost.
			if row.EstimateCoverage.Known != tc.estimates || row.TokenCoverage.Known != 1+tc.plan_ {
				t.Errorf("estimate %+v tokens %+v", row.EstimateCoverage, row.TokenCoverage)
			}
			wantIn := int64(100 + 7*tc.plan_)
			if i64(row.InputTokens) != wantIn {
				t.Errorf("input tokens %v, want %d", i64(row.InputTokens), wantIn)
			}
			if want := (100*3.0 + 50*15.0) / tokensPerMillion; f64(row.EstimatedUSD) != want {
				t.Errorf("estimate %v, want %v", f64(row.EstimatedUSD), want)
			}
			if u := r.ledgerLocked("run1").models.Totals(); u.Calls != tc.attempts || int64(u.Tokens) != wantIn+50 {
				t.Errorf("totals = %+v", u)
			}

			data, err := json.Marshal(rep)
			if err != nil {
				t.Fatal(err)
			}
			var back struct {
				Totals map[string]any `json:"totals"`
			}
			_ = json.Unmarshal(data, &back)
			if back.Totals["retries"] != float64(tc.retries) || back.Totals["fallback_switches"] != float64(tc.switches) ||
				back.Totals["attempts"] != float64(tc.attempts) || back.Totals["calls"] != float64(tc.calls) {
				t.Errorf("json totals = %v", back.Totals)
			}
			var tbl bytes.Buffer
			if err := rep.WriteTable(&tbl); err != nil {
				t.Fatal(err)
			}
			fields := strings.Fields(lastRow(tbl.String()))
			// total, RUNS, CALLS, ATTEMPTS, RETRIES, SWITCHES, FAILED, PLAN, FALLBACK.
			want := []string{"total", "1", itoa(tc.calls), itoa(tc.attempts), itoa(tc.retries), itoa(tc.switches), itoa(tc.failures), itoa(tc.plan_), itoa(tc.fallbackAttempts)}
			if len(fields) < len(want) || strings.Join(fields[:len(want)], " ") != strings.Join(want, " ") {
				t.Errorf("table total row = %q, want prefix %q", fields, want)
			}
		})
	}
}

// flakyUsage fails n times with err, reporting no usage, then answers.
func flakyUsage(n int, err error) *fakeAgent {
	calls := 0
	return &fakeAgent{run: func(context.Context, llm.Request) (llm.Response, error) {
		calls++
		if calls <= n {
			return llm.Response{}, err
		}
		return llm.Response{Text: goodJSON, Usage: llm.Usage{InputTokens: llm.Count(100), OutputTokens: llm.Count(50)}}, nil
	}}
}

func itoa(n int) string { return string(rune('0' + n)) }

// lastRow is the table's total row: the last line before the legend.
func lastRow(table string) string {
	var last string
	for _, line := range strings.Split(table, "\n") {
		if strings.HasPrefix(line, "total ") {
			last = line
		}
	}
	return last
}
