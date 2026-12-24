//go:build unix

package claudecode

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"testing/iotest"
	"time"
	"unicode/utf16"

	"github.com/rustyeddy/agency/internal/llm"
	"github.com/rustyeddy/agency/internal/proc"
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

// tokenPlanAuth is planAuth as reported for a setup token (Claude Code 2.1.357).
const tokenPlanAuth = `{"loggedIn":true,"authMethod":"oauth_token","apiProvider":"firstParty"}`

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

// A call cut short before the CLI reported its evidence is a timeout or a
// cancellation, not a billing refusal, and is not plan-billed. Evidence against
// plan billing still decides it.
func TestCutShortCalls(t *testing.T) {
	apiKey := strings.Replace(initOnly, `"none"`, `"ANTHROPIC_API_KEY"`, 1)
	extraTool := strings.Replace(initOnly, `"Glob"`, `"Glob","Bash"`, 1)
	overage := strings.Replace(allowedEvent, `"isUsingOverage":false`, `"isUsingOverage":true`, 1)
	for name, tc := range map[string]struct {
		printed string
		want    error
	}{
		"nothing printed":        {"", proc.ErrTimeout},
		"init, no rate limit":    {initOnly, proc.ErrTimeout},
		"rate limit, no init":    {allowedEvent, proc.ErrTimeout},
		"confirmed, no result":   {initPlan, proc.ErrTimeout},
		"api key":                {apiKey, ErrAPIBilling},
		"tool outside the set":   {extraTool, ErrToolPolicy},
		"extra usage":            {initOnly + overage, ErrExtraUsage},
		"cancelled":              {"", context.Canceled},
		"cancelled with api key": {apiKey, ErrAPIBilling},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			out, printed := filepath.Join(dir, "out"), filepath.Join(dir, "printed")
			write(t, out, tc.printed)
			bin, _ := fakeClaude(t, planAuth)
			a := New(bin, "m", "", env(map[string]string{"PATH": "/usr/bin:/bin"}))
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if strings.HasPrefix(name, "cancelled") {
				go func() { // Cancel once the output is written.
					for ctx.Err() == nil {
						if _, err := os.Stat(printed); err == nil {
							cancel()
						}
						time.Sleep(10 * time.Millisecond)
					}
				}()
				a.Timeout = 20 * time.Second
			} else {
				a.Timeout = time.Second
			}
			launch := func(_ string, args, e []string) (Command, error) {
				if args[0] == "-p" {
					return Command{Path: "/bin/sh", Args: []string{"-c", "cat '" + out + "'; : > '" + printed + "'; exec sleep 30"}, Env: e}, nil
				}
				return Command{Path: bin, Args: args, Env: e}, nil
			}
			res, err := a.RunIn(ctx, dir, llm.Request{}, WithLaunch(launch))
			if !errors.Is(err, tc.want) || res.Billing != "" || res.Text != "" {
				t.Fatalf("res = %+v err = %v, want %v", res, err, tc.want)
			}
			if refused := errors.Is(tc.want, llm.ErrRefused); errors.Is(err, llm.ErrRefused) != refused {
				t.Errorf("refused = %v: %v", !refused, err)
			}
		})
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

func TestConfiguredToolsAndPermissionMode(t *testing.T) {
	bin, data := fakeClaude(t, planAuth)
	edits := strings.Replace(initPlan, `"Glob"`, `"Glob","Edit","Write"`, 1)
	write(t, filepath.Join(data, "run.out"), edits+resultOK)
	a := New(bin, "m", "", env(nil))
	a.Tools, a.PermissionMode = []string{"Read", "Edit", "Write", "Grep", "Glob"}, "acceptEdits"
	if _, err := a.Run(context.Background(), llm.Request{}); err != nil {
		t.Fatal(err)
	}
	argv := read(t, filepath.Join(data, "argv"))
	for _, want := range []string{"--tools=Read,Edit,Write,Grep,Glob", "--allowedTools=Read,Edit,Write,Grep,Glob", "--permission-mode acceptEdits"} {
		if !strings.Contains(argv, want) {
			t.Errorf("argv %q lacks %q", argv, want)
		}
	}
	// The same session is outside the default set, and Bash outside this one.
	if _, err := New(bin, "m", "", env(nil)).Run(context.Background(), llm.Request{}); !errors.Is(err, ErrToolPolicy) {
		t.Errorf("default set: err = %v", err)
	}
	write(t, filepath.Join(data, "run.out"), strings.Replace(edits, `"Glob"`, `"Glob","Bash"`, 1)+resultOK)
	if _, err := a.Run(context.Background(), llm.Request{}); !errors.Is(err, ErrToolPolicy) || strings.Contains(err.Error(), "read-only") {
		t.Errorf("err = %v", err)
	}
}

func TestDisallowedConfigurationNeverStartsTheCLI(t *testing.T) {
	for name, set := range map[string]func(*Agent){
		"bash":   func(a *Agent) { a.Tools = []string{"Read", "Bash"} },
		"web":    func(a *Agent) { a.Tools = []string{"WebFetch"} },
		"mcp":    func(a *Agent) { a.Tools = []string{"mcp__x__y"} },
		"joined": func(a *Agent) { a.Tools = []string{"Read,Bash"} },
		"bypass": func(a *Agent) { a.PermissionMode = "bypassPermissions" },
	} {
		t.Run(name, func(t *testing.T) {
			bin, data := fakeClaude(t, planAuth)
			a := New(bin, "m", "", env(nil))
			set(a)
			if _, err := a.Run(context.Background(), llm.Request{}); !errors.Is(err, ErrToolPolicy) {
				t.Fatalf("err = %v", err)
			}
			if _, err := os.Stat(filepath.Join(data, "calls")); err == nil {
				t.Error("the CLI ran")
			}
		})
	}
}

func TestRunInUsesAndKeepsTheDirectory(t *testing.T) {
	bin, data := fakeClaude(t, planAuth)
	write(t, filepath.Join(data, "run.out"), initPlan+resultOK)
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	a := New(bin, "m", t.TempDir(), env(map[string]string{"PATH": "/usr/bin:/bin"}))
	if _, err := a.RunIn(context.Background(), dir, llm.Request{}); err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(read(t, filepath.Join(data, "pwd"))); got != dir {
		t.Errorf("pwd = %q, want %q", got, dir)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Errorf("dir was removed: %v", err)
	}
	if _, err := a.RunIn(context.Background(), "", llm.Request{}); err == nil {
		t.Error("an empty dir must be refused")
	}
}

// WithLaunch applies to its call alone and leaves the Agent's Launch.
func TestWithLaunchIsPerCall(t *testing.T) {
	bin, data := fakeClaude(t, planAuth)
	write(t, filepath.Join(data, "run.out"), initPlan+resultOK)
	a := New("/opt/claude", "m", "", env(map[string]string{"PATH": "/usr/bin:/bin"}))
	a.Launch = func(string, []string, []string) (Command, error) { return Command{}, os.ErrPermission }
	launch := func(_ string, args, e []string) (Command, error) { return Command{Path: bin, Args: args, Env: e}, nil }
	dir := t.TempDir()
	if res, err := a.RunIn(context.Background(), dir, llm.Request{}, WithLaunch(launch)); err != nil || res.Text != "hello" {
		t.Fatalf("res = %+v err = %v", res, err)
	}
	if _, err := a.RunIn(context.Background(), dir, llm.Request{}); !errors.Is(err, os.ErrPermission) {
		t.Errorf("err = %v", err)
	}
}

func TestLaunchWrapsAuthStatusAndTheCall(t *testing.T) {
	bin, data := fakeClaude(t, planAuth)
	write(t, filepath.Join(data, "run.out"), initPlan+resultOK)
	dir := t.TempDir()
	var launched []string
	a := New("/opt/claude", "m", "", env(map[string]string{"PATH": "/usr/bin:/bin"}))
	a.Launch = func(d string, args, e []string) (Command, error) {
		if d != dir {
			t.Errorf("dir = %q", d)
		}
		launched = append(launched, args[0])
		return Command{Path: bin, Args: args, Env: e, Abort: func(context.Context) error {
			t.Error("a process that ended by itself was aborted")
			return nil
		}}, nil
	}
	if res, err := a.RunIn(context.Background(), dir, llm.Request{}); err != nil || res.Text != "hello" {
		t.Fatalf("res = %+v err = %v", res, err)
	}
	if strings.Join(launched, " ") != "auth -p" {
		t.Errorf("launched %q", launched)
	}
	a.Launch = func(string, []string, []string) (Command, error) { return Command{}, os.ErrPermission }
	if _, err := a.RunIn(context.Background(), dir, llm.Request{}); !errors.Is(err, os.ErrPermission) {
		t.Errorf("err = %v", err)
	}
}

// A killed `auth status` or call is aborted, and a failed abort is reported.
func TestLaunchAbortsWhatDidNotEnd(t *testing.T) {
	for _, stuck := range []string{"auth", "-p"} {
		t.Run(stuck, func(t *testing.T) {
			bin, data := fakeClaude(t, planAuth)
			write(t, filepath.Join(data, "run.out"), initPlan+resultOK)
			boom, aborted := errors.New("abort failed"), 0
			a := New(bin, "m", "", env(map[string]string{"PATH": "/usr/bin:/bin"}))
			a.authTimeout, a.Timeout = 2*time.Second, 2*time.Second
			a.Launch = func(_ string, args, e []string) (Command, error) {
				c := Command{Path: bin, Args: args, Env: e, Abort: func(context.Context) error { aborted++; return boom }}
				if args[0] == stuck {
					c.Path, c.Args = "/bin/sh", []string{"-c", "exec sleep 30"}
				}
				return c, nil
			}
			if _, err := a.Run(context.Background(), llm.Request{}); !errors.Is(err, boom) || aborted != 1 {
				t.Fatalf("aborted %d, err = %v", aborted, err)
			}
		})
	}
}

// Token mode passes the token in the environment only, and relaxes no check.
func TestTokenEnv(t *testing.T) {
	const value = "very-secret-token-value"
	vars := map[string]string{"PATH": "/usr/bin:/bin", "MY_TOKEN": value}
	bin, data := fakeClaude(t, tokenPlanAuth)
	write(t, filepath.Join(data, "run.out"), initPlan+strings.Replace(resultOK, "hello", value, 1))
	a := New(bin, "m", "", env(vars))
	a.TokenEnv = "MY_TOKEN"
	res, err := a.Run(context.Background(), llm.Request{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(read(t, filepath.Join(data, "env")), "CLAUDE_CODE_OAUTH_TOKEN="+value+"\n") {
		t.Error("the CLI did not receive the token")
	}
	if strings.Contains(read(t, filepath.Join(data, "calls")), value) || strings.Contains(res.Text, value) {
		t.Errorf("token in argv or output: %q", res.Text)
	}

	// Echoed by the CLI in an error, on stdout or stderr.
	write(t, filepath.Join(data, "run.out"), initPlan+`{"type":"result","subtype":"success","is_error":true,"result":"bad `+value+`"}`+"\n")
	a.Strict = true
	if _, err := a.Run(context.Background(), llm.Request{}); err == nil || strings.Contains(err.Error(), value) {
		t.Errorf("err = %v", err)
	}

	// Another auth method is refused, and is redacted where it is quoted.
	write(t, filepath.Join(data, "auth.json"), `{"loggedIn":true,"authMethod":"`+value+`","apiProvider":"firstParty"}`)
	if _, err := a.Run(context.Background(), llm.Request{}); !errors.Is(err, ErrAPIBilling) || strings.Contains(err.Error(), value) {
		t.Errorf("err = %v", err)
	}

	for name, want := range map[string]string{"NOT_SET": "named by TokenEnv is empty or not set", value: "not an environment variable name"} {
		bin, data := fakeClaude(t, planAuth)
		a := New(bin, "m", "", env(vars))
		a.TokenEnv = name
		if _, err := a.Run(context.Background(), llm.Request{}); err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), value) {
			t.Errorf("err = %v", err)
		}
		if _, err := os.Stat(filepath.Join(data, "calls")); err == nil {
			t.Error("the CLI ran")
		}
	}
}

// Unknown cost is nil, not zero, and does not depend on token counts.
func TestCostKnownAndUnknown(t *testing.T) {
	zero, some := 0.0, 0.25
	for field, want := range map[string]*float64{
		``: nil, `,"total_cost_usd":null`: nil, `,"total_cost_usd":"1.5"`: nil, `,"total_cost_usd":1e999`: nil,
		`,"total_cost_usd":-1`: nil, `,"total_cost_usd":0`: &zero, `,"total_cost_usd":0.25`: &some,
	} {
		ev := parse([]byte(`{"type":"result","subtype":"success","is_error":false,"result":"x"` + field + "}\n"))
		got := ev.usage.NotionalCost
		if !ev.resultSeen || (got == nil) != (want == nil) || want != nil && *got != *want {
			t.Errorf("%q: cost = %v, seen %v", field, got, ev.resultSeen)
		}
	}
}

func TestStrictResultCheck(t *testing.T) {
	const ok = `"type":"result","subtype":"success","is_error":false`
	const unverified = "could not be fully verified"
	for name, tc := range map[string]struct{ run, want string }{
		"two results":             {resultOK + resultOK, "2 result events"},
		"error then success":      {`{"type":"result","subtype":"error_max_turns","is_error":true}` + "\n" + resultOK, "2 result events"},
		"is_error result":         {`{"type":"result","subtype":"success","is_error":true,"result":"gave up"}`, "gave up"},
		"error subtype":           {`{"type":"result","subtype":"error_max_turns","is_error":true}`, "error_max_turns"},
		"no result":               {"", "without a result"},
		"is_error absent":         {`{"type":"result","subtype":"success","result":"x"}`, "no is_error"},
		"is_error null":           {`{"type":"result","subtype":"success","is_error":null}`, "no is_error"},
		"is_error not a bool":     {`{"type":"result","subtype":"success","is_error":"no"}`, unverified},
		"result absent":           {`{` + ok + `}`, "no result string"},
		"result null":             {`{` + ok + `,"result":null}`, "no result string"},
		"result by other case":    {`{` + ok + `,"Result":"x"}`, "no result string"},
		"result empty":            {`{` + ok + `,"result":""}`, "no text"},
		"bad usage":               {`{` + ok + `,"result":"x","usage":{"input_tokens":"many"}}`, unverified},
		"subtype absent":          {`{"type":"result","is_error":false,"result":"x"}`, "no subtype"},
		"result not a string":     {`{` + ok + `,"result":7}`, unverified},
		"cut-off after success":   {resultOK + `{"type":"result","subtype":"succ`, unverified},
		"cut-off alone":           {`{"type": "result",`, unverified},
		"other case key":          {`{"Type":"result","subtype":"success","is_error":false,"result":"x"}`, "no type"},
		"cut-off, type not first": {resultOK + `{"subtype":"success","result":"x","type":`, unverified},
		"duplicate key":           {`{` + ok + `,"result":"a","result":"b"}`, unverified},
		"duplicate by case":       {`{` + ok + `,"result":"a","Result":"b"}`, unverified},
		"malformed error result":  {`{"type":"result","is_error":true,"result":"gave up"}`, "no subtype"},
		"other noise":             {"not json\n" + resultOK, unverified},
		"truncated":               {resultOK + strings.Repeat("x", outputLimit), "output was truncated"},
		"success":                 {resultOK, ""},
	} {
		t.Run(name, func(t *testing.T) {
			bin, data := fakeClaude(t, planAuth)
			write(t, filepath.Join(data, "run.out"), initPlan+tc.run)
			a := New(bin, "m", "", env(map[string]string{"PATH": "/usr/bin:/bin"}))
			a.Strict = true
			res, err := a.Run(context.Background(), llm.Request{})
			if tc.want == "" {
				if err != nil || res.Text != "hello" {
					t.Fatalf("res = %+v err = %v", res, err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.want) || res.Text != "" {
				t.Fatalf("res = %+v err = %v, want %q", res, err, tc.want)
			}
		})
	}
}

func TestStrictErrorsEndWithTheEndOfStderr(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "claude")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nhead -c 1000 /dev/zero | tr '\\0' x >&2; echo END >&2; exit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	a := New(bin, "m", "", env(map[string]string{"PATH": "/usr/bin:/bin"}))
	for _, strict := range []bool{false, true} {
		a.Strict = strict
		_, err := a.Run(context.Background(), llm.Request{})
		if !errors.Is(err, ErrAPIBilling) || strings.Contains(err.Error(), "END") != strict || strings.Contains(err.Error(), strings.Repeat("x", errExcerpt+1)) {
			t.Errorf("strict %v: err = %v", strict, err)
		}
	}
}

// A timeout after the plan reported its limit is a timeout, not a quota error,
// is not plan-billed, and the limit is still remembered.
func TestTimeoutAfterReportedLimit(t *testing.T) {
	out := filepath.Join(t.TempDir(), "out")
	write(t, out, initOnly+rejectedEvent(time.Now().Add(time.Hour).Unix()))
	bin, _ := fakeClaude(t, planAuth)
	a := New(bin, "m", "", env(map[string]string{"PATH": "/usr/bin:/bin"}))
	a.Timeout = time.Second
	res, err := a.RunIn(context.Background(), t.TempDir(), llm.Request{}, WithLaunch(func(_ string, args, e []string) (Command, error) {
		if args[0] == "-p" {
			return Command{Path: "/bin/sh", Args: []string{"-c", "cat '" + out + "'; exec sleep 30"}, Env: e}, nil
		}
		return Command{Path: bin, Args: args, Env: e}, nil
	}))
	if !errors.Is(err, proc.ErrTimeout) || errors.Is(err, llm.ErrQuota) || res.Billing != "" {
		t.Fatalf("res = %+v err = %v", res, err)
	}
	if q, qerr := a.Quota(context.Background()); qerr != nil || !q.Reached {
		t.Errorf("the limit is remembered: %+v %v", q, qerr)
	}
}

// secretToken starts with "s", which JSON can also write as \u0073.
const (
	secretToken  = "secret-token-value"
	escapedToken = `\u0073ecret-token-value`
)

func tokenAgent(t *testing.T, run string) (*Agent, string) {
	t.Helper()
	bin, data := fakeClaude(t, tokenPlanAuth)
	write(t, filepath.Join(data, "run.out"), run)
	a := New(bin, "m", "", env(map[string]string{"PATH": "/usr/bin:/bin", "MY_TOKEN": secretToken}))
	a.TokenEnv = "MY_TOKEN"
	return a, bin
}

func assertNoToken(t *testing.T, res llm.Response, err error) {
	t.Helper()
	all := res.Text + res.Served.Model
	if res.Quota != nil {
		all += fmt.Sprintf("%+v", *res.Quota)
	}
	if err != nil {
		all += err.Error()
	}
	if strings.Contains(all, secretToken) || !strings.Contains(all, redacted) && !strings.Contains(all, "withheld in token mode") {
		t.Errorf("not redacted: %s", all)
	}
}

func TestTokenIsRedactedAfterDecoding(t *testing.T) {
	init := strings.Replace(initPlan, "served-model", escapedToken, 1)
	rate := strings.Replace(init, `"overageStatus":"rejected"`, `"overageStatus":"`+escapedToken+`"`, 1)
	a, _ := tokenAgent(t, rate+`{"type":"result","subtype":"success","is_error":false,"result":"is `+escapedToken+`"}`+"\n")
	res, err := a.Run(context.Background(), llm.Request{})
	if err != nil || res.Text != "is "+redacted || res.Served.Model != redacted || res.Quota.OverageStatus != redacted {
		t.Fatalf("res = %+v err = %v", res, err)
	}
	q, qerr := a.Quota(context.Background())
	if qerr != nil || q.OverageStatus != redacted {
		t.Errorf("kept quota: %+v %v", q, qerr)
	}

	// In an error, including where cutting it short would leave part of it.
	for _, pad := range []int{0, errExcerpt - 5} {
		a, _ = tokenAgent(t, initPlan+`{"type":"result","subtype":"success","is_error":true,"result":"`+
			strings.Repeat("x", pad)+escapedToken+`"}`+"\n")
		_, err = a.Run(context.Background(), llm.Request{})
		if err == nil || strings.Contains(err.Error(), "secre") {
			t.Errorf("pad %d: err = %v", pad, err)
		}
	}
}

func TestTokenIsRedactedFromLaunchAbortAndStderr(t *testing.T) {
	leak := fmt.Errorf("leaked %s: %w", secretToken, os.ErrPermission)
	for _, stage := range []string{"auth", "-p"} {
		a, bin := tokenAgent(t, initPlan+resultOK)
		a.Launch = func(_ string, args, e []string) (Command, error) {
			if args[0] == stage {
				return Command{}, leak
			}
			return Command{Path: bin, Args: args, Env: e}, nil
		}
		res, err := a.Run(context.Background(), llm.Request{})
		assertNoToken(t, res, err)
		if !errors.Is(err, os.ErrPermission) || errors.Unwrap(err) != nil {
			t.Errorf("%s: err = %v", stage, err)
		}

		a, bin = tokenAgent(t, initPlan+resultOK)
		a.authTimeout, a.Timeout = 2*time.Second, 2*time.Second
		a.Launch = func(_ string, args, e []string) (Command, error) {
			c := Command{Path: bin, Args: args, Env: e, Abort: func(context.Context) error { return leak }}
			if args[0] == stage {
				c.Path, c.Args = "/bin/sh", []string{"-c", "exec sleep 30"}
			}
			return c, nil
		}
		res, err = a.Run(context.Background(), llm.Request{})
		assertNoToken(t, res, err)

		a, bin = tokenAgent(t, initPlan+resultOK)
		a.Strict = true
		a.Launch = func(_ string, args, e []string) (Command, error) {
			if args[0] == stage {
				return Command{Path: "/bin/sh", Args: []string{"-c", `echo "err $CLAUDE_CODE_OAUTH_TOKEN" >&2; exit 1`}, Env: e}, nil
			}
			return Command{Path: bin, Args: args, Env: e}, nil
		}
		res, err = a.Run(context.Background(), llm.Request{})
		assertNoToken(t, res, err)
		if err == nil || !strings.Contains(err.Error(), "withheld in token mode") {
			t.Errorf("%s: the error does not say stderr was withheld: %v", stage, err)
		}
	}
}

func TestStrictRequiresTheToolList(t *testing.T) {
	for name, field := range map[string]string{"absent": "", "empty": `"tools":[],`, "null": `"tools":null,`} {
		t.Run(name, func(t *testing.T) {
			bin, data := fakeClaude(t, planAuth)
			write(t, filepath.Join(data, "run.out"), `{"type":"system","subtype":"init",`+field+`"apiKeySource":"none"}`+"\n"+allowedEvent+resultOK)
			a := New(bin, "m", "", env(nil))
			if _, err := a.Run(context.Background(), llm.Request{}); err != nil {
				t.Errorf("default mode: %v", err)
			}
			a.Strict = true
			if res, err := a.Run(context.Background(), llm.Request{}); !errors.Is(err, ErrToolPolicy) || res.Billing != "" || res.Text != "" {
				t.Errorf("strict: res = %+v err = %v", res, err)
			}
		})
	}
}

func TestViolationsAreStickyAcrossTheStream(t *testing.T) {
	overage := strings.Replace(allowedEvent, `"isUsingOverage":false`, `"isUsingOverage":true`, 1)
	apiKey := strings.Replace(initOnly, `"none"`, `"ANTHROPIC_API_KEY"`, 1)
	noSource := strings.Replace(initOnly, `"apiKeySource":"none",`, "", 1)
	badTool := strings.Replace(initOnly, `"Glob"`, `"Glob","Bash"`, 1)
	noTools := strings.Replace(initOnly, `"tools":["Glob","Grep","Read"],`, "", 1)
	for name, c := range map[string]struct {
		events     string
		want       error // nil means the call succeeds.
		strictOnly bool
	}{
		"api key then clean init":       {apiKey + initOnly + allowedEvent, ErrAPIBilling, false},
		"clean init then api key":       {initOnly + apiKey + allowedEvent, ErrAPIBilling, false},
		"no key source then clean init": {noSource + initOnly + allowedEvent, ErrAPIBilling, false},
		"clean init then no key source": {initOnly + noSource + allowedEvent, ErrAPIBilling, false},
		"bad tool then clean init":      {badTool + initOnly + allowedEvent, ErrToolPolicy, false},
		"clean init then bad tool":      {initOnly + badTool + allowedEvent, ErrToolPolicy, false},
		"overage true then false":       {initOnly + overage + allowedEvent, ErrExtraUsage, false},
		"overage false then true":       {initOnly + allowedEvent + overage, ErrExtraUsage, false},
		"no tool list then clean init":  {noTools + initOnly + allowedEvent, ErrToolPolicy, true},
		"clean init then no tool list":  {initOnly + noTools + allowedEvent, ErrToolPolicy, true},
		"two clean inits":               {initOnly + initOnly + allowedEvent, nil, false},
	} {
		for _, strict := range []bool{false, true} {
			t.Run(name+"/strict="+strconv.FormatBool(strict), func(t *testing.T) {
				bin, data := fakeClaude(t, planAuth)
				write(t, filepath.Join(data, "run.out"), c.events+resultOK)
				a := New(bin, "m", "", env(nil))
				a.Strict = strict
				res, err := a.Run(context.Background(), llm.Request{})
				if c.want == nil || c.strictOnly && !strict {
					if err != nil || res.Billing != llm.BillingPlan || res.Text != "hello" {
						t.Errorf("res = %+v err = %v", res, err)
					}
					return
				}
				if !errors.Is(err, c.want) || res.Billing != "" || res.Text != "" {
					t.Errorf("res = %+v err = %v, want %v", res, err, c.want)
				}
			})
		}
	}
}

func TestLaterFinishingLimitDoesNotShortenTheBlock(t *testing.T) {
	a := New("claude", "m", "", env(nil))
	now := time.Now()
	block := func(reset time.Time) {
		a.block(events{resetsAt: reset.Unix(), quota: &llm.Quota{Reached: true}})
	}
	block(now.Add(2 * time.Hour))
	block(now.Add(time.Hour)) // An older call, finishing after.
	a.now = func() time.Time { return now.Add(90 * time.Minute) }
	if q, err := a.Quota(context.Background()); err != nil || !q.Reached {
		t.Errorf("the block was shortened: %+v %v", q, err)
	}
	a.remember(&llm.Quota{Windows: []llm.QuotaWindow{{Name: "five_hour"}}})
	if q, err := a.Quota(context.Background()); err != nil || !q.Reached {
		t.Errorf("a successful call cleared the block: %+v %v", q, err)
	}
}

func TestDeprecatedToolsAlias(t *testing.T) {
	if len(Tools) == 0 || &Tools[0] != &DefaultTools[0] {
		t.Errorf("Tools = %v", Tools)
	}
}

// Output that cannot be verified as a whole never confirms plan billing, in
// either mode, is never moved to a fallback, and still has its limit remembered.
func TestUnverifiableStreamsAreRefused(t *testing.T) {
	apiKeyTwice := strings.Replace(initOnly, `"apiKeySource":"none"`, `"apiKeySource":"ANTHROPIC_API_KEY","apiKeySource":"none"`, 1)
	byCase := strings.Replace(initOnly, `"apiKeySource":"none"`, `"apiKeySource":"ANTHROPIC_API_KEY","APIKEYSOURCE":"none"`, 1)
	overageTwice := strings.Replace(allowedEvent, `"isUsingOverage":false`, `"isUsingOverage":true,"isUsingOverage":false`, 1)
	toolsTwice := strings.Replace(initOnly, `"tools":`, `"tools":["Bash"],"tools":`, 1)
	broken := `{"type":"system","subtype":"init","apiKeySource":"ANTHROPIC_API_KEY",` + "\n"
	for name, events := range map[string]string{
		"apiKeySource twice":         apiKeyTwice + allowedEvent,
		"apiKeySource twice by case": byCase + allowedEvent,
		"nested isUsingOverage":      initOnly + overageTwice,
		"tools twice":                toolsTwice + allowedEvent,
		"key twice in an array":      initPlan + `{"type":"assistant","message":{"content":[{"a":1,"a":2}]}}` + "\n",
		"broken init then clean":     broken + initPlan,
		"broken unrelated line":      "not json\n" + initPlan, // Ignored by earlier versions.
		"two objects on a line":      "{} {}\n" + initPlan,
		"not an object":              "[]\n" + initPlan,
		"init of the wrong shape":    strings.Replace(initOnly, `["Glob","Grep","Read"]`, `"Glob,Grep,Read"`, 1) + initPlan,
		"rate limit of wrong shape":  initPlan + strings.Replace(allowedEvent, `"isUsingOverage":false`, `"isUsingOverage":"false"`, 1),
		"type not a string":          `{"type":1}` + "\n" + initPlan,
		"over-long line":             initPlan + `{"a":"` + strings.Repeat("x", outputLimit) + `"}` + "\n",
		"truncated":                  initPlan + resultOK + strings.Repeat("\n", outputLimit),
	} {
		for _, strict := range []bool{false, true} {
			for _, end := range []string{resultOK, `{"type":"result","subtype":"success","is_error":true,"result":"Claude usage limit reached"}` + "\n"} {
				t.Run(fmt.Sprintf("%s/strict=%v/limit=%v", name, strict, end != resultOK), func(t *testing.T) {
					bin, data := fakeClaude(t, planAuth)
					limit := ""
					if end != resultOK {
						limit = rejectedEvent(99999999999)
					}
					// The limit comes first, so that no case loses it.
					write(t, filepath.Join(data, "run.out"), limit+events+end)
					a := New(bin, "m", "", env(map[string]string{"PATH": "/usr/bin:/bin"}))
					a.Strict = strict
					res, err := a.Run(context.Background(), llm.Request{})
					if !errors.Is(err, ErrAPIBilling) || !errors.Is(err, llm.ErrRefused) || errors.Is(err, llm.ErrQuota) ||
						!strings.Contains(err.Error(), "stream could not be fully verified") || res.Billing != "" || res.Text != "" {
						t.Fatalf("res = %+v err = %v", res, err)
					}
					if q, qerr := a.Quota(context.Background()); limit != "" && (qerr != nil || !q.Reached) {
						t.Errorf("the limit is remembered: %+v %v", q, qerr)
					}
				})
			}
		}
	}
}

func TestVerifiableStreamsAreAccepted(t *testing.T) {
	unrelated := `{"type":"assistant","subtype":"init","tools":"Bash"}` + "\n" +
		`{"type":"system","subtype":"status","model":1,"cost":1e999}` + "\n" +
		`{"type":"user","message":{"a":{"k":1},"b":{"k":2},"c":[{"k":1},{"k":2}]}}` + "\n\n  \r\n"
	bin, data := fakeClaude(t, planAuth)
	write(t, filepath.Join(data, "run.out"), unrelated+initPlan+resultOK)
	for _, strict := range []bool{false, true} {
		a := New(bin, "m", "", env(nil))
		a.Strict = strict
		if res, err := a.Run(context.Background(), llm.Request{}); err != nil || res.Billing != llm.BillingPlan || res.Text != "hello" {
			t.Errorf("strict %v: res = %+v err = %v", strict, res, err)
		}
	}
}

func TestScannerFailuresAreUnverified(t *testing.T) {
	boom := errors.New("boom")
	ev := parseStream(io.MultiReader(strings.NewReader(initPlan+resultOK), iotest.ErrReader(boom)))
	if !errors.Is(ev.unverified, boom) || !ev.initSeen {
		t.Errorf("read error: %v", ev.unverified)
	}
	ev = parse([]byte(initPlan + strings.Repeat("x", outputLimit+1)))
	if !errors.Is(ev.unverified, bufio.ErrTooLong) {
		t.Errorf("long line: %v", ev.unverified)
	}
	if ev = parse([]byte(initPlan + resultOK)); ev.unverified != nil {
		t.Errorf("clean: %v", ev.unverified)
	}
}

// A call cut short in the middle of a line cannot be verified, and is still
// recognised as a timeout.
func TestTimeoutInTheMiddleOfALine(t *testing.T) {
	out := filepath.Join(t.TempDir(), "out")
	write(t, out, initPlan+`{"type":"assi`)
	bin, _ := fakeClaude(t, planAuth)
	a := New(bin, "m", "", env(map[string]string{"PATH": "/usr/bin:/bin"}))
	a.Timeout = time.Second
	res, err := a.RunIn(context.Background(), t.TempDir(), llm.Request{}, WithLaunch(func(_ string, args, e []string) (Command, error) {
		if args[0] == "-p" {
			return Command{Path: "/bin/sh", Args: []string{"-c", "cat '" + out + "'; exec sleep 30"}, Env: e}, nil
		}
		return Command{Path: bin, Args: args, Env: e}, nil
	}))
	if !errors.Is(err, proc.ErrTimeout) || !errors.Is(err, ErrAPIBilling) || res.Billing != "" {
		t.Fatalf("res = %+v err = %v", res, err)
	}
}

func TestStrictMalformedResultIsRefusedEvenWithALimit(t *testing.T) {
	limit := `{"type":"result","subtype":"success","is_error":true,"result":"Claude usage limit reached"}` + "\n"
	for name, c := range map[string]struct{ results, want string }{
		"two results": {resultOK + limit, "2 result events"},
		"no is_error": {`{"type":"result","subtype":"success","result":"usage limit reached"}` + "\n" + limit, "result events"},
		"no subtype":  {`{"type":"result","is_error":true,"result":"Claude usage limit reached"}` + "\n", "no subtype"},
	} {
		t.Run(name, func(t *testing.T) {
			bin, data := fakeClaude(t, planAuth)
			write(t, filepath.Join(data, "run.out"), initOnly+rejectedEvent(99999999999)+c.results)
			a := New(bin, "m", "", env(nil))
			a.Strict = true
			res, err := a.Run(context.Background(), llm.Request{})
			if err == nil || errors.Is(err, llm.ErrQuota) || !strings.Contains(err.Error(), c.want) || res.Text != "" {
				t.Fatalf("res = %+v err = %v", res, err)
			}
			if q, qerr := a.Quota(context.Background()); qerr != nil || !q.Reached {
				t.Errorf("the limit is remembered: %+v %v", q, qerr)
			}
		})
	}
}

// oddToken holds characters that JSON writes in more than one way.
const oddToken = `tok<en>&"q/uo\te-é`

// jsonForms are oddToken as something other than this package might write it.
func jsonForms(t *testing.T) map[string]string {
	t.Helper()
	b, err := json.Marshal(oddToken)
	if err != nil {
		t.Fatal(err)
	}
	var every strings.Builder
	for _, u := range utf16.Encode([]rune(oddToken)) {
		fmt.Fprintf(&every, `\u%04x`, u)
	}
	return map[string]string{
		"literal":      oddToken,
		"marshalled":   strings.Trim(string(b), `"`),
		"no HTML":      `tok<en>&\"q/uo\\te-é`,
		"slash":        `tok<en>&\"q\/uo\\te-é`,
		"every letter": every.String(),
		"upper hex":    strings.ToUpper(every.String()[:2]) + every.String()[2:],
	}
}

func assertNoForm(t *testing.T, forms map[string]string, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("no error")
	}
	all := fmt.Sprintf("%v\n%+v\n%#v\n%s\n%q", err, err, err, err, err)
	for u := errors.Unwrap(err); u != nil; u = errors.Unwrap(u) {
		t.Errorf("the error unwraps to %T", u)
	}
	forms["quoted"] = strings.Trim(strconv.Quote(oddToken), `"`)
	for name, f := range forms {
		if name != "upper hex" && strings.Contains(all, f) {
			t.Errorf("%s form in %s", name, all)
		}
	}
}

func TestEveryFormOfTheTokenIsRedacted(t *testing.T) {
	forms := jsonForms(t)
	delete(forms, "upper hex")
	var printed []string
	for _, f := range forms {
		printed = append(printed, f)
	}
	all := strings.Join(printed, " | ")
	dir := t.TempDir()
	out := filepath.Join(dir, "out")
	write(t, out, all+"\n")
	bin, data := fakeClaude(t, tokenPlanAuth)
	write(t, filepath.Join(data, "run.out"), initPlan+resultOK)
	for _, stage := range []string{"auth", "-p"} {
		for name, launch := range map[string]LaunchFunc{
			"launch error": func(_ string, args, e []string) (Command, error) {
				if args[0] == stage {
					return Command{}, fmt.Errorf("leaked %s: %w", all, os.ErrPermission)
				}
				return Command{Path: bin, Args: args, Env: e}, nil
			},
			"abort error": func(_ string, args, e []string) (Command, error) {
				c := Command{Path: bin, Args: args, Env: e, Abort: func(context.Context) error { return errors.New(all) }}
				if args[0] == stage {
					c.Path, c.Args = "/bin/sh", []string{"-c", "exec sleep 30"}
				}
				return c, nil
			},
			"stderr": func(_ string, args, e []string) (Command, error) {
				if args[0] == stage {
					return Command{Path: "/bin/sh", Args: []string{"-c", "echo MARK >&2; cat '" + out + "' >&2; exit 1"}, Env: e}, nil
				}
				return Command{Path: bin, Args: args, Env: e}, nil
			},
		} {
			t.Run(stage+" "+name, func(t *testing.T) {
				a := New(bin, "m", "", env(map[string]string{"PATH": "/usr/bin:/bin", "MY_TOKEN": oddToken}))
				a.TokenEnv, a.Strict = "MY_TOKEN", true
				a.authTimeout, a.Timeout = time.Second, time.Second
				_, err := a.RunIn(context.Background(), dir, llm.Request{}, WithLaunch(launch))
				assertNoForm(t, jsonForms(t), err)
				if !strings.Contains(err.Error(), "withheld in token mode") {
					t.Errorf("nothing was withheld: %v", err)
				}
			})
		}
	}
	// The upper-case hex form, on its own.
	if got := newSecret("\u00ff").text(`a \u00FF b`); got != "a "+redacted+" b" {
		t.Errorf("upper hex: %q", got)
	}
}

func TestRedactedErrorsKeepTheirSentinels(t *testing.T) {
	sec := newSecret(secretToken)
	for _, want := range []error{ErrAPIBilling, ErrExtraUsage, ErrToolPolicy, llm.ErrQuota, llm.ErrRefused, llm.ErrMayPass, llm.ErrQuotaUnknown,
		proc.ErrTimeout, context.Canceled, context.DeadlineExceeded, os.ErrNotExist, os.ErrPermission} {
		// The token is in a wrapped value, not only in the outermost text.
		orig := fmt.Errorf("outer: %w; %w", errors.New(secretToken), want)
		err := sec.error(orig)
		if !errors.Is(err, want) || errors.Unwrap(err) != nil || strings.Contains(fmt.Sprintf("%v %+v %#v", err, err, err), secretToken) {
			t.Errorf("%v: %#v", want, err)
		}
	}
	if err := sec.error(fmt.Errorf("x: %w", ErrExtraUsage)); !errors.Is(err, llm.ErrRefused) || errors.Is(err, ErrAPIBilling) {
		t.Errorf("matched: %#v", err)
	}
}

// A token given as TokenEnv by mistake is a valid variable name, and is not
// repeated.
func TestTokenThatLooksLikeAVariableNameIsNotEchoed(t *testing.T) {
	for _, token := range []string{"sk_ant_oat01_AbC123", "AbCdEf0123456789", "ABCDEF0123456789", "A_" + strings.Repeat("B", 80)} {
		a := New("claude", "m", "", env(map[string]string{}))
		a.TokenEnv = token
		_, err := a.Run(context.Background(), llm.Request{})
		if err == nil || !strings.Contains(err.Error(), "empty or not set") || strings.Contains(fmt.Sprintf("%v %#v", err, err), token) {
			t.Errorf("%s: %v", token, err)
		}
	}
}

// A process that ended with status 0 but left another holding its output open is
// aborted too, and a failed abort is reported. This runs the real proc.Run.
func TestAbortsAProcessLeftRunning(t *testing.T) {
	for _, stage := range []string{"auth", "-p"} {
		t.Run(stage, func(t *testing.T) {
			bin, data := fakeClaude(t, planAuth)
			write(t, filepath.Join(data, "run.out"), initPlan+resultOK)
			boom, aborted := errors.New("abort failed"), 0
			a := New(bin, "m", "", env(map[string]string{"PATH": "/usr/bin:/bin"}))
			_, err := a.RunIn(context.Background(), t.TempDir(), llm.Request{}, WithLaunch(func(_ string, args, e []string) (Command, error) {
				c := Command{Path: bin, Args: args, Env: e, Abort: func(context.Context) error { aborted++; return boom }}
				if args[0] == stage {
					c.Path, c.Args = "/bin/sh", []string{"-c", "sleep 30 & exit 0"}
				}
				return c, nil
			}))
			if !errors.Is(err, boom) || aborted != 1 {
				t.Fatalf("aborted %d, err = %v", aborted, err)
			}
		})
	}
}

func TestAuthStatusIsValidatedAsAWholeObject(t *testing.T) {
	for name, c := range map[string]struct{ auth, says string }{
		"duplicate authMethod": {`{"loggedIn":true,"authMethod":"console","authMethod":"claude.ai","apiProvider":"firstParty"}`, "unreadable"},
		"duplicate by case":    {`{"loggedIn":true,"authMethod":"console","AUTHMETHOD":"claude.ai","apiProvider":"firstParty"}`, "unreadable"},
		"nested duplicate":     {`{"loggedIn":true,"authMethod":"claude.ai","apiProvider":"firstParty","x":[{"a":1,"a":2}]}`, "unreadable"},
		"trailing garbage":     {planAuth + " garbage", "unreadable"},
		"truncated":            {planAuth + strings.Repeat(" ", 1<<20), "truncated"},
	} {
		t.Run(name, func(t *testing.T) {
			bin, data := fakeClaude(t, c.auth)
			write(t, filepath.Join(data, "run.out"), initPlan+resultOK)
			_, err := New(bin, "m", "", env(map[string]string{"PATH": "/usr/bin:/bin"})).Run(context.Background(), llm.Request{})
			if !errors.Is(err, ErrAPIBilling) || !strings.Contains(err.Error(), c.says) {
				t.Fatalf("err = %v", err)
			}
			if _, serr := os.Stat(filepath.Join(data, "argv")); serr == nil {
				t.Error("the model call must not run")
			}
		})
	}
}

// A token equal to a JSON key must not change what the stream says.
func TestTheStreamIsJudgedBeforeItIsRedacted(t *testing.T) {
	const token = "apiKeySource"
	byCase := strings.Replace(initPlan, `"apiKeySource":"none"`, `"apiKeySource":"ANTHROPIC_API_KEY","APIKEYSOURCE":"none"`, 1)
	bin, data := fakeClaude(t, tokenPlanAuth)
	write(t, filepath.Join(data, "run.out"), byCase+strings.Replace(resultOK, "hello", token, 1))
	a := New(bin, "m", "", env(map[string]string{"PATH": "/usr/bin:/bin", "MY_TOKEN": token}))
	a.TokenEnv = "MY_TOKEN"
	res, err := a.Run(context.Background(), llm.Request{})
	if !errors.Is(err, ErrAPIBilling) || res.Billing != "" || strings.Contains(res.Text, token) || strings.Contains(err.Error(), token) {
		t.Fatalf("res = %+v err = %v", res, err)
	}
}

func TestAnInterruptedCallIsNeverPlanBilled(t *testing.T) {
	for name, end := range map[string]string{"killed by a signal": "kill -KILL $$", "left a child holding stdout": "sleep 30 &"} {
		for evidence, c := range map[string]struct {
			events string
			want   error // nil means only the interruption.
		}{
			"clean":       {initPlan, nil},
			"clean, done": {initPlan + resultOK, nil},
			"api key":     {strings.Replace(initPlan, `"none"`, `"ANTHROPIC_API_KEY"`, 1), ErrAPIBilling},
			"bad tool":    {strings.Replace(initPlan, `"Glob"`, `"Bash"`, 1), ErrToolPolicy},
			"extra usage": {initOnly + strings.Replace(allowedEvent, `"isUsingOverage":false`, `"isUsingOverage":true`, 1), ErrExtraUsage},
		} {
			t.Run(name+"/"+evidence, func(t *testing.T) {
				bin, data := fakeClaude(t, planAuth)
				out := filepath.Join(data, "run.out")
				write(t, out, c.events)
				a := New(bin, "m", "", env(map[string]string{"PATH": "/usr/bin:/bin"}))
				a.Launch = func(_ string, args, e []string) (Command, error) {
					if args[0] == "auth" {
						return Command{Path: bin, Args: args, Env: e}, nil
					}
					return Command{Path: "/bin/sh", Args: []string{"-c", "cat '" + out + "'; " + end}, Env: e}, nil
				}
				res, err := a.Run(context.Background(), llm.Request{})
				if err == nil || res.Billing != "" || res.Text != "" {
					t.Fatalf("res = %+v err = %v", res, err)
				}
				if c.want != nil && !errors.Is(err, c.want) {
					t.Errorf("err = %v, want %v", err, c.want)
				}
				if c.want == nil && (errors.Is(err, llm.ErrRefused) || !strings.Contains(err.Error(), "claude code: command ")) {
					t.Errorf("err = %v, want the interruption", err)
				}
			})
		}
	}
}

// No search finds every way a token can be written, so with one no error carries
// text from stderr, the launcher or the abort.
func TestTokenModeErrorsCarryNoForeignText(t *testing.T) {
	const token, rest = "sk-ant-oat01-abcDEF", "k-ant-oat01-abcDEF"
	partial := `\u0073` + rest
	dir := t.TempDir()
	file := filepath.Join(dir, "err")
	write(t, file, "oops "+partial+"\n")
	bin, data := fakeClaude(t, planAuth)
	write(t, filepath.Join(data, "run.out"), initPlan+resultOK)
	leak := errors.New("leaked " + partial)
	for _, stage := range []string{"auth", "-p"} {
		for name, launch := range map[string]LaunchFunc{
			"launch error": func(_ string, args, e []string) (Command, error) {
				if args[0] == stage {
					return Command{}, leak
				}
				return Command{Path: bin, Args: args, Env: e}, nil
			},
			"start error": func(_ string, args, e []string) (Command, error) {
				if args[0] == stage {
					return Command{Path: "/nonexistent/" + partial, Args: args, Env: e}, nil
				}
				return Command{Path: bin, Args: args, Env: e}, nil
			},
			"abort error": func(_ string, args, e []string) (Command, error) {
				c := Command{Path: bin, Args: args, Env: e, Abort: func(context.Context) error { return leak }}
				if args[0] == stage {
					c.Path, c.Args = "/bin/sh", []string{"-c", "kill -KILL $$"}
				}
				return c, nil
			},
			"stderr": func(_ string, args, e []string) (Command, error) {
				if args[0] == stage {
					return Command{Path: "/bin/sh", Args: []string{"-c", "cat '" + file + "' >&2; exit 1"}, Env: e}, nil
				}
				return Command{Path: bin, Args: args, Env: e}, nil
			},
		} {
			for _, mode := range []string{"token", "no token"} {
				for _, strict := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s/%s/%s/strict=%v", stage, name, mode, strict), func(t *testing.T) {
						a := New(bin, "m", "", env(map[string]string{"PATH": "/usr/bin:/bin", "MY_TOKEN": token}))
						a.Strict, a.Launch = strict, launch
						write(t, filepath.Join(data, "auth.json"), planAuth)
						if mode == "token" {
							write(t, filepath.Join(data, "auth.json"), tokenPlanAuth)
							a.TokenEnv = "MY_TOKEN"
						}
						_, err := a.RunIn(context.Background(), dir, llm.Request{})
						if err == nil {
							t.Fatal("no error")
						}
						all := fmt.Sprintf("%v\n%#v", err, err)
						if mode == "token" && strings.Contains(all, rest) {
							t.Errorf("the token is in %s", all)
						}
						// Without a token stderr is quoted as before.
						if mode == "no token" && name == "stderr" && strict && !strings.Contains(err.Error(), "oops ") {
							t.Errorf("stderr is not in the error: %v", err)
						}
					})
				}
			}
		}
	}
}

func TestMissingTokenErrorDoesNotRepeatTheName(t *testing.T) {
	const name, value = "ABCD_EF123456", "the-value"
	bin, data := fakeClaude(t, planAuth)
	a := New(bin, "m", "", env(map[string]string{"PATH": "/usr/bin:/bin", "OTHER": value}))
	a.TokenEnv = name
	_, err := a.Run(context.Background(), llm.Request{})
	if err == nil || err.Error() != "claude code: the token variable named by TokenEnv is empty or not set" ||
		strings.Contains(err.Error(), name) || strings.Contains(err.Error(), value) {
		t.Errorf("err = %v", err)
	}
	if _, serr := os.Stat(filepath.Join(data, "calls")); serr == nil {
		t.Error("the CLI ran")
	}
}

// A status of 125 or more is how a container reports a kill or its own failure,
// so it confirms no billing; an ordinary failure is judged as before.
func TestExitStatusesOfAKilledContainer(t *testing.T) {
	run := func(t *testing.T, events, code string) (llm.Response, error) {
		t.Helper()
		bin, data := fakeClaude(t, planAuth)
		write(t, filepath.Join(data, "run.out"), events)
		write(t, filepath.Join(data, "run.code"), code)
		return New(bin, "m", "", env(map[string]string{"PATH": "/usr/bin:/bin"})).Run(context.Background(), llm.Request{})
	}
	for _, code := range []string{"125", "137", "143", "255"} {
		t.Run(code, func(t *testing.T) {
			res, err := run(t, initPlan+resultOK, code)
			if err == nil || res.Billing != "" || res.Text != "" || errors.Is(err, llm.ErrRefused) || !strings.Contains(err.Error(), code) {
				t.Errorf("res = %+v err = %v", res, err)
			}
		})
	}
	if res, err := run(t, initPlan+resultOK, "1"); err == nil || res.Billing != llm.BillingPlan {
		t.Errorf("exit 1: res = %+v err = %v", res, err)
	}
	res, err := run(t, strings.Replace(initPlan, `"none"`, `"ANTHROPIC_API_KEY"`, 1), "137")
	if !errors.Is(err, ErrAPIBilling) || res.Billing != "" {
		t.Errorf("api key, exit 137: res = %+v err = %v", res, err)
	}
}

func TestATokenWithinAnExpectedAuthValueDoesNotRefuseTheLogin(t *testing.T) {
	for _, token := range []string{"oauth", "Party"} {
		bin, data := fakeClaude(t, tokenPlanAuth)
		write(t, filepath.Join(data, "run.out"), initPlan+resultOK)
		a := New(bin, "m", "", env(map[string]string{"PATH": "/usr/bin:/bin", "MY_TOKEN": token}))
		a.TokenEnv = "MY_TOKEN"
		if res, err := a.Run(context.Background(), llm.Request{}); err != nil || res.Billing != llm.BillingPlan {
			t.Errorf("%s: res = %+v err = %v", token, res, err)
		}
	}
}

// Each mode accepts its own auth method and no other.
func TestAuthMethodDependsOnTheMode(t *testing.T) {
	for mode, want := range map[string]string{"stored login": "claude.ai", "token": "oauth_token"} {
		for _, method := range []string{"claude.ai", "oauth_token", "api_key", ""} {
			t.Run(mode+"/"+method, func(t *testing.T) {
				bin, data := fakeClaude(t, `{"loggedIn":true,"authMethod":"`+method+`","apiProvider":"firstParty"}`)
				write(t, filepath.Join(data, "run.out"), initPlan+resultOK)
				a := New(bin, "m", "", env(map[string]string{"PATH": "/usr/bin:/bin", "MY_TOKEN": secretToken}))
				if mode == "token" {
					a.TokenEnv = "MY_TOKEN"
				}
				res, err := a.Run(context.Background(), llm.Request{})
				if method == want {
					if err != nil || res.Billing != llm.BillingPlan || res.Text != "hello" {
						t.Fatalf("res = %+v err = %v", res, err)
					}
					return
				}
				if !errors.Is(err, ErrAPIBilling) || !strings.Contains(err.Error(), `expected "`+want+`"`) {
					t.Fatalf("err = %v", err)
				}
				if _, serr := os.Stat(filepath.Join(data, "argv")); serr == nil {
					t.Error("the model call must not run")
				}
			})
		}
	}
}

func TestTokenModeStillRequiresALoginAndTheFirstPartyProvider(t *testing.T) {
	for name, auth := range map[string]string{
		"logged out":     strings.Replace(tokenPlanAuth, "true", "false", 1),
		"other provider": strings.Replace(tokenPlanAuth, "firstParty", "bedrock", 1),
	} {
		t.Run(name, func(t *testing.T) {
			a, bin := tokenAgent(t, initPlan+resultOK)
			data := t.TempDir()
			write(t, filepath.Join(data, "auth.json"), auth)
			a.Launch = func(_ string, args, e []string) (Command, error) {
				if args[0] != "auth" {
					t.Error("the model call must not run")
					return Command{Path: bin, Args: args, Env: e}, nil
				}
				return Command{Path: "/bin/cat", Args: []string{filepath.Join(data, "auth.json")}, Env: e}, nil
			}
			_, err := a.Run(context.Background(), llm.Request{})
			if !errors.Is(err, ErrAPIBilling) || !strings.Contains(err.Error(), `expected "oauth_token"`) {
				t.Fatalf("err = %v", err)
			}
		})
	}
}

// "oauth_token" does not prove a subscription: the run's evidence still decides.
func TestTokenModeStillChecksTheRun(t *testing.T) {
	for name, tc := range map[string]struct {
		run  string
		want error
	}{
		"api key source": {strings.Replace(initPlan, `"none"`, `"ANTHROPIC_API_KEY"`, 1), ErrAPIBilling},
		"extra usage":    {strings.Replace(initPlan, `"isUsingOverage":false`, `"isUsingOverage":true`, 1), ErrExtraUsage},
		"no rate event":  {initOnly, ErrExtraUsage},
	} {
		t.Run(name, func(t *testing.T) {
			bin, data := fakeClaude(t, tokenPlanAuth)
			write(t, filepath.Join(data, "run.out"), tc.run+resultOK)
			a := New(bin, "m", "", env(map[string]string{"PATH": "/usr/bin:/bin", "MY_TOKEN": secretToken}))
			a.TokenEnv = "MY_TOKEN"
			res, err := a.Run(context.Background(), llm.Request{})
			if !errors.Is(err, tc.want) || res.Billing == llm.BillingPlan || res.Text != "" {
				t.Fatalf("res = %+v err = %v", res, err)
			}
			if _, serr := os.Stat(filepath.Join(data, "argv")); serr != nil {
				t.Errorf("the model call did not run: %v", serr)
			}
		})
	}
}

// window is a rate-limit event with windows as its unifiedWindows, none if empty.
func window(windows string) string {
	if windows != "" {
		windows = `,"unifiedWindows":` + windows
	}
	return `{"type":"rate_limit_event","rate_limit_info":{"status":"allowed","isUsingOverage":false` + windows + "}}\n"
}

// assertRefused checks that nothing of the call is accepted as plan-billed.
func assertRefused(t *testing.T, res llm.Response, err error, want error) {
	t.Helper()
	if !errors.Is(err, want) || res.Billing != "" || res.Text != "" {
		t.Errorf("res = %+v err = %v, want %v", res, err, want)
	}
}

// Token mode needs a plan usage window; a stored login does not.
func TestTokenModeRequiresAPlanWindow(t *testing.T) {
	const good = `{"utilization":0.25,"resetsAt":99999999999}`
	for name, c := range map[string]struct {
		events string
		ok     bool
	}{
		"no windows":                {window(""), false},
		"null windows":              {window("null"), false},
		"no window in the object":   {window(`{}`), false},
		"empty window object":       {window(`{"five_hour":{}}`), false},
		"null window":               {window(`{"five_hour":null}`), false},
		"other name":                {window(`{"one_hour":` + good + `}`), false},
		"name in another case":      {window(`{"Five_Hour":` + good + `}`), false},
		"null utilization":          {window(`{"five_hour":{"utilization":null,"resetsAt":99999999999}}`), false},
		"negative utilization":      {window(`{"five_hour":{"utilization":-0.1,"resetsAt":99999999999}}`), false},
		"null resetsAt":             {window(`{"five_hour":{"utilization":0.25,"resetsAt":null}}`), false},
		"zero resetsAt":             {window(`{"five_hour":{"utilization":0.25,"resetsAt":0}}`), false},
		"halves in two windows":     {window(`{"five_hour":{"utilization":0.25},"seven_day":{"resetsAt":99999999999}}`), false},
		"only five_hour":            {window(`{"five_hour":` + good + `}`), true},
		"only seven_day":            {window(`{"seven_day":` + good + `}`), true},
		"zero utilization":          {window(`{"five_hour":{"utilization":0,"resetsAt":99999999999}}`), true},
		"window then windowless":    {window(`{"five_hour":`+good+`}`) + window(""), true},
		"windowless then window":    {window("") + window(`{"seven_day":`+good+`}`), true},
		"one bad and one good name": {window(`{"five_hour":{},"seven_day":` + good + `}`), true},
	} {
		for _, strict := range []bool{false, true} {
			t.Run(name+"/strict="+strconv.FormatBool(strict), func(t *testing.T) {
				a, _ := tokenAgent(t, initOnly+c.events+resultOK)
				a.Strict = strict
				res, err := a.Run(context.Background(), llm.Request{})
				if c.ok {
					if err != nil || res.Billing != llm.BillingPlan || res.Text != "hello" {
						t.Fatalf("res = %+v err = %v", res, err)
					}
					return
				}
				assertRefused(t, res, err, ErrAPIBilling)
				if !errors.Is(err, llm.ErrRefused) || errors.Is(err, llm.ErrQuota) || !strings.Contains(err.Error(), "no plan usage window was reported") {
					t.Errorf("err = %v", err)
				}
				if _, qerr := a.Quota(context.Background()); !errors.Is(qerr, llm.ErrQuotaUnknown) {
					t.Errorf("a refused call's windows are kept: %v", qerr)
				}
			})
		}
	}
}

func TestStoredLoginAcceptsAWindowlessEvent(t *testing.T) {
	bin, data := fakeClaude(t, planAuth)
	write(t, filepath.Join(data, "run.out"), initOnly+window("")+resultOK)
	for _, strict := range []bool{false, true} {
		a := New(bin, "m", "", env(map[string]string{"PATH": "/usr/bin:/bin"}))
		a.Strict = strict
		if res, err := a.Run(context.Background(), llm.Request{}); err != nil || res.Billing != llm.BillingPlan || res.Text != "hello" {
			t.Errorf("strict %v: res = %+v err = %v", strict, res, err)
		}
	}
}

// A window never outweighs missing or adverse evidence.
func TestTokenModeAWindowDoesNotOutweighOtherEvidence(t *testing.T) {
	overage := strings.Replace(allowedEvent, `"isUsingOverage":false`, `"isUsingOverage":true`, 1)
	for name, c := range map[string]struct {
		run  string
		want error
	}{
		"missing init":           {allowedEvent + resultOK, ErrAPIBilling},
		"missing apiKeySource":   {strings.Replace(initPlan, `"apiKeySource":"none",`, "", 1) + resultOK, ErrAPIBilling},
		"null apiKeySource":      {strings.Replace(initPlan, `"apiKeySource":"none"`, `"apiKeySource":null`, 1) + resultOK, ErrAPIBilling},
		"missing isUsingOverage": {strings.Replace(initPlan, `"isUsingOverage":false,`, "", 1) + resultOK, ErrExtraUsage},
		"null isUsingOverage":    {strings.Replace(initPlan, `"isUsingOverage":false`, `"isUsingOverage":null`, 1) + resultOK, ErrExtraUsage},
		"overage false, true":    {initPlan + overage + resultOK, ErrExtraUsage},
		"overage true, false":    {initOnly + overage + allowedEvent + resultOK, ErrExtraUsage},
		"malformed line":         {initPlan + "not json\n" + resultOK, ErrAPIBilling},
		"truncated":              {initPlan + resultOK + strings.Repeat("\n", outputLimit), ErrAPIBilling},
	} {
		for _, strict := range []bool{false, true} {
			t.Run(name+"/strict="+strconv.FormatBool(strict), func(t *testing.T) {
				a, _ := tokenAgent(t, c.run)
				a.Strict = strict
				res, err := a.Run(context.Background(), llm.Request{})
				assertRefused(t, res, err, c.want)
			})
		}
	}
}

func TestTokenModeInterruptedAfterGoodEvidence(t *testing.T) {
	for name, c := range map[string]struct {
		end  string
		says string
	}{"timeout": {"exec sleep 30", "timed out"}, "exit 137": {"exit 137", "137"}} {
		t.Run(name, func(t *testing.T) {
			a, bin := tokenAgent(t, initPlan+resultOK)
			out := filepath.Join(t.TempDir(), "out")
			write(t, out, initPlan+resultOK)
			a.Timeout = time.Second
			res, err := a.RunIn(context.Background(), t.TempDir(), llm.Request{}, WithLaunch(func(_ string, args, e []string) (Command, error) {
				if args[0] == "-p" {
					return Command{Path: "/bin/sh", Args: []string{"-c", "cat '" + out + "'; " + c.end}, Env: e}, nil
				}
				return Command{Path: bin, Args: args, Env: e}, nil
			}))
			if err == nil || res.Billing != "" || res.Text != "" || errors.Is(err, llm.ErrRefused) || !strings.Contains(err.Error(), c.says) {
				t.Errorf("res = %+v err = %v", res, err)
			}
			if name == "timeout" && !errors.Is(err, proc.ErrTimeout) {
				t.Errorf("err = %v", err)
			}
		})
	}
}

// A limit is a quota error with or without a window, but only with one is the
// call's billing known.
func TestTokenModeLimit(t *testing.T) {
	reset := time.Now().Add(time.Hour).Unix()
	limit := `{"type":"result","subtype":"success","is_error":true,"result":"Claude usage limit reached"}` + "\n"
	bare := `{"type":"rate_limit_event","rate_limit_info":{"status":"rejected","resetsAt":` + strconv.FormatInt(reset, 10) +
		`,"isUsingOverage":false}}` + "\n"
	for name, c := range map[string]struct {
		events  string
		billing string
	}{
		"with a window":    {rejectedEvent(reset), llm.BillingPlan},
		"without a window": {bare, ""},
		"error text only":  {window(""), ""},
	} {
		for _, strict := range []bool{false, true} {
			t.Run(name+"/strict="+strconv.FormatBool(strict), func(t *testing.T) {
				a, _ := tokenAgent(t, initOnly+c.events+limit)
				a.Strict = strict
				res, err := a.Run(context.Background(), llm.Request{})
				if !errors.Is(err, llm.ErrQuota) || errors.Is(err, llm.ErrRefused) || res.Billing != c.billing || res.Text != "" {
					t.Errorf("res = %+v err = %v", res, err)
				}
			})
		}
	}
}

// Env set by a caller may hold only variables of EnvNames; anything else
// refuses the call before the CLI is started at all.
func TestEnvOutsideEnvNamesIsRefused(t *testing.T) {
	for _, entry := range []string{"ANTHROPIC_API_KEY=sk-value-not-to-echo", TokenVar + "=value-not-to-echo",
		"ANTHROPIC_BASE_URL=value-not-to-echo", "value-not-to-echo"} {
		bin, data := fakeClaude(t, planAuth)
		write(t, filepath.Join(data, "run.out"), initPlan+resultOK)
		a := New(bin, "m", "", env(map[string]string{"PATH": "/usr/bin:/bin"}))
		a.Env = append(a.Env, entry)
		_, err := a.Run(context.Background(), llm.Request{})
		if !errors.Is(err, ErrAPIBilling) || !errors.Is(err, llm.ErrRefused) || strings.Contains(err.Error(), "value-not-to-echo") {
			t.Errorf("%q: err = %v", entry, err)
		}
		if _, err := os.Stat(filepath.Join(data, "calls")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%q: the CLI was run: %v", entry, err)
		}
	}
}

func TestEventWithoutWindowsKeepsTheWindows(t *testing.T) {
	const bare = `{"type":"rate_limit_event","rate_limit_info":{"status":"allowed_warning","isUsingOverage":false}}` + "\n"
	ev := parse([]byte(initPlan + bare + resultOK))
	if ev.quota == nil || ev.quota.Status != "allowed_warning" || len(ev.quota.Windows) != 2 || ev.quota.Reached {
		t.Fatalf("quota = %+v", ev.quota)
	}
	reset := time.Now().Add(time.Hour).Unix()
	ev = parse([]byte(initPlan + `{"type":"rate_limit_event","rate_limit_info":{"status":"rejected","resetsAt":` +
		strconv.FormatInt(reset, 10) + `}}` + "\n"))
	if !ev.limited || ev.resetsAt != reset || ev.quota == nil || !ev.quota.Reached || ev.quota.Status != "rejected" || len(ev.quota.Windows) != 2 {
		t.Fatalf("events = %+v quota %+v", ev, ev.quota)
	}
}

// A refused login made no model call, so it may pass, in token mode too.
func TestARefusedLoginMayPass(t *testing.T) {
	for _, token := range []string{"", "MY_TOKEN"} {
		for name, auth := range map[string]string{"logged out": `{"loggedIn":false}`, "unreadable": "no", "failed": ""} {
			bin, data := fakeClaude(t, auth)
			if name == "failed" {
				write(t, filepath.Join(data, "auth.code"), "1")
			}
			a := New(bin, "m", "", env(map[string]string{"PATH": "/usr/bin:/bin", "MY_TOKEN": secretToken}))
			a.TokenEnv = token
			_, err := a.Run(context.Background(), llm.Request{})
			if !errors.Is(err, ErrAPIBilling) || !errors.Is(err, llm.ErrRefused) || !errors.Is(err, llm.ErrMayPass) {
				t.Errorf("%s, token %q: %v", name, token, err)
			}
		}
	}
}

// A call that failed before it showed how it was billed may pass, unless what was
// read shows wrongdoing. One that ran to its end may not.
func TestWhichUnverifiedCallsMayPass(t *testing.T) {
	const partial = `{"type":"assi`
	for name, tt := range map[string]struct {
		events, code string
		mayPass      bool
	}{
		"cut":                    {initPlan + partial, "137", true},
		"cut before anything":    {partial, "143", true},
		"cut, api key":           {strings.Replace(initPlan, `"none"`, `"ANTHROPIC_API_KEY"`, 1) + partial, "137", false},
		"cut, extra usage":       {initOnly + strings.Replace(allowedEvent, `"isUsingOverage":false`, `"isUsingOverage":true`, 1) + partial, "137", false},
		"cut, tool outside":      {strings.Replace(initPlan, `"Glob"`, `"Glob","Bash"`, 1) + partial, "137", false},
		"ran to its end":         {initPlan + partial, "0", false},
		"failed by itself":       {initPlan + partial, "1", true},
		"failed without init":    {"", "1", true},
		"failed, api key":        {strings.Replace(initPlan, `"none"`, `"ANTHROPIC_API_KEY"`, 1), "1", false},
		"failed after init":      {initOnly, "1", true},
		"no evidence, no error":  {initOnly, "0", false},
		"no init, ran to an end": {resultOK, "0", false},
	} {
		for _, token := range []string{"", "MY_TOKEN"} {
			auth := planAuth
			if token != "" {
				auth = tokenPlanAuth
			}
			bin, data := fakeClaude(t, auth)
			write(t, filepath.Join(data, "run.out"), tt.events)
			write(t, filepath.Join(data, "run.code"), tt.code)
			a := New(bin, "m", "", env(map[string]string{"PATH": "/usr/bin:/bin", "MY_TOKEN": secretToken}))
			a.TokenEnv = token
			_, err := a.Run(context.Background(), llm.Request{})
			if !errors.Is(err, llm.ErrRefused) || errors.Is(err, llm.ErrMayPass) != tt.mayPass {
				t.Errorf("%s, token %q: may pass %t: %v", name, token, errors.Is(err, llm.ErrMayPass), err)
			}
		}
	}
}
