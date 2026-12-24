//go:build unix

package codex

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

// fakeCodex writes a stand-in `codex` executable into a fresh directory. It
// records what it was given under the returned data directory and prints
// exec.out for `exec`, and rl.json for the app server's rate limit read.
func fakeCodex(t *testing.T) (bin, data string) {
	t.Helper()
	data = t.TempDir()
	script := `#!/bin/sh
D=` + data + `
case "$1" in
login)
  echo "$@" >> $D/login_calls
  cat $D/login.out
  exit $(cat $D/login.code 2>/dev/null || echo 0)
  ;;
exec)
  echo "$@" > $D/argv
  env | sort > $D/env
  pwd > $D/pwd
  cat > $D/stdin
  cat $D/exec.out
  exit $(cat $D/exec.code 2>/dev/null || echo 0)
  ;;
app-server)
  while IFS= read -r line; do
    echo "$line" >> $D/rpc
    case "$line" in
      *'"initialize"'*) echo '{"id":1,"result":{"userAgent":"x"}}';;
      *rateLimits/read*) cat $D/rl.json || exit 3;;
    esac
  done
  ;;
esac
`
	bin = filepath.Join(t.TempDir(), "codex")
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(data, "login.out"), "Logged in using ChatGPT\n")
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

const okOut = `{"type":"thread.started","thread_id":"t"}
{"type":"item.completed","item":{"type":"agent_message","text":"hello"}}
{"type":"turn.completed","usage":{"input_tokens":100,"cached_input_tokens":40,"cache_write_input_tokens":0,"output_tokens":20,"reasoning_output_tokens":5}}
`

func TestRunReturnsTextUsageAndPlanBilling(t *testing.T) {
	bin, data := fakeCodex(t)
	write(t, filepath.Join(data, "exec.out"), okOut)
	a := New(bin, "some-model", "", env(map[string]string{"PATH": "/usr/bin:/bin", "HOME": "/home/x"}))
	res, err := a.Run(context.Background(), llm.Request{Instructions: "INSTR", Prompt: "PROMPT"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Text != "hello" || res.Billing != llm.BillingPlan || (res.Usage.InputTokens == nil || *res.Usage.InputTokens != 100) || (res.Usage.OutputTokens == nil || *res.Usage.OutputTokens != 20) ||
		*res.Usage.CacheReadTokens != 40 || *res.Usage.ReasoningTokens != 5 || res.Usage.ReportedCost != nil {
		t.Fatalf("res = %+v", res)
	}
	argv := read(t, filepath.Join(data, "argv"))
	for _, want := range []string{"exec", "-m some-model", "-s read-only", "--ephemeral", "--ignore-user-config", "--ignore-rules", "--json", `web_search="disabled"`, "sandbox_workspace_write.network_access=false"} {
		if !strings.Contains(argv, want) {
			t.Errorf("argv %q lacks %q", argv, want)
		}
	}
	if strings.Contains(argv, "INSTR") || strings.Contains(argv, "PROMPT") {
		t.Errorf("the prompt must not be on the command line: %q", argv)
	}
	if got := read(t, filepath.Join(data, "stdin")); !strings.Contains(got, "INSTR") || !strings.Contains(got, "PROMPT") {
		t.Errorf("stdin = %q", got)
	}
	if pwd := strings.TrimSpace(read(t, filepath.Join(data, "pwd"))); pwd == "" {
		t.Error("no working directory")
	} else if _, err := os.Stat(pwd); err == nil {
		t.Errorf("temporary working directory %s was not removed", pwd)
	}
}

func TestRunUsesTheGivenWorkingDirectory(t *testing.T) {
	bin, data := fakeCodex(t)
	write(t, filepath.Join(data, "exec.out"), okOut)
	repo := t.TempDir()
	if _, err := New(bin, "m", repo, env(nil)).Run(context.Background(), llm.Request{}); err != nil {
		t.Fatal(err)
	}
	if got, _ := filepath.EvalSymlinks(strings.TrimSpace(read(t, filepath.Join(data, "pwd")))); got != mustEval(t, repo) {
		t.Errorf("pwd = %q, want %q", got, repo)
	}
	if _, err := os.Stat(repo); err != nil {
		t.Errorf("a given directory must be left alone: %v", err)
	}
}

func mustEval(t *testing.T, p string) string {
	t.Helper()
	r, err := filepath.EvalSymlinks(p)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestRunPassesNoAPICredentials(t *testing.T) {
	bin, data := fakeCodex(t)
	write(t, filepath.Join(data, "exec.out"), okOut)
	secrets := map[string]string{"PATH": "/usr/bin", "HOME": "/home/x", "OPENAI_API_KEY": "sk-secret", "CODEX_API_KEY": "sk-secret2",
		"ANTHROPIC_API_KEY": "sk-secret3", "OPENROUTER_API_KEY": "sk-secret4", "GITHUB_TOKEN": "ghp-secret", "OPENAI_BASE_URL": "http://x"}
	if _, err := New(bin, "m", "", env(secrets)).Run(context.Background(), llm.Request{}); err != nil {
		t.Fatal(err)
	}
	got := read(t, filepath.Join(data, "env"))
	for k, v := range secrets {
		if k != "PATH" && k != "HOME" && (strings.Contains(got, k) || strings.Contains(got, v)) {
			t.Errorf("environment leaks %s", k)
		}
	}
	if !strings.Contains(got, "HOME=/home/x") || !strings.Contains(got, "PATH=/usr/bin") {
		t.Errorf("environment lost PATH or HOME: %q", got)
	}
}

func TestRunRefusesAgencyTools(t *testing.T) {
	bin, _ := fakeCodex(t)
	_, err := New(bin, "m", "", env(nil)).Run(context.Background(), llm.Request{Tools: []llm.ToolDef{{Name: "t"}}})
	if err == nil || !strings.Contains(err.Error(), "tools") {
		t.Fatalf("err = %v", err)
	}
}

func TestQuotaErrorIsRecognizedNotRetriedAsTransient(t *testing.T) {
	bin, data := fakeCodex(t)
	write(t, filepath.Join(data, "exec.out"), `{"type":"error","message":"You've hit your usage limit. Try again later."}
{"type":"turn.failed","error":{"message":"You've hit your usage limit. Try again later."}}
`)
	write(t, filepath.Join(data, "exec.code"), "1")
	res, err := New(bin, "m", "", env(nil)).Run(context.Background(), llm.Request{})
	if !errors.Is(err, llm.ErrQuota) || llm.Retryable(err) {
		t.Fatalf("err = %v", err)
	}
	if res.Billing != llm.BillingPlan {
		t.Errorf("a failed plan call is still a plan call: %+v", res)
	}
}

func TestOtherFailuresAreNotQuotaErrors(t *testing.T) {
	bin, data := fakeCodex(t)
	write(t, filepath.Join(data, "exec.out"), `{"type":"turn.failed","error":{"message":"model not found"}}`+"\n")
	write(t, filepath.Join(data, "exec.code"), "1")
	if _, err := New(bin, "m", "", env(nil)).Run(context.Background(), llm.Request{}); err == nil || errors.Is(err, llm.ErrQuota) {
		t.Fatalf("err = %v", err)
	}
	write(t, filepath.Join(data, "exec.out"), "")
	write(t, filepath.Join(data, "exec.code"), "0")
	if _, err := New(bin, "m", "", env(nil)).Run(context.Background(), llm.Request{}); err == nil {
		t.Fatal("a run with no completed turn must fail")
	}
}

const rlOK = `{"id":2,"result":{"ordinaryUsageAllowed":true,"rateLimits":{"limitId":"codex","primary":{"usedPercent":23,"windowDurationMins":300,"resetsAt":1797809364},"secondary":{"usedPercent":93,"windowDurationMins":10080,"resetsAt":1798396164},"rateLimitReachedType":null},"accountId":"private"}}
`

func TestQuotaFromAppServer(t *testing.T) {
	bin, data := fakeCodex(t)
	write(t, filepath.Join(data, "rl.json"), rlOK)
	q, err := New(bin, "m", "", env(nil)).Quota(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if q.Source != "codex_app_server" || len(q.Windows) != 2 || q.Windows[0].Name != "primary" || q.Windows[0].UsedPercent != 23 || q.Windows[1].UsedPercent != 93 {
		t.Fatalf("q = %+v", q)
	}
	if reason, over := q.Over(90); !over || !strings.Contains(reason, "secondary") {
		t.Errorf("over = %q %v", reason, over)
	}
	if _, over := q.Over(95); over {
		t.Error("93% is under 95")
	}
	rpc := read(t, filepath.Join(data, "rpc"))
	if !strings.Contains(rpc, "account/rateLimits/read") || strings.Contains(rpc, "Consume") || strings.Contains(rpc, "consume") {
		t.Errorf("rpc calls = %q", rpc)
	}
}

func TestQuotaReachedIsReported(t *testing.T) {
	bin, data := fakeCodex(t)
	write(t, filepath.Join(data, "rl.json"), `{"id":2,"result":{"rateLimits":{"primary":{"usedPercent":10},"rateLimitReachedType":"rate_limit_reached"}}}`+"\n")
	q, err := New(bin, "m", "", env(nil)).Quota(context.Background())
	if err != nil || !q.Reached {
		t.Fatalf("q = %+v err = %v", q, err)
	}
	if _, over := q.Over(90); !over {
		t.Error("a reached limit is over any threshold")
	}
}

func sessionLog(t *testing.T, home string, lines ...string) {
	t.Helper()
	dir := filepath.Join(home, ".codex", "sessions", "2026", "12", "20")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dir, "rollout-2026-12-20T10-00-00-abc.jsonl"), strings.Join(lines, "\n")+"\n")
}

func TestQuotaFallsBackToSessionLogOnlyForTheRateLimits(t *testing.T) {
	bin, _ := fakeCodex(t) // No rl.json: the app server read fails.
	home := t.TempDir()
	future := time.Now().Add(time.Hour).Unix()
	sessionLog(t, home,
		`{"type":"event_msg","payload":{"type":"user_message","message":"CONFIDENTIAL TEXT"}}`,
		`{"type":"event_msg","payload":{"type":"token_count","rate_limits":{"primary":{"used_percent":95.0,"window_minutes":300,"resets_at":`+itoa(future)+`},"secondary":{"used_percent":4.0,"window_minutes":10080,"resets_at":`+itoa(future)+`}}}}`,
		`{"type":"event_msg","payload":{"type":"agent_message","message":"MORE CONFIDENTIAL"}}`)
	q, err := New(bin, "m", "", env(map[string]string{"HOME": home})).Quota(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if q.Source != "codex_session_log" || len(q.Windows) != 2 || q.Windows[0].UsedPercent != 95 {
		t.Fatalf("q = %+v", q)
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

func TestQuotaUnknownWhenNothingIsReadable(t *testing.T) {
	bin, _ := fakeCodex(t)
	home := t.TempDir() // No sessions.
	if _, err := New(bin, "m", "", env(map[string]string{"HOME": home})).Quota(context.Background()); !errors.Is(err, llm.ErrQuotaUnknown) {
		t.Fatalf("err = %v", err)
	}
	// A log snapshot whose windows have all reset says nothing about now.
	sessionLog(t, home, `{"payload":{"rate_limits":{"primary":{"used_percent":99.0,"window_minutes":300,"resets_at":1000}}}}`)
	if _, err := New(bin, "m", "", env(map[string]string{"HOME": home})).Quota(context.Background()); !errors.Is(err, llm.ErrQuotaUnknown) {
		t.Fatalf("stale log: err = %v", err)
	}
}

func TestRefusesAnythingButAChatGPTLogin(t *testing.T) {
	for name, out := range map[string]string{
		"api key":       "Logged in using an API key - sk-abc123\n",
		"not logged in": "Not logged in\n",
		"empty":         "",
		"unknown":       "Logged in using something new\n",
		"substring":     "Logged in using ChatGPT (enterprise sso)\n",
	} {
		t.Run(name, func(t *testing.T) {
			bin, data := fakeCodex(t)
			write(t, filepath.Join(data, "exec.out"), okOut)
			write(t, filepath.Join(data, "login.out"), out)
			_, err := New(bin, "m", "", env(nil)).Run(context.Background(), llm.Request{})
			if !errors.Is(err, ErrAPIBilling) {
				t.Fatalf("err = %v", err)
			}
			if _, serr := os.Stat(filepath.Join(data, "argv")); serr == nil {
				t.Error("the model call must not run")
			}
		})
	}
	bin, data := fakeCodex(t)
	write(t, filepath.Join(data, "exec.out"), okOut)
	write(t, filepath.Join(data, "login.code"), "1") // Output says ChatGPT but the command failed.
	if _, err := New(bin, "m", "", env(nil)).Run(context.Background(), llm.Request{}); !errors.Is(err, ErrAPIBilling) {
		t.Fatalf("failed status: %v", err)
	}
}

// The login is checked before every call: after a change from a ChatGPT login
// the next call is refused and is not a plan call.
func TestLoginIsCheckedBeforeEveryCall(t *testing.T) {
	bin, data := fakeCodex(t)
	write(t, filepath.Join(data, "exec.out"), okOut)
	a := New(bin, "m", "", env(map[string]string{"OPENAI_API_KEY": "sk-secret"}))
	if res, err := a.Run(context.Background(), llm.Request{}); err != nil || res.Billing != llm.BillingPlan {
		t.Fatalf("first call: %+v %v", res, err)
	}
	write(t, filepath.Join(data, "login.out"), "Logged in using an API key - sk-abc\n")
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
	if n := strings.Count(read(t, filepath.Join(data, "login_calls")), "login status"); n != 2 {
		t.Errorf("login status ran %d times, want 2", n)
	}
}

func TestErrorTextIsRedacted(t *testing.T) {
	bin, data := fakeCodex(t)
	write(t, filepath.Join(data, "exec.out"), `{"type":"turn.failed","error":{"message":"bad request OPENAI_API_KEY=sk-live-abcdef123456 Authorization: Bearer abcdef123456789"}}`+"\n")
	write(t, filepath.Join(data, "exec.code"), "1")
	_, err := New(bin, "m", "", env(nil)).Run(context.Background(), llm.Request{})
	if err == nil || strings.Contains(err.Error(), "abcdef") || strings.Contains(err.Error(), "sk-live") {
		t.Fatalf("err = %v", err)
	}
}

func TestAppServerErrorTextIsRedactedAtTheSource(t *testing.T) {
	bin, data := fakeCodex(t)
	write(t, filepath.Join(data, "rl.json"), `{"id":2,"error":{"message":"denied OPENAI_API_KEY=sk-live-abcdef123456 Bearer abcdef123456789"}}`+"\n")
	_, err := New(bin, "m", "", env(nil)).Quota(context.Background())
	if !errors.Is(err, llm.ErrQuotaUnknown) || strings.Contains(err.Error(), "abcdef") || strings.Contains(err.Error(), "sk-live") {
		t.Fatalf("err = %v", err)
	}
}

func TestSessionLogScanSpansRecentFilesNewestFirstAndIgnoresOldOnes(t *testing.T) {
	bin, _ := fakeCodex(t)
	home := t.TempDir()
	root := filepath.Join(home, ".codex", "sessions", "2026", "12", "20")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(time.Hour).Unix()
	snap := func(used string) string {
		return `{"payload":{"rate_limits":{"primary":{"used_percent":` + used + `,"window_minutes":300,"resets_at":` + itoa(future) + `}}}}` + "\n"
	}
	put := func(name, content string, age time.Duration) {
		p := filepath.Join(root, name)
		write(t, p, content)
		at := time.Now().Add(-age)
		if err := os.Chtimes(p, at, at); err != nil {
			t.Fatal(err)
		}
	}
	// Newest file: a session with no snapshot, which must not hide the one before.
	put("rollout-c.jsonl", `{"payload":{"type":"user_message","message":"CONFIDENTIAL"}}`+"\n", time.Minute)
	put("rollout-b.jsonl", snap("12.0")+snap("77.0"), time.Hour) // Its last snapshot wins.
	put("rollout-a.jsonl", snap("5.0"), 2*time.Hour)
	put("rollout-old.jsonl", snap("99.0"), 30*24*time.Hour) // Too old to be considered.
	q, err := New(bin, "m", "", env(map[string]string{"HOME": home})).Quota(context.Background())
	if err != nil || q.Source != "codex_session_log" || q.Windows[0].UsedPercent != 77 {
		t.Fatalf("q = %+v err = %v", q, err)
	}
	// Only the old file left: unknown.
	for _, n := range []string{"rollout-a.jsonl", "rollout-b.jsonl", "rollout-c.jsonl"} {
		_ = os.Remove(filepath.Join(root, n))
	}
	if _, err := New(bin, "m", "", env(map[string]string{"HOME": home})).Quota(context.Background()); !errors.Is(err, llm.ErrQuotaUnknown) {
		t.Fatalf("err = %v", err)
	}
}

// An older session written to more recently must not supply its older
// snapshot: the newest snapshot by event timestamp wins across files.
func TestSessionLogSnapshotIsChosenByEventTimeNotFileTime(t *testing.T) {
	bin, _ := fakeCodex(t)
	home := t.TempDir()
	root := filepath.Join(home, ".codex", "sessions", "2026", "12", "20")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(time.Hour).Unix()
	snap := func(at time.Time, used string) string {
		return `{"timestamp":"` + at.UTC().Format(time.RFC3339Nano) + `","payload":{"rate_limits":{"primary":{"used_percent":` + used +
			`,"window_minutes":300,"resets_at":` + itoa(future) + `}}}}` + "\n"
	}
	put := func(name, content string, age time.Duration) {
		p := filepath.Join(root, name)
		write(t, p, content)
		at := time.Now().Add(-age)
		if err := os.Chtimes(p, at, at); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now()
	// Modified most recently, but its last snapshot is two hours old.
	put("rollout-old-session.jsonl", snap(now.Add(-2*time.Hour), "10.0")+`{"payload":{"type":"agent_message"}}`+"\n", time.Minute)
	// Modified earlier, with the newest snapshot.
	put("rollout-new-session.jsonl", snap(now.Add(-10*time.Minute), "93.0"), 5*time.Minute)
	// No timestamp at all: ranks below any timestamped snapshot.
	put("rollout-undated.jsonl", `{"payload":{"rate_limits":{"primary":{"used_percent":1.0,"window_minutes":300,"resets_at":`+itoa(future)+`}}}}`+"\n", 0)
	q, err := New(bin, "m", "", env(map[string]string{"HOME": home})).Quota(context.Background())
	if err != nil || q.Source != "codex_session_log" || q.Windows[0].UsedPercent != 93 {
		t.Fatalf("q = %+v err = %v", q, err)
	}
	if _, over := q.Over(90); !over {
		t.Error("the newest snapshot is over the threshold")
	}
}

// The exact command line of both modes: the default is what the model runtime
// has always run.
func TestRunArgv(t *testing.T) {
	bin, data := fakeCodex(t)
	write(t, filepath.Join(data, "exec.out"), okOut)
	repo := t.TempDir()
	base := `exec -m m -s read-only -c web_search="disabled" -c sandbox_workspace_write.network_access=false --ephemeral --skip-git-repo-check --ignore-user-config --ignore-rules --color never --json`
	free := ` -c approval_policy="never" --no-subagents`
	for _, f := range []string{"shell_tool", "unified_exec", "code_mode_host", "apps", "plugins", "browser_use", "browser_use_external",
		"computer_use", "image_generation", "multi_agent", "view_image", "hooks", "goals", "sleep_tool", "tool_suggest"} {
		free += " --disable " + f
	}
	for _, toolFree := range []bool{false, true} {
		a := New(bin, "m", repo, env(nil))
		a.ToolFree = toolFree
		if _, err := a.Run(context.Background(), llm.Request{}); err != nil {
			t.Fatal(err)
		}
		want := base
		if toolFree {
			want += free
		}
		want += " -C " + repo + " -\n"
		if got := read(t, filepath.Join(data, "argv")); got != want {
			t.Errorf("tool-free %t: argv\n got %q\nwant %q", toolFree, got, want)
		}
	}
}

func TestToolFreeRefuses(t *testing.T) {
	const codeModeItem = `{"type":"item.completed","item":{"id":"item_0","type":"error","message":"Code Mode is unavailable because code-mode host is disabled. Code mode will fail closed; enable features.code_mode_host and install codex-code-mode-host.","severity":"warning"}}` + "\n"
	const reasoning = `{"type":"item.completed","item":{"type":"reasoning","text":"hm"}}` + "\n"
	for _, tt := range []struct {
		name, out string
		refused   bool
	}{
		{"messages and reasoning", reasoning + okOut, false},
		{"blank lines", "\n" + okOut + "\n", false},
		{"command", `{"type":"item.completed","item":{"type":"command_execution","command":"ls"}}` + "\n" + okOut, true},
		{"started only", `{"type":"item.started","item":{"type":"mcp_tool_call"}}` + "\n" + okOut, true},
		{"code mode warning", codeModeItem + okOut, false}, // As every real ToolFree run prints it.
		{"unknown event", `{"type":"tool.called"}` + "\n" + okOut, true},
		{"null event type", `{"type":null}` + "\n" + okOut, true},
		{"number event type", `{"type":1}` + "\n" + okOut, true},
		{"no event type", `{}` + "\n" + okOut, true},
		{"item on a turn event", `{"type":"turn.started","item":{"type":"reasoning"}}` + "\n" + okOut, true},
		{"every known event", `{"type":"thread.started"}` + "\n" + `{"type":"turn.started"}` + "\n" +
			`{"type":"item.started","item":{"type":"reasoning"}}` + "\n" + `{"type":"item.updated","item":{"type":"reasoning"}}` + "\n" + okOut, false},
		{"tool use after an error item", `{"type":"item.completed","item":{"type":"error","message":"usage limit reached"}}` + "\n" +
			`{"type":"item.completed","item":{"type":"web_search"}}` + "\n" + okOut, true},
		{"item without a type", `{"type":"item.completed","item":{}}` + "\n" + okOut, true},
		{"item event without an item", `{"type":"item.completed"}` + "\n" + okOut, true},
		{"not JSON", "warning: something\n" + okOut, true},
		{"not an object", "[1]\n" + okOut, true},
		{"a key twice", `{"type":"item.completed","item":{"type":"command_execution","type":"reasoning"}}` + "\n" + okOut, true},
		// Refusal comes before a reported limit, so it is never a fallback.
		{"with a limit", `{"type":"item.completed","item":{"type":"web_search"}}` + "\n" + `{"type":"turn.failed","error":{"message":"usage limit reached"}}` + "\n", true},
		{"truncated", okOut + strings.Repeat(`{"type":"turn.started","pad":"`+strings.Repeat("a", 1000)+`"}`+"\n", outputLimit/1000+1), true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			bin, data := fakeCodex(t)
			write(t, filepath.Join(data, "exec.out"), tt.out)
			a := New(bin, "m", "", env(map[string]string{"PATH": "/usr/bin:/bin"}))
			a.ToolFree = true
			res, err := a.Run(context.Background(), llm.Request{})
			if !tt.refused {
				if err != nil || res.Text != "hello" {
					t.Fatalf("res = %+v, err = %v", res, err)
				}
				return
			}
			if !errors.Is(err, ErrToolUse) || !errors.Is(err, llm.ErrRefused) || errors.Is(err, llm.ErrQuota) || res.Text != "" {
				t.Fatalf("res = %+v, err = %v", res, err)
			}
		})
	}
}

// An error item is a failed run, not tool use, even if a message follows.
func TestToolFreeErrorItem(t *testing.T) {
	item := func(message, severity string) string {
		return `{"type":"item.completed","item":{"type":"error","message":"` + message + `","severity":"` + severity + `"}}` + "\n"
	}
	generic := `{"type":"turn.failed","error":{"message":"boom"}}` + "\n"
	for _, tt := range []struct {
		name, out, message string
		quota              bool
	}{
		{"error", item("something broke", "error") + okOut, "something broke", false},
		{"other warning", item("rerouted", "warning") + okOut, "rerouted", false},
		{"the known message as an error", item(codeModeOff, "error") + okOut, codeModeOff, false},
		{"no message", `{"type":"item.completed","item":{"type":"error"}}` + "\n" + okOut, "reported an error", false},
		{"quota", item("usage limit reached", "error") + okOut, "usage limit", true},
		{"quota beside another failure", item("usage limit reached", "error") + generic, "usage limit", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			bin, data := fakeCodex(t)
			write(t, filepath.Join(data, "exec.out"), tt.out)
			a := New(bin, "m", "", env(map[string]string{"PATH": "/usr/bin:/bin"}))
			a.ToolFree = true
			res, err := a.Run(context.Background(), llm.Request{})
			if err == nil || !strings.Contains(err.Error(), tt.message) || errors.Is(err, llm.ErrRefused) ||
				errors.Is(err, llm.ErrQuota) != tt.quota || res.Text != "" {
				t.Fatalf("res = %+v, err = %v", res, err)
			}
		})
	}
}

// By default tool use in the output is not looked for.
func TestDefaultModeAcceptsOtherItems(t *testing.T) {
	bin, data := fakeCodex(t)
	write(t, filepath.Join(data, "exec.out"), "noise\n"+`{"type":"item.completed","item":{"type":"command_execution"}}`+"\n"+okOut)
	res, err := New(bin, "m", "", env(map[string]string{"PATH": "/usr/bin:/bin"})).Run(context.Background(), llm.Request{})
	if err != nil || res.Text != "hello" {
		t.Fatalf("res = %+v, err = %v", res, err)
	}
}

func TestWhichRefusalsMayPass(t *testing.T) {
	const partial = `{"type":"item.comp`
	const tool = `{"type":"item.completed","item":{"type":"command_execution"}}` + "\n"
	const message = `{"type":"item.completed","item":{"type":"agent_message","text":"hi"}}` + "\n"
	for name, tt := range map[string]struct {
		out, code string
		mayPass   bool
	}{
		"cut":                 {message + partial + "\n\n", "137", true},
		"cut at once":         {partial, "125", true},
		"cut, tool use":       {tool + partial, "137", false},
		"cut, unknown event":  {`{"type":"tool.called"}` + "\n" + partial, "137", false},
		"cut, bad earlier":    {"warning\n" + message + partial, "137", false},
		"cut, last is tool":   {message + tool, "137", false},
		"cut, key twice":      {message + `{"type":"error","type":"error"}`, "137", false},
		"failed by itself":    {message + partial, "1", true},
		"not cut, successful": {message + partial, "0", false},
	} {
		bin, data := fakeCodex(t)
		write(t, filepath.Join(data, "exec.out"), tt.out)
		write(t, filepath.Join(data, "exec.code"), tt.code)
		a := New(bin, "m", "", env(map[string]string{"PATH": "/usr/bin:/bin"}))
		a.ToolFree = true
		_, err := a.Run(context.Background(), llm.Request{})
		if !errors.Is(err, ErrToolUse) || errors.Is(err, llm.ErrMayPass) != tt.mayPass {
			t.Errorf("%s: may pass %t: %v", name, errors.Is(err, llm.ErrMayPass), err)
		}
	}
	bin, data := fakeCodex(t)
	write(t, filepath.Join(data, "login.out"), "Logged in using an API key\n")
	_, err := New(bin, "m", "", env(map[string]string{"PATH": "/usr/bin:/bin"})).Run(context.Background(), llm.Request{})
	if !errors.Is(err, ErrAPIBilling) || !errors.Is(err, llm.ErrMayPass) {
		t.Errorf("login: %v", err)
	}
}
