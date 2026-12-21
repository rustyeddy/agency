//go:build unix

package claudecode

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/rustyeddy/agency/internal/llm"
)

// fakeClaude writes a stand-in `claude` executable. `auth status` prints
// auth.json; a run records argv, environment and stdin and prints run.out.
func fakeClaude(t *testing.T, auth string) (bin, data string) {
	t.Helper()
	data = t.TempDir()
	script := `#!/bin/sh
D=` + data + `
echo "$@" >> $D/calls
if [ "$1" = auth ]; then
  [ -f $D/auth.sleep ] && sleep 30
  cat $D/auth.json
  exit $(cat $D/auth.code 2>/dev/null || echo 0)
fi
echo "$@" > $D/argv
env | sort > $D/env
pwd > $D/pwd
cat > $D/stdin
cat $D/run.out
exit $(cat $D/run.code 2>/dev/null || echo 0)
`
	bin = filepath.Join(t.TempDir(), "claude")
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(data, "auth.json"), auth)
	return bin, data
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

const planAuth = `{"loggedIn":true,"authMethod":"claude.ai","apiProvider":"firstParty","email":"someone@example.com"}`

const initPlan = `{"type":"system","subtype":"init","apiKeySource":"oauth","model":"served-model","tools":["Read","Grep","Glob"]}
`

const resultOK = `{"type":"result","subtype":"success","is_error":false,"result":"hello","total_cost_usd":0.5,"usage":{"input_tokens":10,"output_tokens":20,"cache_read_input_tokens":30,"cache_creation_input_tokens":4}}
`

func TestRunReturnsTextUsageAndPlanBilling(t *testing.T) {
	bin, data := fakeClaude(t, planAuth)
	write(t, filepath.Join(data, "run.out"), initPlan+`{"type":"rate_limit_event","rate_limit_info":{"status":"allowed_warning","utilization":0.8}}`+"\n"+resultOK)
	a := New(bin, "some-model", "", env(map[string]string{"PATH": "/usr/bin", "HOME": "/home/x"}))
	res, err := a.Run(context.Background(), llm.Request{Instructions: "INSTR", Prompt: "PROMPT"})
	if err != nil {
		t.Fatal(err)
	}
	u := res.Usage
	if res.Text != "hello" || res.Billing != llm.BillingPlan || u.InputTokens != 44 || u.OutputTokens != 20 || *u.CacheReadTokens != 30 ||
		u.ReportedCost != nil || u.NotionalCost == nil || *u.NotionalCost != 0.5 {
		t.Fatalf("res = %+v", res)
	}
	if _, ok := u.TrustedCost(); ok {
		t.Error("a plan call has no trusted dollar cost")
	}
	if res.Served.Model != "served-model" || res.Quota == nil || res.Quota.Status != "allowed_warning" || *res.Quota.Utilization != 0.8 || res.Quota.Reached {
		t.Fatalf("served/quota = %+v %+v", res.Served, res.Quota)
	}
	argv := read(t, filepath.Join(data, "argv"))
	for _, want := range []string{"-p", "--output-format stream-json", "--model some-model", "--restricted", "--tools=Read,Grep,Glob",
		"--allowedTools=Read,Grep,Glob", "--permission-mode dontAsk", "--no-session-persistence", "--strict-mcp-config"} {
		if !strings.Contains(argv, want) {
			t.Errorf("argv %q lacks %q", argv, want)
		}
	}
	for _, bad := range []string{"Bash", "Edit", "Write", "WebFetch", "INSTR", "PROMPT", "dangerously", "bypass"} {
		if strings.Contains(argv, bad) {
			t.Errorf("argv %q contains %q", argv, bad)
		}
	}
	if got := read(t, filepath.Join(data, "stdin")); !strings.Contains(got, "INSTR") || !strings.Contains(got, "PROMPT") {
		t.Errorf("stdin = %q", got)
	}
}

func TestRunPassesNoAPICredentials(t *testing.T) {
	bin, data := fakeClaude(t, planAuth)
	write(t, filepath.Join(data, "run.out"), initPlan+resultOK)
	secrets := map[string]string{"PATH": "/usr/bin", "HOME": "/home/x", "ANTHROPIC_API_KEY": "sk-secret", "ANTHROPIC_AUTH_TOKEN": "tok-secret",
		"ANTHROPIC_BASE_URL": "http://x", "CLAUDE_CODE_USE_BEDROCK": "bedrock-on", "CLAUDE_CODE_OAUTH_TOKEN": "oauth-secret", "OPENAI_API_KEY": "sk-o"}
	if _, err := New(bin, "m", "", env(secrets)).Run(context.Background(), llm.Request{}); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"env"} {
		got := read(t, filepath.Join(data, f))
		for k, v := range secrets {
			if k != "PATH" && k != "HOME" && (strings.Contains(got, k) || strings.Contains(got, v)) {
				t.Errorf("environment leaks %s", k)
			}
		}
		if !strings.Contains(got, "HOME=/home/x") {
			t.Errorf("environment lost HOME: %q", got)
		}
	}
}

func TestRefusesWhenTheLoginIsNotASubscription(t *testing.T) {
	for name, auth := range map[string]string{
		"console":    `{"loggedIn":true,"authMethod":"console","apiProvider":"firstParty"}`,
		"api key":    `{"loggedIn":true,"authMethod":"api_key","apiProvider":"firstParty"}`,
		"logged out": `{"loggedIn":false}`,
		"bedrock":    `{"loggedIn":true,"authMethod":"claude.ai","apiProvider":"bedrock"}`,
		"unreadable": `not json`,
	} {
		t.Run(name, func(t *testing.T) {
			bin, data := fakeClaude(t, auth)
			write(t, filepath.Join(data, "run.out"), initPlan+resultOK)
			_, err := New(bin, "m", "", env(nil)).Run(context.Background(), llm.Request{})
			if !errors.Is(err, ErrAPIBilling) {
				t.Fatalf("err = %v", err)
			}
			if _, serr := os.Stat(filepath.Join(data, "argv")); serr == nil {
				t.Error("the model call must not run")
			}
		})
	}
}

func TestRefusesWithoutAffirmativeSubscriptionEvidence(t *testing.T) {
	for name, run := range map[string]string{
		"api key":      strings.Replace(initPlan, `"oauth"`, `"ANTHROPIC_API_KEY"`, 1) + resultOK,
		"none":         strings.Replace(initPlan, `"oauth"`, `"none"`, 1) + resultOK,
		"helper":       strings.Replace(initPlan, `"oauth"`, `"apiKeyHelper"`, 1) + resultOK,
		"unknown":      strings.Replace(initPlan, `"oauth"`, `"something-new"`, 1) + resultOK,
		"empty":        strings.Replace(initPlan, `"oauth"`, `""`, 1) + resultOK,
		"absent field": `{"type":"system","subtype":"init","model":"m","tools":["Read"]}` + "\n" + resultOK,
		"no init":      resultOK,
		"malformed":    "{not json\n" + resultOK,
	} {
		t.Run(name, func(t *testing.T) {
			bin, data := fakeClaude(t, planAuth)
			write(t, filepath.Join(data, "run.out"), run)
			res, err := New(bin, "m", "", env(nil)).Run(context.Background(), llm.Request{})
			if !errors.Is(err, ErrAPIBilling) || res.Billing == llm.BillingPlan || res.Text != "" {
				t.Fatalf("res = %+v err = %v", res, err)
			}
		})
	}
}

func TestRefusesUnexpectedTools(t *testing.T) {
	bin, data := fakeClaude(t, planAuth)
	write(t, filepath.Join(data, "run.out"), strings.Replace(initPlan, `"Glob"`, `"Glob","Bash"`, 1)+resultOK)
	if _, err := New(bin, "m", "", env(nil)).Run(context.Background(), llm.Request{}); err == nil || !strings.Contains(err.Error(), "tools") {
		t.Fatalf("err = %v", err)
	}
}

// The login can change between calls: it is checked before every call, and a
// call after the change is refused, not treated as plan billing.
func TestAuthIsCheckedBeforeEveryCall(t *testing.T) {
	bin, data := fakeClaude(t, planAuth)
	write(t, filepath.Join(data, "run.out"), initPlan+resultOK)
	a := New(bin, "m", "", env(nil))
	if res, err := a.Run(context.Background(), llm.Request{}); err != nil || res.Billing != llm.BillingPlan {
		t.Fatalf("first call: %+v %v", res, err)
	}
	write(t, filepath.Join(data, "auth.json"), `{"loggedIn":true,"authMethod":"console","apiProvider":"firstParty"}`)
	if err := os.Remove(filepath.Join(data, "argv")); err != nil {
		t.Fatal(err)
	}
	res, err := a.Run(context.Background(), llm.Request{})
	if !errors.Is(err, ErrAPIBilling) || res.Billing == llm.BillingPlan {
		t.Fatalf("second call: %+v %v", res, err)
	}
	if _, serr := os.Stat(filepath.Join(data, "argv")); serr == nil {
		t.Error("the second model call must not run")
	}
	if n := strings.Count(read(t, filepath.Join(data, "calls")), "auth status"); n != 2 {
		t.Errorf("auth status ran %d times, want 2", n)
	}
}

func TestLaterAllowedRateLimitEventDoesNotOverwriteTheRejectedWindow(t *testing.T) {
	reset := time.Now().Add(time.Hour).Unix()
	out := initPlan +
		`{"type":"rate_limit_event","rate_limit_info":{"status":"allowed_warning","utilization":0.5}}` + "\n" +
		`{"type":"rate_limit_event","rate_limit_info":{"status":"rejected","resetsAt":` + strconv.FormatInt(reset, 10) + `,"utilization":1}}` + "\n" +
		`{"type":"rate_limit_event","rate_limit_info":{"status":"allowed","resetsAt":5,"utilization":0.1}}` + "\n" +
		`{"type":"result","subtype":"success","is_error":true,"result":"You've hit your session limit"}` + "\n"
	ev := parse([]byte(out))
	if !ev.limited || ev.resetsAt != reset || ev.quota == nil || !ev.quota.Reached || ev.quota.Status != "rejected" {
		t.Fatalf("events = %+v quota %+v", ev, ev.quota)
	}
	bin, data := fakeClaude(t, planAuth)
	write(t, filepath.Join(data, "run.out"), out)
	write(t, filepath.Join(data, "run.code"), "1")
	a := New(bin, "m", "", env(nil))
	if _, err := a.Run(context.Background(), llm.Request{}); !errors.Is(err, llm.ErrQuota) {
		t.Fatal(err)
	}
	if q, err := a.Quota(context.Background()); err != nil || !q.Reached {
		t.Fatalf("the plan stays skipped until the rejected window resets: %+v %v", q, err)
	}
}

func TestUsageLimitIsAQuotaErrorAndIsRemembered(t *testing.T) {
	bin, data := fakeClaude(t, planAuth)
	reset := time.Now().Add(time.Hour).Unix()
	write(t, filepath.Join(data, "run.out"), initPlan+`{"type":"rate_limit_event","rate_limit_info":{"status":"rejected","resetsAt":`+
		strconv.FormatInt(reset, 10)+`}}`+"\n"+`{"type":"result","subtype":"success","is_error":true,"result":"You've hit your session limit · resets 3:45pm"}`+"\n")
	write(t, filepath.Join(data, "run.code"), "1")
	a := New(bin, "m", "", env(nil))
	if _, err := a.Quota(context.Background()); !errors.Is(err, llm.ErrQuotaUnknown) {
		t.Fatalf("before any call the quota is unknown: %v", err)
	}
	res, err := a.Run(context.Background(), llm.Request{})
	if !errors.Is(err, llm.ErrQuota) || llm.Retryable(err) || res.Quota == nil || !res.Quota.Reached {
		t.Fatalf("res = %+v err = %v", res, err)
	}
	q, err := a.Quota(context.Background())
	if err != nil || !q.Reached {
		t.Fatalf("a limit seen earlier blocks the plan until it resets: %+v %v", q, err)
	}
	a.now = func() time.Time { return time.Unix(reset+1, 0) }
	if _, err := a.Quota(context.Background()); !errors.Is(err, llm.ErrQuotaUnknown) {
		t.Fatalf("after the reset the quota is unknown again: %v", err)
	}
}

func TestErrorResultWithoutLimitIsNotAQuotaError(t *testing.T) {
	bin, data := fakeClaude(t, planAuth)
	write(t, filepath.Join(data, "run.out"), initPlan+`{"type":"result","subtype":"success","is_error":true,"result":"model not found"}`+"\n")
	write(t, filepath.Join(data, "run.code"), "1")
	if _, err := New(bin, "m", "", env(nil)).Run(context.Background(), llm.Request{}); err == nil || errors.Is(err, llm.ErrQuota) {
		t.Fatalf("err = %v", err)
	}
}

func TestRunRefusesAgencyTools(t *testing.T) {
	bin, _ := fakeClaude(t, planAuth)
	if _, err := New(bin, "m", "", env(nil)).Run(context.Background(), llm.Request{Tools: []llm.ToolDef{{Name: "t"}}}); err == nil {
		t.Fatal("tools must be refused")
	}
}

func TestErrorTextIsRedacted(t *testing.T) {
	bin, data := fakeClaude(t, planAuth)
	write(t, filepath.Join(data, "run.out"), initPlan+`{"type":"result","subtype":"success","is_error":true,"result":"failed: ANTHROPIC_API_KEY=sk-ant-abcdef123456 Bearer abcdef123456789"}`+"\n")
	write(t, filepath.Join(data, "run.code"), "1")
	_, err := New(bin, "m", "", env(nil)).Run(context.Background(), llm.Request{})
	if err == nil || strings.Contains(err.Error(), "abcdef") {
		t.Fatalf("err = %v", err)
	}
}

func TestAuthStatusMustSucceedInTimeNotJustPrintSubscriptionJSON(t *testing.T) {
	for name, setup := range map[string]func(string){
		"nonzero exit": func(d string) { write(t, filepath.Join(d, "auth.code"), "1") },
		"timeout":      func(d string) { write(t, filepath.Join(d, "auth.sleep"), "") },
	} {
		t.Run(name, func(t *testing.T) {
			bin, data := fakeClaude(t, planAuth) // Valid subscription JSON.
			write(t, filepath.Join(data, "run.out"), initPlan+resultOK)
			setup(data)
			a := New(bin, "m", "", env(nil))
			a.authTimeout = 200 * time.Millisecond
			if _, err := a.Run(context.Background(), llm.Request{}); !errors.Is(err, ErrAPIBilling) {
				t.Fatalf("err = %v", err)
			}
			if _, serr := os.Stat(filepath.Join(data, "argv")); serr == nil {
				t.Error("the model call must not run")
			}
		})
	}
}

func TestLimitBeforeAnyInitStillSwitchesButIsNotAPlanCall(t *testing.T) {
	bin, data := fakeClaude(t, planAuth)
	reset := time.Now().Add(time.Hour).Unix()
	write(t, filepath.Join(data, "run.out"), `{"type":"rate_limit_event","rate_limit_info":{"status":"rejected","resetsAt":`+strconv.FormatInt(reset, 10)+`}}`+"\n")
	write(t, filepath.Join(data, "run.code"), "1")
	a := New(bin, "m", "", env(nil))
	res, err := a.Run(context.Background(), llm.Request{})
	if !errors.Is(err, llm.ErrQuota) || errors.Is(err, ErrAPIBilling) || res.Billing == llm.BillingPlan {
		t.Fatalf("res = %+v err = %v", res, err)
	}
	if q, qerr := a.Quota(context.Background()); qerr != nil || !q.Reached {
		t.Errorf("the limit is remembered: %+v %v", q, qerr)
	}
}

// A result that shows API billing or a tool-policy violation is terminal even
// when it also reports a limit: it must never be moved to a paid fallback.
func TestBillingAndPolicyViolationsAreTerminalEvenWithALimit(t *testing.T) {
	limit := `{"type":"result","subtype":"success","is_error":true,"result":"You've hit your weekly limit"}` + "\n"
	rejected := `{"type":"rate_limit_event","rate_limit_info":{"status":"rejected","resetsAt":99999999999}}` + "\n"
	for name, tc := range map[string]struct {
		run  string
		want error
	}{
		"api key":          {strings.Replace(initPlan, `"oauth"`, `"ANTHROPIC_API_KEY"`, 1) + limit, ErrAPIBilling},
		"none":             {strings.Replace(initPlan, `"oauth"`, `"none"`, 1) + rejected + limit, ErrAPIBilling},
		"unexpected tools": {strings.Replace(initPlan, `"Glob"`, `"Glob","Bash"`, 1) + rejected + limit, ErrToolPolicy},
	} {
		t.Run(name, func(t *testing.T) {
			bin, data := fakeClaude(t, planAuth)
			write(t, filepath.Join(data, "run.out"), tc.run)
			write(t, filepath.Join(data, "run.code"), "1")
			a := New(bin, "m", "", env(nil))
			res, err := a.Run(context.Background(), llm.Request{})
			if !errors.Is(err, tc.want) || !errors.Is(err, llm.ErrRefused) || errors.Is(err, llm.ErrQuota) || res.Billing == llm.BillingPlan {
				t.Fatalf("res = %+v err = %v", res, err)
			}
			if _, qerr := a.Quota(context.Background()); !errors.Is(qerr, llm.ErrQuotaUnknown) {
				t.Errorf("a refused call must not mark the plan exhausted: %v", qerr)
			}
		})
	}
}
