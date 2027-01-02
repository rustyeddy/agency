package model

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/rustyeddy/agency/accounting"
	"github.com/rustyeddy/agency/internal/journal"
	"github.com/rustyeddy/agency/internal/llm"
	"github.com/rustyeddy/agency/internal/workflow"
)

// priced is an entry whose calls have an estimate: $0.00105 for reply's usage.
func priced(a llm.Agent) entry {
	e := ent(a)
	e.llm = workflow.LLM{Provider: "openrouter", Model: "m", InputUSDPerMTok: 3, OutputUSDPerMTok: 15}
	return e
}

// restored is a new runtime on j that has restored run1.
func restored(t *testing.T, j journal.Journal, roles map[string]entry) *Runtime {
	t.Helper()
	r := newRT(roles)
	r.Journal = j
	if err := r.RestoreRun("run1"); err != nil {
		t.Fatal(err)
	}
	return r
}

// ranOnce is the journal of a run1 with one priced call of 150 tokens.
func ranOnce(t *testing.T) journal.Journal {
	t.Helper()
	j := newJournal(t)
	r := newRT(map[string]entry{"R": priced(reply(goodJSON))})
	r.Journal = j
	if _, err := r.Execute(context.Background(), task("R"), nil); err != nil {
		t.Fatal(err)
	}
	return j
}

func TestRestoreRunRebuildsTheTally(t *testing.T) {
	reported, notional := 0.5, 0.25
	usages := []llm.Usage{
		{InputTokens: llm.Count(100), OutputTokens: llm.Count(50)},
		{InputTokens: llm.Count(100), OutputTokens: llm.Count(50), ReportedCost: &reported, CostUnit: llm.CostUnitCredits},
		{OutputTokens: llm.Count(20), CacheReadTokens: llm.Count(30), CacheWriteTokens: llm.Count(5)},
		{},
	}
	next := 0
	metered := &fakeAgent{run: func(context.Context, llm.Request) (llm.Response, error) {
		u := usages[next]
		next++
		return llm.Response{Text: goodJSON, Usage: u, Served: llm.Served{Model: "other-model", Provider: "UpstreamCo"}}, nil
	}}
	plan := newPlan(goodJSON, llm.Quota{})
	plan.run = func(context.Context, llm.Request) (llm.Response, error) {
		return llm.Response{Text: goodJSON, Billing: llm.BillingPlan,
			Usage: llm.Usage{InputTokens: llm.Count(100), OutputTokens: llm.Count(50), NotionalCost: &notional}}, nil
	}
	first, j := planRT(t, plan, nil)
	first.roles["M"] = priced(metered)
	ctx := context.Background()
	for i := range usages {
		_, err := first.Execute(ctx, task("M"), nil)
		if complete := usages[i].Complete(); complete && err != nil || !complete && !errors.Is(err, ErrNoUsage) {
			t.Fatalf("call %d: %v", i+1, err)
		}
	}
	if _, err := first.Execute(ctx, task("R"), nil); err != nil {
		t.Fatal(err)
	}

	second := restored(t, j, nil)
	was, is := first.ledgers["run1"], second.ledgers["run1"]
	if got, want := is.models.Totals(), was.models.Totals(); got != want || got.Calls != 5 || got.Tokens != 505 {
		t.Fatalf("totals = %+v, want %+v", got, want)
	}
	for n := 1; n <= 5; n++ {
		if got, want := is.models.Call(n), was.models.Call(n); !reflect.DeepEqual(got, want) {
			t.Errorf("call %d = %+v, want %+v", n, got, want)
		}
	}
}

// Without usage_complete a 0 may stand for an unknown count; with it, even
// false, a 0 is a reported 0.
func TestRestoreRunLegacyZerosStayUnknown(t *testing.T) {
	for name, c := range map[string]struct {
		fields  string
		in, out *int
		cost    *float64
	}{
		"legacy":                {`"input_tokens":0,"output_tokens":5,"cost_usd":0`, nil, llm.Count(5), nil},
		"legacy usage_reported": {`"usage_reported":true,"input_tokens":5,"output_tokens":0,"cost_usd":0`, llm.Count(5), nil, new(float64)},
		"explicit false":        {`"usage_reported":true,"usage_complete":false,"input_tokens":0`, llm.Count(0), nil, nil},
		"explicit true":         {`"usage_reported":true,"usage_complete":true,"input_tokens":0,"output_tokens":5`, llm.Count(0), llm.Count(5), nil},
	} {
		t.Run(name, func(t *testing.T) {
			j := newJournal(t)
			put(t, j, "model_call", "run1/a/call-1", `{"run_id":"run1","call":1,`+c.fields+`}`)
			got := restored(t, j, nil).ledgers["run1"].models.Call(1)
			if !reflect.DeepEqual(got.Usage.InputTokens, c.in) || !reflect.DeepEqual(got.Usage.OutputTokens, c.out) || !reflect.DeepEqual(got.CostUSD, c.cost) {
				t.Fatalf("call = %+v", got)
			}
		})
	}
}

func TestRestoreRunBilling(t *testing.T) {
	for field, want := range map[string]accounting.Billing{
		``:                     accounting.Metered,
		`,"billing":"plan"`:    accounting.Plan,
		`,"billing":""`:        accounting.Unconfirmed,
		`,"billing":null`:      accounting.Unconfirmed,
		`,"billing":"unknown"`: accounting.Unconfirmed,
	} {
		j := newJournal(t)
		put(t, j, "model_call", "run1/a/call-1", `{"run_id":"run1","call":1`+field+`}`)
		if got := restored(t, j, nil).ledgers["run1"].models.Call(1).Billing; got != want {
			t.Errorf("billing %q = %v, want %v", field, got, want)
		}
	}
}

func TestRestoredUsageCountsAgainstTheLimits(t *testing.T) {
	for name, limit := range map[string]func(*workflow.Limits){
		"calls":  func(l *workflow.Limits) { l.MaxCallsPerRun = 1 },
		"tokens": func(l *workflow.Limits) { l.MaxTokensPerRun = 150 },
		"cost":   func(l *workflow.Limits) { l.MaxCostUSDPerRun = 0.001 },
	} {
		t.Run(name, func(t *testing.T) {
			a := reply(goodJSON)
			r := restored(t, ranOnce(t), map[string]entry{"R": priced(a)})
			limit(&r.limits)
			if _, err := r.Execute(context.Background(), task("R"), nil); !errors.Is(err, ErrBudgetExceeded) {
				t.Fatalf("err = %v", err)
			}
			if len(a.reqs) != 0 {
				t.Fatalf("provider called %d times", len(a.reqs))
			}
		})
	}
}

func TestRestoredToolCallsCountAndNumberingGoesOn(t *testing.T) {
	first, j := toolRT(t, script(asks("c1", "c2"), final()))
	calls := 0
	callTool := func(context.Context, string, json.RawMessage) (json.RawMessage, error) {
		calls++
		if calls == 2 {
			return nil, workflow.ErrToolRefused
		}
		return json.RawMessage(`{"exit_code":0}`), nil
	}
	if _, err := first.Execute(context.Background(), toolTask(), callTool); err != nil {
		t.Fatal(err)
	}

	// The refused call counts: a limit of 2 leaves no room for a third.
	second, _ := toolRT(t, script(asks("c3"), final()))
	second.Journal = j
	second.limits.MaxToolCallsPerRun = 2
	if err := second.RestoreRun("run1"); err != nil {
		t.Fatal(err)
	}
	calls = 0
	if _, err := second.Execute(context.Background(), toolTask(), callTool); !errors.Is(err, ErrBudgetExceeded) || calls != 0 {
		t.Fatalf("err = %v, tool calls = %d", err, calls)
	}

	// The second runtime journaled model call 3; below the limits, the next
	// are model calls 4 and 5 and tool call 3.
	third, _ := toolRT(t, script(asks("c4"), final()))
	third.Journal = j
	if err := third.RestoreRun("run1"); err != nil {
		t.Fatal(err)
	}
	if _, err := third.Execute(context.Background(), toolTask(), callTool); err != nil {
		t.Fatal(err)
	}
	if c := readCall(t, j, 4); c["call"] != float64(4) {
		t.Fatalf("call = %v", c)
	}
	if c := toolRecord_(t, j, 3); c["tool_call"] != float64(3) || c["model_call"] != float64(4) {
		t.Fatalf("tool call = %v", c)
	}
}

func TestRestoredCallBelowTheLimitsIsNumberedNext(t *testing.T) {
	j := ranOnce(t)
	r := restored(t, j, map[string]entry{"R": priced(reply(goodJSON))})
	if _, err := r.Execute(context.Background(), task("R"), nil); err != nil {
		t.Fatal(err)
	}
	if c := readCall(t, j, 2); c["call"] != float64(2) {
		t.Fatalf("record = %v", c)
	}
}

func TestRestoredSpendCountsAgainstTheFallbackCap(t *testing.T) {
	first, j := capRT(t, 100)
	tk := task("R1")
	if _, err := first.Execute(context.Background(), tk, nil); err != nil {
		t.Fatal(err)
	}
	second, _ := capRT(t, 100)
	second.Journal = j
	if err := second.RestoreRun("run1"); err != nil {
		t.Fatal(err)
	}
	if _, err := second.Execute(context.Background(), tk, nil); !errors.Is(err, ErrBudgetExceeded) || !strings.Contains(err.Error(), "fallback max_cost_usd") {
		t.Fatalf("err = %v", err)
	}
	if n := len(second.AgentFor("R1", true).(*fakeAgent).reqs); n != 0 {
		t.Fatalf("fallback called %d times", n)
	}
}

func TestRestoreRunIgnoresOtherRuns(t *testing.T) {
	j := ranOnce(t)
	other := newRT(map[string]entry{"R": priced(reply(goodJSON))})
	other.Journal = j
	for _, id := range []string{"run10", "run10", "other"} {
		tk := task("R")
		tk.RunID = id
		if _, err := other.Execute(context.Background(), tk, nil); err != nil {
			t.Fatal(err)
		}
	}
	r := restored(t, j, nil)
	if got := r.ledgers["run1"].models.Totals(); got.Calls != 1 || got.Tokens != 150 {
		t.Fatalf("totals = %+v", got)
	}
}

func TestRestoreRunWithoutRecordsOrJournal(t *testing.T) {
	r := restored(t, newJournal(t), nil)
	if l := r.ledgers["run1"]; l == nil || l.models.Totals().Calls != 0 || l.toolCalls != 0 {
		t.Fatalf("ledger = %+v", l)
	}
	if err := r.RestoreRun(""); err == nil || !strings.HasPrefix(err.Error(), "restore run ") {
		t.Fatalf("empty run ID: %v", err)
	}
	none := newRT(nil)
	if err := none.RestoreRun("run1"); err == nil || !strings.HasPrefix(err.Error(), "restore run run1: ") || len(none.ledgers) != 0 {
		t.Fatalf("no journal: %v", err)
	}
}

func TestRestoreRunRefusesASecondRestore(t *testing.T) {
	r := restored(t, ranOnce(t), nil)
	if err := r.RestoreRun("run1"); err == nil || !strings.HasPrefix(err.Error(), "restore run run1: ") {
		t.Fatalf("err = %v", err)
	}
	if got := r.ledgers["run1"].models.Totals().Calls; got != 1 {
		t.Fatalf("calls = %d", got)
	}
	r.FinishRun("run1")
	if len(r.ledgers) != 0 {
		t.Fatalf("ledgers = %v", r.ledgers)
	}
}

var errJournal = errors.New("journal unavailable")

type listFails struct{ journal.Journal }

func (listFails) List(string) ([]string, error) { return nil, errJournal }

type latestFails struct{ journal.Journal }

func (latestFails) Latest(string, string) (journal.Record, error) {
	return journal.Record{}, errJournal
}

// badPayload returns records no Append would accept.
type badPayload struct{ journal.Journal }

func (b badPayload) Latest(kind, id string) (journal.Record, error) {
	rec, err := b.Journal.Latest(kind, id)
	rec.Payload = json.RawMessage(`{`)
	return rec, err
}

// put appends a record as it stands.
func put(t *testing.T, j journal.Journal, kind, id, payload string) {
	t.Helper()
	if err := j.Append(journal.Record{ID: id, Kind: kind, Revision: 1, RevisionID: journal.RevisionID(id, 1),
		SchemaVersion: journal.SchemaVersion, CreatedAt: time.Now(), Payload: json.RawMessage(payload)}); err != nil {
		t.Fatal(err)
	}
}

func TestRestoreRunFailsAndLeavesNoLedger(t *testing.T) {
	type rec struct{ kind, id, payload string }
	records := func(rs ...rec) func(*testing.T) journal.Journal {
		return func(t *testing.T) journal.Journal {
			j := newJournal(t)
			for _, r := range rs {
				put(t, j, r.kind, r.id, r.payload)
			}
			return j
		}
	}
	wrapped := func(wrap func(journal.Journal) journal.Journal) func(*testing.T) journal.Journal {
		return func(t *testing.T) journal.Journal { return wrap(ranOnce(t)) }
	}
	call := func(agent, n string) rec {
		return rec{"model_call", "run1/" + agent + "/call-" + n, `{"run_id":"run1","call":` + n + `}`}
	}
	tool := func(agent, n string) rec {
		return rec{"tool_call", "run1/" + agent + "/tool-" + n, `{"run_id":"run1","tool_call":` + n + `}`}
	}
	for name, c := range map[string]struct {
		journal func(*testing.T) journal.Journal
		want    string
		cause   error
	}{
		"call gap":       {journal: records(call("a", "1"), call("a", "3")), want: "model_call number 2 is missing"},
		"call duplicate": {journal: records(call("a", "1"), call("b", "1")), want: "model_call number 1 is used twice"},
		"tool gap":       {journal: records(tool("a", "2")), want: "tool_call number 1 is missing"},
		"tool duplicate": {journal: records(tool("a", "1"), tool("b", "1")), want: "tool_call number 1 is used twice"},
		"other run": {journal: records(rec{"model_call", "run1/a/call-1", `{"run_id":"run2","call":1}`}),
			want: `belongs to run "run2"`},
		"bad payload": {journal: wrapped(func(j journal.Journal) journal.Journal { return badPayload{j} }), want: "decode model_call"},
		"list fails":  {journal: wrapped(func(j journal.Journal) journal.Journal { return listFails{j} }), cause: errJournal},
		"read fails":  {journal: wrapped(func(j journal.Journal) journal.Journal { return latestFails{j} }), cause: errJournal},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRT(nil)
			r.Journal = c.journal(t)
			err := r.RestoreRun("run1")
			if err == nil || !strings.HasPrefix(err.Error(), "restore run run1: ") || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v", err)
			}
			if c.cause != nil && !errors.Is(err, c.cause) {
				t.Fatalf("err = %v does not wrap %v", err, c.cause)
			}
			if len(r.ledgers) != 0 {
				t.Fatalf("ledgers = %v", r.ledgers)
			}
		})
	}
}
