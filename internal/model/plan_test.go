package model

import (
	"context"
	"encoding/json"
	"errors"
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
		return llm.Response{Text: text, Billing: llm.BillingPlan, Usage: llm.Usage{InputTokens: 100, OutputTokens: 50}}, nil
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
	if l := r.ledgers["run1"]; l.costUSD != 0 || l.tokens != 150 {
		t.Fatalf("ledger = %+v: plan tokens count, plan dollars do not", *l)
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
			if r.ledgers["run1"].costUSD <= 0 {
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
		return llm.Response{Text: goodJSON, Usage: llm.Usage{InputTokens: 1_000_000, OutputTokens: 0}}, nil // $3.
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
	r.ledgers["run1"] = &ledger{costUSD: 5} // Metered spend already over the cap.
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
	r2.ledgers["run1"] = &ledger{costUSD: 5}
	if _, err := r2.Execute(context.Background(), task("R"), nil); !errors.Is(err, ErrBudgetExceeded) {
		t.Fatalf("metered: %v", err)
	}
}

func TestRefusedCallIsNotJournaledAsPlanAndErrorsAreRedacted(t *testing.T) {
	plan := newPlan("", used(1, 1))
	plan.run = func(context.Context, llm.Request) (llm.Response, error) {
		// An adapter that refused: no Billing, usage still reported.
		return llm.Response{Usage: llm.Usage{InputTokens: 5, OutputTokens: 5}}, errors.New("refused: ANTHROPIC_API_KEY=sk-ant-abcdef123456")
	}
	plan.qerr = errors.New("quota: Bearer abcdef123456789")
	r, j := planRT(t, plan, nil)
	if _, err := r.Execute(context.Background(), task("R"), nil); err == nil {
		t.Fatal("want an error")
	}
	c := readCall(t, j, 1)
	if c["billing"] != nil {
		t.Errorf("billing = %v, want absent for a refused call", c["billing"])
	}
	if b, _ := json.Marshal(c); strings.Contains(string(b), "abcdef") {
		t.Errorf("secret journaled: %s", b)
	}
}
