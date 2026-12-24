//go:build unix

package claudecode

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rustyeddy/agency/internal/llm"
)

const (
	paidKey   = "or-very-secret-key"
	paidModel = "anthropic/claude-sonnet-5.6"
)

func result(subtype string, isError bool, extra string) string {
	e := "false"
	if isError {
		e = "true"
	}
	return `{"type":"result","subtype":"` + subtype + `","is_error":` + e + extra + "}\n"
}

const (
	usedModel = `,"modelUsage":{"` + paidModel + `":{"contextWindow":200000}}`
	good      = `,"result":"hello","total_cost_usd":0.5`
)

// paidRun runs a paid call whose CLI prints run and exits with code.
func paidRun(t *testing.T, run, code string) (llm.Response, error, string) {
	t.Helper()
	bin, data := fakeClaude(t, `{"loggedIn":false}`)
	write(t, filepath.Join(data, "run.out"), run)
	write(t, filepath.Join(data, "run.code"), code)
	a := New(bin, paidModel, "", env(map[string]string{"PATH": "/usr/bin:/bin", "HOME": "/home/x", "OR_KEY": paidKey,
		"ANTHROPIC_API_KEY": "sk-api"}))
	a.OpenRouter, a.Strict = &OpenRouter{KeyEnv: "OR_KEY"}, true
	res, err := a.RunIn(context.Background(), t.TempDir(), llm.Request{}, WithMaxBudget(0.25))
	return res, err, data
}

func TestPaidModeEnvironmentAndArguments(t *testing.T) {
	res, err, data := paidRun(t, initPlan+result("success", false, good+usedModel), "0")
	if err != nil {
		t.Fatal(err)
	}
	// A rate-limit event is there, and the call is still not the plan's.
	if res.Billing != "" || res.Text != "hello" || res.Quota != nil {
		t.Errorf("res = %+v", res)
	}
	if usd, ok := res.Usage.TrustedCost(); !ok || usd != 0.5 || res.Usage.NotionalCost != nil {
		t.Errorf("usage = %+v", res.Usage)
	}
	got := read(t, filepath.Join(data, "env"))
	for _, want := range []string{"ANTHROPIC_BASE_URL=https://openrouter.ai/api\n", "ANTHROPIC_AUTH_TOKEN=" + paidKey + "\n",
		"ANTHROPIC_API_KEY=\n", "CLAUDE_CODE_MAX_OUTPUT_TOKENS=8000\n", "CLAUDE_CODE_DISABLE_1M_CONTEXT=1\n",
		"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1\n", "ANTHROPIC_DEFAULT_HAIKU_MODEL=" + paidModel + "\n"} {
		if !strings.Contains(got, want) {
			t.Errorf("environment lacks %q:\n%s", want, got)
		}
	}
	argv := read(t, filepath.Join(data, "argv"))
	if !strings.Contains(argv, "--max-budget-usd 0.25") || strings.Contains(argv, paidKey) {
		t.Errorf("argv = %q", argv)
	}
	if calls := read(t, filepath.Join(data, "calls")); strings.Contains(calls, "auth") {
		t.Errorf("the login was checked: %q", calls)
	}
}

func TestPlanModeSeesNoPaidVariable(t *testing.T) {
	bin, data := fakeClaude(t, planAuth)
	write(t, filepath.Join(data, "run.out"), initPlan+resultOK)
	values := map[string]string{"PATH": "/usr/bin:/bin"}
	for _, n := range OpenRouterEnvNames {
		values[n] = "from-the-host"
	}
	a := New(bin, "m", "", env(values))
	if res, err := a.Run(context.Background(), llm.Request{}); err != nil || res.Billing != llm.BillingPlan {
		t.Fatalf("%+v %v", res, err)
	}
	got, argv := read(t, filepath.Join(data, "env")), read(t, filepath.Join(data, "argv"))
	for _, n := range OpenRouterEnvNames {
		if strings.Contains(got, n+"=") {
			t.Errorf("the plan call saw %s", n)
		}
	}
	if strings.Contains(argv, "--max-budget-usd") {
		t.Errorf("argv = %q", argv)
	}
	if _, err := a.RunIn(context.Background(), t.TempDir(), llm.Request{}, WithMaxBudget(1)); err == nil {
		t.Error("a plan call took a budget")
	}
}

func TestPaidCostAndErrors(t *testing.T) {
	haiku := `,"modelUsage":{"anthropic/claude-haiku-5.5":{"contextWindow":200000}}`
	both := `,"modelUsage":{"` + paidModel + `":{"contextWindow":200000},"x/y":{"contextWindow":1}}`
	wide := `,"modelUsage":{"` + paidModel + `":{"contextWindow":1000000}}`
	for name, tt := range map[string]struct {
		run, code string
		cost      float64 // -1 means unknown.
		want      error   // Nil with fails unset means success.
		fails     bool
	}{
		"other model":   {initOnly + result("success", false, good+haiku), "0", -1, nil, false},
		"a second one":  {initOnly + result("success", false, good+both), "0", -1, nil, false},
		"wide window":   {initOnly + result("success", false, good+wide), "0", -1, nil, false},
		"no modelUsage": {initOnly + result("success", false, good), "0", -1, nil, false},
		"no cost":       {initOnly + result("success", false, `,"result":"x"`+usedModel), "0", -1, nil, false},
		"budget": {initOnly + result("error_max_budget_usd", true, `,"total_cost_usd":0.3`+usedModel), "1",
			0.3, ErrBudget, true},
		"no credit": {initOnly + result("success", true, `,"result":"API Error: 402 out of credits","total_cost_usd":0,"modelUsage":{},"api_error_status":402`), "1",
			0, nil, true},
		"no credit, no modelUsage": {initOnly + result("success", true, `,"result":"API Error: 402","total_cost_usd":0,"api_error_status":402`), "1",
			-1, nil, true},
		"timed out": {initOnly + result("success", true, `,"result":"API Error: 408","total_cost_usd":0,"modelUsage":{},"api_error_status":408`), "1",
			-1, nil, true},
		"server error": {initOnly + result("success", true, `,"result":"API Error: 502","total_cost_usd":0,"modelUsage":{},"api_error_status":502`), "1",
			-1, nil, true},
		"not said to be an error": {initOnly + result("error_max_budget_usd", false, `,"total_cost_usd":0,"modelUsage":{},"api_error_status":402`), "1",
			-1, nil, true},
		"another error at zero": {initOnly + result("success", true, `,"result":"API Error: 402","total_cost_usd":0,"modelUsage":{}`), "1",
			-1, nil, true},
		"limit wording": {initOnly + rejectedEvent(99999999999) + result("success", true, `,"result":"You hit your limit, key `+paidKey+`","total_cost_usd":0.1`+usedModel), "1",
			0.1, nil, true},
		"api key": {strings.Replace(initOnly, `"none"`, `"ANTHROPIC_API_KEY"`, 1) + result("success", false, good+usedModel), "0",
			-1, ErrPaidUnverified, true},
		"extra tool": {strings.Replace(initOnly, `"Read"`, `"Bash"`, 1) + result("success", false, good+usedModel), "0",
			0.5, ErrToolPolicy, true},
		"no init":     {result("success", false, good+usedModel), "0", 0.5, llm.ErrRefused, true},
		"two results": {initOnly + result("success", false, good+usedModel) + result("success", false, good+usedModel), "0", -1, nil, true},
		"unverified":  {initOnly + "nope\n" + result("success", false, good+usedModel), "0", -1, ErrPaidUnverified, true},
		"no result":   {initOnly, "1", -1, nil, true},
	} {
		t.Run(name, func(t *testing.T) {
			res, err, _ := paidRun(t, tt.run, tt.code)
			if (err != nil) != tt.fails || tt.want != nil && !errors.Is(err, tt.want) {
				t.Fatalf("err = %v", err)
			}
			if errors.Is(err, llm.ErrQuota) || res.Billing == llm.BillingPlan || err != nil && (res.Text != "" || strings.Contains(err.Error(), paidKey)) {
				t.Errorf("res = %+v, err = %v", res, err)
			}
			usd, ok := res.Usage.TrustedCost()
			if ok != (tt.cost >= 0) || ok && usd != tt.cost {
				t.Errorf("cost = %v %t", usd, ok)
			}
		})
	}
}

func TestPaidModeNeedsAKeyAndABudget(t *testing.T) {
	bin, data := fakeClaude(t, planAuth)
	a := New(bin, paidModel, "", env(map[string]string{"K": "v"}))
	a.OpenRouter = &OpenRouter{KeyEnv: "UNSET"}
	ctx := context.Background()
	if _, err := a.RunIn(ctx, t.TempDir(), llm.Request{}, WithMaxBudget(1)); err == nil {
		t.Error("ran without a key")
	}
	a.OpenRouter.KeyEnv = "K"
	for _, opts := range [][]RunOption{nil, {WithMaxBudget(-1)}} {
		if _, err := a.RunIn(ctx, t.TempDir(), llm.Request{}, opts...); err == nil {
			t.Error("ran without a budget")
		}
	}
	a.TokenEnv = "K"
	if _, err := a.RunIn(ctx, t.TempDir(), llm.Request{}, WithMaxBudget(1)); err == nil {
		t.Error("ran with a token and a key")
	}
	if _, err := os.Lstat(filepath.Join(data, "calls")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the CLI ran: %v", err)
	}
}
