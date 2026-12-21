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

// initPlan is a subscription session as observed on a real call (Claude Code
// 2.1.353, Pro plan): apiKeySource "none", the read-only tools, and a
// rate-limit event that says no extra usage was used.
const initPlan = `{"type":"system","subtype":"init","apiKeySource":"none","model":"served-model","tools":["Glob","Grep","Read"],"permissionMode":"dontAsk"}
` + allowedEvent

// allowedEvent is the shape of a real rate_limit_event; resets are far in the future.
const allowedEvent = `{"type":"rate_limit_event","rate_limit_info":{"status":"allowed","resetsAt":99999999999,"rateLimitType":"five_hour",` +
	`"overageStatus":"rejected","overageDisabledReason":"org_level_disabled_until","isUsingOverage":false,` +
	`"unifiedWindows":{"five_hour":{"utilization":0.25,"resetsAt":99999999999,"status":"allowed"},` +
	`"seven_day":{"utilization":0.38,"resetsAt":99999999999,"status":"allowed"}},"usageScopes":{"others":{}}}}
`

// rejectedEvent reports the five-hour window rejected until reset, with no extra usage.
func rejectedEvent(reset int64) string {
	r := strconv.FormatInt(reset, 10)
	return `{"type":"rate_limit_event","rate_limit_info":{"status":"rejected","resetsAt":` + r + `,"overageStatus":"rejected","isUsingOverage":false,` +
		`"unifiedWindows":{"five_hour":{"utilization":1.0,"resetsAt":` + r + `,"status":"rejected"}}}}` + "\n"
}

// initOnly is initPlan without its rate-limit event.
var initOnly = strings.TrimSuffix(initPlan, allowedEvent)

const resultOK = `{"type":"result","subtype":"success","is_error":false,"result":"hello","total_cost_usd":0.5,"usage":{"input_tokens":10,"output_tokens":20,"cache_read_input_tokens":30,"cache_creation_input_tokens":4}}
`

func TestRunReturnsTextUsageAndPlanBilling(t *testing.T) {
	bin, data := fakeClaude(t, planAuth)
	write(t, filepath.Join(data, "run.out"), initPlan+resultOK)
	a := New(bin, "some-model", "", env(map[string]string{"PATH": "/usr/bin", "HOME": "/home/x"}))
	res, err := a.Run(context.Background(), llm.Request{Instructions: "INSTR", Prompt: "PROMPT"})
	if err != nil {
		t.Fatal(err)
	}
	u := res.Usage
	if res.Text != "hello" || res.Billing != llm.BillingPlan || (u.InputTokens == nil || *u.InputTokens != 44) || (u.OutputTokens == nil || *u.OutputTokens != 20) || *u.CacheReadTokens != 30 ||
		u.ReportedCost != nil || u.NotionalCost == nil || *u.NotionalCost != 0.5 {
		t.Fatalf("res = %+v", res)
	}
	if _, ok := u.TrustedCost(); ok {
		t.Error("a plan call has no trusted dollar cost")
	}
	q := res.Quota
	if res.Served.Model != "served-model" || q == nil || q.Status != "allowed" || q.OverageStatus != "rejected" || q.Reached ||
		len(q.Windows) != 2 || q.Windows[0].Name != "five_hour" || q.Windows[0].UsedPercent != 25 || q.Windows[1].Name != "seven_day" || q.Windows[1].UsedPercent != 38 {
		t.Fatalf("served/quota = %+v %+v", res.Served, q)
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
		"api key":      strings.Replace(initPlan, `"none"`, `"ANTHROPIC_API_KEY"`, 1) + resultOK,
		"oauth":        strings.Replace(initPlan, `"none"`, `"oauth"`, 1) + resultOK,
		"helper":       strings.Replace(initPlan, `"none"`, `"apiKeyHelper"`, 1) + resultOK,
		"unknown":      strings.Replace(initPlan, `"none"`, `"something-new"`, 1) + resultOK,
		"empty":        strings.Replace(initPlan, `"none"`, `""`, 1) + resultOK,
		"absent field": `{"type":"system","subtype":"init","model":"m","tools":["Read"]}` + "\n" + allowedEvent + resultOK,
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
		rejectedEvent(reset) +
		`{"type":"rate_limit_event","rate_limit_info":{"status":"allowed","resetsAt":5,"isUsingOverage":false,"unifiedWindows":{"seven_day":{"utilization":0.1,"resetsAt":5,"status":"allowed"}}}}` + "\n" +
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
	write(t, filepath.Join(data, "run.out"), initOnly+rejectedEvent(reset)+`{"type":"result","subtype":"success","is_error":true,"result":"You've hit your session limit · resets 3:45pm"}`+"\n")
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
	write(t, filepath.Join(data, "run.out"), rejectedEvent(reset))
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
	rejected := rejectedEvent(99999999999)
	for name, tc := range map[string]struct {
		run  string
		want error
	}{
		"api key":          {strings.Replace(initOnly, `"none"`, `"ANTHROPIC_API_KEY"`, 1) + limit, ErrAPIBilling},
		"oauth":            {strings.Replace(initOnly, `"none"`, `"oauth"`, 1) + rejected + limit, ErrAPIBilling},
		"unexpected tools": {strings.Replace(initOnly, `"Glob"`, `"Glob","Bash"`, 1) + rejected + limit, ErrToolPolicy},
		"extra usage":      {initOnly + strings.Replace(rejected, `"isUsingOverage":false`, `"isUsingOverage":true`, 1) + limit, ErrExtraUsage},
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

// Extra usage is billed beyond the plan: a call whose rate-limit event says it
// used extra usage, or that reports no event at all, is refused and never
// counted as a plan call. One event that says true decides, whatever others say.
func TestRefusesExtraUsageOrNoOverageEvidence(t *testing.T) {
	overage := strings.Replace(allowedEvent, `"isUsingOverage":false`, `"isUsingOverage":true`, 1)
	for name, run := range map[string]string{
		"using overage":        initOnly + overage + resultOK,
		"overage after false":  initPlan + overage + resultOK,
		"overage before false": initOnly + overage + allowedEvent + resultOK,
		"no event":             initOnly + resultOK,
		"event without field":  initOnly + strings.Replace(allowedEvent, `"isUsingOverage":false,`, "", 1) + resultOK,
	} {
		t.Run(name, func(t *testing.T) {
			bin, data := fakeClaude(t, planAuth)
			write(t, filepath.Join(data, "run.out"), run)
			a := New(bin, "m", "", env(nil))
			res, err := a.Run(context.Background(), llm.Request{})
			if !errors.Is(err, ErrExtraUsage) || !errors.Is(err, llm.ErrRefused) || res.Billing == llm.BillingPlan || res.Text != "" {
				t.Fatalf("res = %+v err = %v", res, err)
			}
			if _, qerr := a.Quota(context.Background()); !errors.Is(qerr, llm.ErrQuotaUnknown) {
				t.Errorf("a refused call's windows must not be kept: %v", qerr)
			}
		})
	}
}

// The windows a plan call reports are the quota for the next call, so the
// switch threshold applies from the second call on; windows that have reset
// are dropped.
func TestLastCallsWindowsAreTheNextCallsQuota(t *testing.T) {
	bin, data := fakeClaude(t, planAuth)
	reset := time.Now().Add(time.Hour).Unix()
	r := strconv.FormatInt(reset, 10)
	write(t, filepath.Join(data, "run.out"), initOnly+`{"type":"rate_limit_event","rate_limit_info":{"status":"allowed_warning","resetsAt":`+r+
		`,"overageStatus":"rejected","isUsingOverage":false,"unifiedWindows":{"five_hour":{"utilization":0.93,"resetsAt":`+r+
		`,"status":"allowed_warning"},"seven_day":{"utilization":0.5,"resetsAt":`+strconv.FormatInt(reset+3600, 10)+`,"status":"allowed"}}}}`+"\n"+resultOK)
	a := New(bin, "m", "", env(nil))
	if _, err := a.Quota(context.Background()); !errors.Is(err, llm.ErrQuotaUnknown) {
		t.Fatalf("before any call: %v", err)
	}
	if res, err := a.Run(context.Background(), llm.Request{}); err != nil || res.Billing != llm.BillingPlan {
		t.Fatalf("res = %+v err = %v", res, err)
	}
	q, err := a.Quota(context.Background())
	if err != nil || q.Reached || len(q.Windows) != 2 || q.Windows[0].UsedPercent != 93 {
		t.Fatalf("q = %+v err = %v", q, err)
	}
	if why, over := q.Over(90); !over || !strings.Contains(why, "five_hour") {
		t.Errorf("93%% of the five-hour window is over 90%%: %q %v", why, over)
	}
	a.now = func() time.Time { return time.Unix(reset+1, 0) }
	if q, err = a.Quota(context.Background()); err != nil || len(q.Windows) != 1 || q.Windows[0].Name != "seven_day" {
		t.Fatalf("the reset five-hour window is dropped: %+v %v", q, err)
	}
	a.now = func() time.Time { return time.Unix(reset+3601, 0) }
	if _, err = a.Quota(context.Background()); !errors.Is(err, llm.ErrQuotaUnknown) {
		t.Fatalf("all windows reset: %v", err)
	}
}

// A negative input_tokens stays negative, for the runtime to reject, rather
// than being masked by the cache counts added to it.
func TestNegativeInputIsNotMaskedByCache(t *testing.T) {
	ev := parse([]byte(strings.Replace(resultOK, `"input_tokens":10`, `"input_tokens":-100`, 1)))
	if u := ev.usage; u.InputTokens == nil || *u.InputTokens != -100 || *u.CacheReadTokens != 30 {
		t.Fatalf("usage = %+v", u)
	}
}
