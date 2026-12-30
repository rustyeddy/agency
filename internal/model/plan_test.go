package model

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rustyeddy/agency/internal/journal"
	"github.com/rustyeddy/agency/internal/llm"
	"github.com/rustyeddy/agency/internal/workflow"
)

// planAgent is a plan provider's agent: it answers, reads a quota and counts
// both.
type planAgent struct {
	*fakeAgent
	quota llm.Quota
	qerr  error
	reads int
}

func (p *planAgent) Quota(context.Context) (llm.Quota, error) { p.reads++; return p.quota, p.qerr }

func newPlan(text string, q llm.Quota) *planAgent {
	p := &planAgent{quota: q}
	p.fakeAgent = &fakeAgent{run: func(context.Context, llm.Request) (llm.Response, error) {
		return llm.Response{Text: text, Billing: llm.BillingPlan, Usage: llm.Usage{InputTokens: llm.Count(100), OutputTokens: llm.Count(50)}}, nil
	}}
	return p
}

func used(primary, secondary float64) llm.Quota {
	return llm.Quota{Source: "test", Windows: []llm.QuotaWindow{{Name: "primary", UsedPercent: primary}, {Name: "secondary", UsedPercent: secondary}}}
}

// planRT builds a runtime whose role runs on plan, with an optional fallback.
func planRT(t *testing.T, plan *planAgent, fallback llm.Agent) (*Runtime, journal.Journal) {
	t.Helper()
	j, err := journal.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	e := ent(plan)
	e.plan, e.quota = true, plan
	e.llm = workflow.LLM{Provider: "codex", Model: "plan-model"}
	if fallback != nil {
		f := ent(fallback)
		f.llm = workflow.LLM{Provider: "openrouter", Model: "fb-model", InputUSDPerMTok: 3, OutputUSDPerMTok: 15}
		e.fallback = &f
	}
	r := newRT(map[string]entry{"R": e})
	r.Journal = j
	return r, j
}

func TestPlanCallStaysOnThePlanBelowTheThreshold(t *testing.T) {
	plan, fb := newPlan(goodJSON, used(20, 89)), reply(goodJSON)
	r, j := planRT(t, plan, fb)
	if _, err := r.Execute(context.Background(), task("R"), nil); err != nil {
		t.Fatal(err)
	}
	if len(fb.reqs) != 0 || len(plan.reqs) != 1 {
		t.Fatalf("plan calls %d, fallback calls %d", len(plan.reqs), len(fb.reqs))
	}
	c := readCall(t, j, 1)
	if c["billing"] != "plan" || c["provider"] != "codex" || c["cost_usd"] != nil || c["fallback_from"] != nil || c["quota"] == nil {
		t.Fatalf("record = %v", c)
	}
	if u := r.ledgers["run1"].models.Totals(); u.SpentUSD != 0 || u.Tokens != 150 || u.OffPlan {
		t.Fatalf("totals = %+v: plan tokens count, plan dollars do not", u)
	}
}

func TestQuotaAtTheThresholdTakesTheFallbackAndSaysWhy(t *testing.T) {
	for name, q := range map[string]llm.Quota{
		"secondary at 90": used(10, 90),
		"primary at 95":   used(95, 0),
		"reached":         {Source: "test", Reached: true, Windows: []llm.QuotaWindow{{Name: "primary", UsedPercent: 1}}},
	} {
		t.Run(name, func(t *testing.T) {
			plan, fb := newPlan(goodJSON, q), reply(goodJSON)
			r, j := planRT(t, plan, fb)
			if _, err := r.Execute(context.Background(), task("R"), nil); err != nil {
				t.Fatal(err)
			}
			if len(plan.reqs) != 0 || len(fb.reqs) != 1 {
				t.Fatalf("plan calls %d, fallback calls %d", len(plan.reqs), len(fb.reqs))
			}
			c := readCall(t, j, 1)
			if c["provider"] != "openrouter" || c["billing"] != nil || c["fallback_from"] != "codex/plan-model" ||
				c["fallback_reason"] == "" || c["quota"] == nil || c["cost_usd"] == nil {
				t.Fatalf("record = %v", c)
			}
			if r.ledgers["run1"].models.Totals().SpentUSD <= 0 {
				t.Error("the fallback is metered and counts")
			}
		})
	}
}

func TestPlanLimitErrorSwitchesOnceAndNeverRetriesThePlan(t *testing.T) {
	plan, fb := newPlan("", used(10, 10)), reply(goodJSON)
	plan.run = func(context.Context, llm.Request) (llm.Response, error) {
		return llm.Response{Billing: llm.BillingPlan}, wrapQuota("hit your usage limit")
	}
	r, j := planRT(t, plan, fb)
	if _, err := r.Execute(context.Background(), task("R"), nil); err != nil {
		t.Fatal(err)
	}
	if len(plan.reqs) != 1 || len(fb.reqs) != 1 {
		t.Fatalf("plan calls %d, fallback calls %d", len(plan.reqs), len(fb.reqs))
	}
	first, second := readCall(t, j, 1), readCall(t, j, 2)
	if first["status"] != "error" || first["billing"] != "plan" || first["fallback_from"] != nil {
		t.Fatalf("plan attempt = %v", first)
	}
	if second["provider"] != "openrouter" || second["fallback_from"] != "codex/plan-model" || !strings.Contains(second["fallback_reason"].(string), "usage limit") || second["status"] != "ok" {
		t.Fatalf("fallback attempt = %v", second)
	}
	if second["attempt"] != float64(2) {
		t.Errorf("attempt = %v", second["attempt"])
	}
}

func wrapQuota(msg string) error { return errors.Join(llm.ErrQuota, errors.New(msg)) }

func TestUnreadableQuotaProceedsOnThePlanAndIsRecorded(t *testing.T) {
	plan, fb := newPlan(goodJSON, llm.Quota{}), reply(goodJSON)
	plan.qerr = errors.Join(llm.ErrQuotaUnknown, errors.New("no interface"))
	r, j := planRT(t, plan, fb)
	if _, err := r.Execute(context.Background(), task("R"), nil); err != nil {
		t.Fatal(err)
	}
	if len(plan.reqs) != 1 || len(fb.reqs) != 0 {
		t.Fatalf("plan calls %d, fallback calls %d", len(plan.reqs), len(fb.reqs))
	}
	if c := readCall(t, j, 1); c["quota"] != nil || !strings.Contains(c["quota_error"].(string), "unknown") {
		t.Fatalf("record = %v", c)
	}
}

func TestWithoutAFallbackOnlyAReachedLimitStopsTheRun(t *testing.T) {
	plan := newPlan(goodJSON, used(99, 99))
	r, _ := planRT(t, plan, nil)
	if _, err := r.Execute(context.Background(), task("R"), nil); err != nil || len(plan.reqs) != 1 {
		t.Fatalf("near the limit but not reached, the plan is still used: err=%v", err)
	}
	plan = newPlan(goodJSON, llm.Quota{Reached: true})
	r, _ = planRT(t, plan, nil)
	if _, err := r.Execute(context.Background(), task("R"), nil); !errors.Is(err, llm.ErrQuota) || len(plan.reqs) != 0 {
		t.Fatalf("err = %v, plan calls %d", err, len(plan.reqs))
	}
	plan = newPlan("", used(0, 0))
	plan.run = func(context.Context, llm.Request) (llm.Response, error) { return llm.Response{}, wrapQuota("limit") }
	r, _ = planRT(t, plan, nil)
	if _, err := r.Execute(context.Background(), task("R"), nil); !errors.Is(err, llm.ErrQuota) || len(plan.reqs) != 1 {
		t.Fatalf("a limit error with no fallback fails, once: %v (%d calls)", err, len(plan.reqs))
	}
}

func TestTheDollarCapAppliesToFallbackCalls(t *testing.T) {
	plan, fb := newPlan(goodJSON, used(95, 0)), reply(goodJSON)
	fb.run = func(context.Context, llm.Request) (llm.Response, error) {
		return llm.Response{Text: goodJSON, Usage: llm.Usage{InputTokens: llm.Count(1_000_000), OutputTokens: llm.Count(0)}}, nil // $3.
	}
	r, _ := planRT(t, plan, fb)
	r.limits.MaxCostUSDPerRun = 2
	if _, err := r.Execute(context.Background(), task("R"), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Execute(context.Background(), task("R"), nil); !errors.Is(err, ErrBudgetExceeded) {
		t.Fatalf("second call: %v", err)
	}
	if len(fb.reqs) != 1 {
		t.Fatalf("fallback calls = %d", len(fb.reqs))
	}
}

// fakeCLIs puts a stub `codex` on a PATH of its own and returns getenv for it.
func fakeCLIs(t *testing.T, names ...string) func(string) string {
	t.Helper()
	dir := t.TempDir()
	for _, n := range names {
		if err := os.WriteFile(filepath.Join(dir, n), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return env(map[string]string{"PATH": dir, "HOME": "/home/x", "OPENROUTER_API_KEY": "k"})
}

func planCfg(l workflow.LLM) workflow.Config {
	return workflow.Config{Authority: testAuthority, LLM: &l, Agents: []workflow.Agent{{ID: "a", Role: "Analyst"}}}
}

func TestNewBuildsPlanEntriesWithFallback(t *testing.T) {
	fb := &workflow.LLM{Provider: "openrouter", Model: "fb", InputUSDPerMTok: 3, OutputUSDPerMTok: 15}
	for _, p := range []string{"codex", "claude-code"} {
		bin := map[string]string{"codex": "codex", "claude-code": "claude"}[p]
		r, err := New(planCfg(workflow.LLM{Provider: p, Model: "m", Fallback: fb}), fakeCLIs(t, bin))
		if err != nil {
			t.Fatalf("%s: %v", p, err)
		}
		e := r.roles["Analyst"]
		if !e.plan || e.quota == nil || e.fallback == nil || e.fallback.plan || e.timeout != defaultPlanTimeout || e.llm.SwitchPercent() != 90 {
			t.Fatalf("%s: entry = %+v", p, e)
		}
	}
	if _, err := New(planCfg(workflow.LLM{Provider: "codex", Model: "m"}), fakeCLIs(t)); err == nil || !strings.Contains(err.Error(), "codex CLI") {
		t.Fatalf("missing CLI: %v", err)
	}
	// A plan needs no API key and no prices, even with a dollar cap; its fallback does.
	c := planCfg(workflow.LLM{Provider: "codex", Model: "m"})
	c.Limits.MaxCostUSDPerRun = 2
	if _, err := New(c, fakeCLIs(t, "codex")); err != nil {
		t.Fatalf("plan with cost cap: %v", err)
	}
	c = planCfg(workflow.LLM{Provider: "codex", Model: "m", Fallback: &workflow.LLM{Provider: "openrouter", Model: "fb"}})
	c.Limits.MaxCostUSDPerRun = 2
	if _, err := New(c, fakeCLIs(t, "codex")); err == nil || !strings.Contains(err.Error(), "fallback") {
		t.Fatalf("fallback without prices under a cap: %v", err)
	}
	// A fallback's API key is checked before any call.
	c = planCfg(workflow.LLM{Provider: "codex", Model: "m", Fallback: fb})
	if _, err := New(c, env(map[string]string{"PATH": filepath.Dir(mustLook(t, fakeCLIs(t, "codex")))})); err == nil || !strings.Contains(err.Error(), "OPENROUTER_API_KEY") {
		t.Fatalf("fallback key: %v", err)
	}
}

func mustLook(t *testing.T, getenv func(string) string) string {
	t.Helper()
	return filepath.Join(getenv("PATH"), "codex")
}

func TestDollarCapDoesNotStopPlanCalls(t *testing.T) {
	plan := newPlan(goodJSON, used(1, 1))
	r, _ := planRT(t, plan, nil)
	r.limits.MaxCostUSDPerRun = 1
	spend(r, "run1", 5) // Metered spend already over the cap.
	if _, err := r.Execute(context.Background(), task("R"), nil); err != nil {
		t.Fatalf("plan call stopped by the dollar cap: %v", err)
	}
	// Call and token limits still hold for plan calls.
	r.limits.MaxCallsPerRun = 1
	if _, err := r.Execute(context.Background(), task("R"), nil); !errors.Is(err, ErrBudgetExceeded) {
		t.Fatalf("call limit: %v", err)
	}
	// A metered call is still held to the cap.
	fb := reply(goodJSON)
	r2 := runtimeWith("R", fb)
	r2.limits.MaxCostUSDPerRun = 1
	spend(r2, "run1", 5)
	if _, err := r2.Execute(context.Background(), task("R"), nil); !errors.Is(err, ErrBudgetExceeded) {
		t.Fatalf("metered: %v", err)
	}
}

func TestRefusedCallIsNotJournaledAsPlanAndErrorsAreRedacted(t *testing.T) {
	plan := newPlan("", used(1, 1))
	plan.run = func(context.Context, llm.Request) (llm.Response, error) {
		// An adapter that refused: no Billing, usage still reported.
		return llm.Response{Usage: llm.Usage{InputTokens: llm.Count(5), OutputTokens: llm.Count(5)}}, errors.New("refused: ANTHROPIC_API_KEY=sk-ant-abcdef123456")
	}
	plan.qerr = errors.New("quota: Bearer abcdef123456789")
	r, j := planRT(t, plan, nil)
	if _, err := r.Execute(context.Background(), task("R"), nil); err == nil {
		t.Fatal("want an error")
	}
	c := readCall(t, j, 1)
	if c["billing"] != "unknown" {
		t.Errorf("billing = %v, want unknown for a refused plan-provider call", c["billing"])
	}
	if b, _ := json.Marshal(c); strings.Contains(string(b), "abcdef") {
		t.Errorf("secret journaled: %s", b)
	}
}

// toolsRT is planRT for an agent that lists a tool, with a fallback that asks
// for it once and then answers.
func toolsRT(t *testing.T, plan *planAgent) (*Runtime, *fakeAgent, journal.Journal) {
	t.Helper()
	n := 0
	fb := &fakeAgent{run: func(context.Context, llm.Request) (llm.Response, error) {
		if n++; n == 1 {
			return llm.Response{Calls: []llm.ToolCall{{ID: "c1", Name: "reader", Input: json.RawMessage(`{}`)}}, State: json.RawMessage(`{}`),
				Usage: llm.Usage{InputTokens: llm.Count(10), OutputTokens: llm.Count(5)}}, nil
		}
		return llm.Response{Text: goodJSON, Usage: llm.Usage{InputTokens: llm.Count(10), OutputTokens: llm.Count(5)}}, nil
	}}
	r, j := planRT(t, plan, fb)
	r.tools = map[string]llm.ToolDef{"reader": {Name: "reader", Description: "reads", Schema: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}}}`)}}
	return r, fb, j
}

func planToolTask() workflow.Task {
	tk := task("R")
	tk.Agent.Tools = []string{"reader"}
	return tk
}

func TestOnlyTheFallbackIsOfferedAgencyTools(t *testing.T) {
	var used []string
	callTool := func(_ context.Context, name string, _ json.RawMessage) (json.RawMessage, error) {
		used = append(used, name)
		return json.RawMessage(`{"ok":true}`), nil
	}
	// The plan has room: its CLI gets no tools and no tool instructions.
	plan := newPlan(goodJSON, used_(10))
	r, fb, _ := toolsRT(t, plan)
	if _, err := r.Execute(context.Background(), planToolTask(), callTool); err != nil {
		t.Fatal(err)
	}
	if q := plan.reqs[0]; len(q.Tools) != 0 || len(q.History) != 0 || strings.Contains(q.Instructions, "provided tools") {
		t.Fatalf("plan request = %+v", q)
	}
	if len(fb.reqs) != 0 || len(used) != 0 {
		t.Fatalf("fallback calls %d, tool calls %v", len(fb.reqs), used)
	}
	// The plan is used up: the fallback gets the tools, uses them, and the
	// tool conversation stays on it even if the quota reads fine again.
	plan = newPlan(goodJSON, used_(95))
	r, fb, j := toolsRT(t, plan)
	if _, err := r.Execute(context.Background(), planToolTask(), callTool); err != nil {
		t.Fatal(err)
	}
	if len(plan.reqs) != 0 || len(fb.reqs) != 2 || len(fb.reqs[0].Tools) != 1 || !strings.Contains(fb.reqs[0].Instructions, "provided tools") {
		t.Fatalf("plan %d, fallback requests %+v", len(plan.reqs), fb.reqs)
	}
	if len(fb.reqs[1].History) != 1 || len(used) != 1 || used[0] != "reader" {
		t.Fatalf("history %d, tools used %v", len(fb.reqs[1].History), used)
	}
	if c := readCall(t, j, 2); c["provider"] != "openrouter" || c["fallback_from"] != "codex/plan-model" {
		t.Fatalf("second call = %v", c)
	}
	// A plan that fails with its limit mid-call hands the tools to the fallback.
	plan = newPlan("", used_(10))
	plan.run = func(context.Context, llm.Request) (llm.Response, error) {
		return llm.Response{}, wrapQuota("usage limit")
	}
	r, fb, _ = toolsRT(t, plan)
	used = nil
	if _, err := r.Execute(context.Background(), planToolTask(), callTool); err != nil {
		t.Fatal(err)
	}
	if len(plan.reqs) != 1 || len(plan.reqs[0].Tools) != 0 || len(fb.reqs[0].Tools) != 1 || len(used) != 1 {
		t.Fatalf("plan %+v fallback %+v", plan.reqs, fb.reqs)
	}
}

func used_(p float64) llm.Quota { return used(p, 0) }

func capRT(t *testing.T, runCap float64) (*Runtime, journal.Journal) {
	t.Helper()
	j, err := journal.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	entries := map[string]entry{}
	for _, role := range []string{"R1", "R2"} {
		plan := newPlan(goodJSON, used_(99))
		fb := reply(goodJSON)
		fb.run = func(context.Context, llm.Request) (llm.Response, error) {
			return llm.Response{Text: goodJSON, Usage: llm.Usage{InputTokens: llm.Count(1_000_000), OutputTokens: llm.Count(0)}}, nil // $3 at $3/MTok.
		}
		e := ent(plan)
		e.plan, e.quota, e.llm = true, plan, workflow.LLM{Provider: "codex", Model: "plan-model"}
		f := ent(fb)
		f.llm = workflow.LLM{Provider: "openrouter", Model: "fb-model", InputUSDPerMTok: 3, OutputUSDPerMTok: 15}
		f.costCap = 2
		e.fallback = &f
		entries[role] = e
	}
	r := newRT(entries)
	r.Journal = j
	r.limits.MaxCostUSDPerRun = runCap
	r.limits.MaxTokensPerRun = 100_000_000
	return r, j
}

func TestEachFallbackHasItsOwnDollarCapAndTheRunCapStillApplies(t *testing.T) {
	r, j := capRT(t, 100)
	ctx := context.Background()
	if _, err := r.Execute(ctx, task("R1"), nil); err != nil { // $3: over R1's $2 cap.
		t.Fatal(err)
	}
	_, err := r.Execute(ctx, task("R1"), nil)
	if !errors.Is(err, ErrBudgetExceeded) || !strings.Contains(err.Error(), "max_cost_usd") {
		t.Fatalf("R1 second call: %v", err)
	}
	if c := readCall(t, j, 2); c["status"] != "error" || !strings.Contains(c["error"].(string), "max_cost_usd") || c["fallback_from"] == nil {
		t.Fatalf("the cap is journaled with its reason: %v", c)
	}
	if _, err := r.Execute(ctx, task("R2"), nil); err != nil {
		t.Fatalf("R2 has its own cap: %v", err)
	}
	// The run-wide cap is kept on top of the per-fallback caps.
	r, _ = capRT(t, 5)
	for _, role := range []string{"R1", "R2"} {
		if _, err := r.Execute(ctx, task(role), nil); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := r.Execute(ctx, task("R1"), nil); !errors.Is(err, ErrBudgetExceeded) || strings.Contains(err.Error(), "max_cost_usd") {
		t.Fatalf("run-wide cap: %v", err)
	}
}

type logBuf struct{ strings.Builder }

func (l *logBuf) Write(p []byte) (int, error) { return l.Builder.Write(p) }

func TestNoLogOrJournalCarriesRawQuotaErrorText(t *testing.T) {
	var buf logBuf
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	defer slog.SetDefault(old)
	plan := newPlan(goodJSON, llm.Quota{})
	plan.qerr = errors.Join(llm.ErrQuotaUnknown, errors.New("app server: OPENAI_API_KEY=sk-live-abcdef123456 Bearer abcdef123456789"))
	r, j := planRT(t, plan, nil)
	if _, err := r.Execute(context.Background(), task("R"), nil); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "plan quota unknown") || strings.Contains(buf.String(), "abcdef") || strings.Contains(buf.String(), "sk-live") {
		t.Fatalf("log = %s", buf.String())
	}
	if b, _ := json.Marshal(readCall(t, j, 1)); strings.Contains(string(b), "abcdef") {
		t.Fatalf("journal = %s", b)
	}
	// And the retry log of a failing call.
	buf.Reset()
	bad := &fakeAgent{run: func(context.Context, llm.Request) (llm.Response, error) {
		return llm.Response{}, &llm.StatusError{Provider: "p", Status: 503, Body: "key=sk-live-abcdef123456"}
	}}
	e := ent(bad)
	e.retries = 1
	r2 := newRT(map[string]entry{"R": e})
	_, _ = r2.Execute(context.Background(), task("R"), nil)
	if strings.Contains(buf.String(), "abcdef") {
		t.Fatalf("retry log = %s", buf.String())
	}
}

func TestPlanProviderGetsPinnedEvidenceReadByAgency(t *testing.T) {
	plan := newPlan(goodJSON, used_(10))
	r, j := planRT(t, plan, reply(goodJSON))
	r.tools = map[string]llm.ToolDef{
		"pr-view":    {Name: "pr-view", Schema: json.RawMessage(`{"type":"object"}`)},
		"pr-diff":    {Name: "pr-diff", Schema: json.RawMessage(`{"type":"object","properties":{}}`)},
		"issue-view": {Name: "issue-view", Schema: json.RawMessage(`{"type":"object","properties":{"number":{"type":"integer"}}}`)},
		"repo-file":  {Name: "repo-file", Schema: json.RawMessage(`{"type":"object","properties":{"object":{"type":"string"}}}`)},
	}
	var calls []string
	callTool := func(_ context.Context, name string, in json.RawMessage) (json.RawMessage, error) {
		calls = append(calls, name+string(in))
		switch name {
		case "pr-view":
			return json.RawMessage(`{"exit_code":0,"stdout":"{\"body\":\"Closes #7 and fixes #8\"}"}`), nil
		case "pr-diff":
			return json.RawMessage(`{"exit_code":0,"stdout":"+added line\n","stdout_truncated":true}`), nil
		}
		return json.RawMessage(`{"exit_code":0,"stdout":"issue text for ` + string(in) + `"}`), nil
	}
	tk := task("R")
	tk.Agent.Tools = []string{"pr-view", "pr-diff", "issue-view", "repo-file"}
	if _, err := r.Execute(context.Background(), tk, callTool); err != nil {
		t.Fatal(err)
	}
	if strings.Join(calls, " ") != `pr-view{} pr-diff{} issue-view{"number":7} issue-view{"number":8}` {
		t.Fatalf("calls = %v", calls)
	}
	q := plan.reqs[0]
	for _, want := range []string{"Pinned evidence", "=== pr-diff", "+added line", "[TRUNCATED", "issue text for", "no agency tools"} {
		if !strings.Contains(q.Prompt, want) {
			t.Errorf("prompt lacks %q", want)
		}
	}
	if len(q.Tools) != 0 {
		t.Error("the CLI is offered no tools")
	}
	// The reads are journaled exactly like a model's tool calls.
	rec, err := j.Latest("tool_call", "run1/analyst/tool-2")
	if err != nil {
		t.Fatal(err)
	}
	var tr map[string]any
	if json.Unmarshal(rec.Payload, &tr) != nil || tr["tool"] != "pr-diff" || tr["truncated"] != true || tr["model_call"] != float64(0) {
		t.Errorf("tool record = %s", rec.Payload)
	}
	if ids, _ := j.List("tool_call"); len(ids) != 4 {
		t.Errorf("tool records = %v", ids)
	}
}

func TestEvidenceIsNotReadWhenTheFallbackServes(t *testing.T) {
	plan := newPlan(goodJSON, used_(95))
	r, _ := planRT(t, plan, reply(goodJSON))
	r.tools = map[string]llm.ToolDef{"pr-diff": {Name: "pr-diff", Schema: json.RawMessage(`{"type":"object"}`)}}
	var calls int
	callTool := func(context.Context, string, json.RawMessage) (json.RawMessage, error) {
		calls++
		return json.RawMessage(`{}`), nil
	}
	tk := task("R")
	tk.Agent.Tools = []string{"pr-diff"}
	if _, err := r.Execute(context.Background(), tk, callTool); err != nil {
		t.Fatal(err)
	}
	if calls != 0 {
		t.Errorf("agency read evidence %d times for a call the fallback served", calls)
	}
}

func TestUnconfirmedPlanCallThatHitsTheLimitSwitchesAndIsJournaledUnknown(t *testing.T) {
	plan, fb := newPlan("", used(1, 1)), reply(goodJSON)
	plan.run = func(context.Context, llm.Request) (llm.Response, error) {
		return llm.Response{}, wrapQuota("hit your weekly limit")
	}
	r, j := planRT(t, plan, fb)
	if _, err := r.Execute(context.Background(), task("R"), nil); err != nil || len(fb.reqs) != 1 {
		t.Fatalf("err = %v, fallback calls %d", err, len(fb.reqs))
	}
	if c := readCall(t, j, 1); c["billing"] != "unknown" || c["status"] != "error" {
		t.Fatalf("plan attempt = %v", c)
	}
}

func TestDeclaredEvidenceFillsRunVariablesAndReadsOnlyWhatIsDeclared(t *testing.T) {
	plan := newPlan(goodJSON, used_(10))
	r, _ := planRT(t, plan, reply(goodJSON))
	r.Vars = map[string]string{"issue": "42"}
	r.tools = map[string]llm.ToolDef{
		"issue-view": {Name: "issue-view", Schema: json.RawMessage(`{"type":"object","properties":{"number":{"type":"integer"}}}`)},
		"pr-diff":    {Name: "pr-diff", Schema: json.RawMessage(`{"type":"object"}`)}, // Parameterless but not declared.
	}
	var calls []string
	callTool := func(_ context.Context, name string, in json.RawMessage) (json.RawMessage, error) {
		calls = append(calls, name+string(in))
		return json.RawMessage(`{"exit_code":0,"stdout":"the issue"}`), nil
	}
	tk := task("R")
	tk.Agent.Tools = []string{"issue-view", "pr-diff"}
	tk.Agent.Evidence = []workflow.Evidence{{Tool: "issue-view", Args: map[string]string{"number": "{issue}"}}}
	if _, err := r.Execute(context.Background(), tk, callTool); err != nil {
		t.Fatal(err)
	}
	if strings.Join(calls, " ") != `issue-view{"number":42}` || !strings.Contains(plan.reqs[0].Prompt, "the issue") {
		t.Fatalf("calls = %v", calls)
	}
	// A variable the run does not have fails the call before any read.
	r.Vars = nil
	calls = nil
	if _, err := r.Execute(context.Background(), tk, callTool); err == nil || !strings.Contains(err.Error(), "{issue}") || len(calls) != 0 {
		t.Fatalf("err = %v calls = %v", err, calls)
	}
}

// A call the plan provider refused on billing or tool policy is terminal: it is
// not moved to the paid fallback even if the same output also said "limit".
func TestRefusedPlanCallNeverSwitchesToTheFallback(t *testing.T) {
	for name, err := range map[string]error{
		"api billing + limit": errors.Join(llm.ErrQuota, llm.ErrRefused, errors.New("apiKeySource")),
		"policy + limit":      errors.Join(llm.ErrRefused, llm.ErrQuota),
	} {
		t.Run(name, func(t *testing.T) {
			plan, fb := newPlan("", used(1, 1)), reply(goodJSON)
			plan.run = func(context.Context, llm.Request) (llm.Response, error) { return llm.Response{}, err }
			r, j := planRT(t, plan, fb)
			if _, got := r.Execute(context.Background(), task("R"), nil); !errors.Is(got, llm.ErrRefused) {
				t.Fatalf("err = %v", got)
			}
			if len(plan.reqs) != 1 || len(fb.reqs) != 0 {
				t.Fatalf("plan calls %d, fallback calls %d", len(plan.reqs), len(fb.reqs))
			}
			if ids, _ := j.List("model_call"); len(ids) != 1 {
				t.Fatalf("records = %v", ids)
			}
		})
	}
}
