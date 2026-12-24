//go:build unix

package develop

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rustyeddy/agency/internal/llm"
	"github.com/rustyeddy/agency/internal/llm/claudecode"
)

type fixedPrice Price

func (p fixedPrice) Price(context.Context, string) (Price, error) { return Price(p), nil }

// sonnetPrice makes the worst request cost $0.58.
var sonnetPrice = fixedPrice{Input: 2.5e-6, Output: 1e-5}

const (
	paidInit   = `{"type":"system","subtype":"init","apiKeySource":"none","tools":["Read","Edit","Write","Grep","Glob"]}`
	paidResult = `{"type":"result","subtype":"success","is_error":false,"result":"did it","total_cost_usd":0.25,` +
		`"modelUsage":{"anthropic/claude-sonnet-5.6":{"contextWindow":200000}}}`
	budgetResult = `{"type":"result","subtype":"error_max_budget_usd","is_error":true,"total_cost_usd":0.6,` +
		`"modelUsage":{"anthropic/claude-sonnet-5.6":{"contextWindow":200000}}}`
)

func paidEvents(result string) string {
	return "echo '" + paidInit + "'\necho '" + rateEvent + "'\necho '" + result + "'"
}

func TestOpenRouterCoder(t *testing.T) {
	_, dir := fakeWorktree(t)
	_, claude, binary := fakeLogin(t)
	const key = "or-very-secret-key"
	seenKey := filepath.Join(t.TempDir(), "key")
	podman, seen := fakePodman(t, `printf '%s|%s' "$ANTHROPIC_AUTH_TOKEN" "$CLAUDE_CODE_OAUTH_TOKEN" > '`+seenKey+`'
`+paidEvents(paidResult))
	env := map[string]string{"OR_KEY": key, "CLAUDE_CODE_OAUTH_TOKEN": "plan-token"}
	c := &OpenRouterCoder{Path: claude, PodmanPath: podman, KeyEnv: "OR_KEY", Prices: sonnetPrice,
		Getenv: func(n string) string { return env[n] }}

	q, err := c.QuoteCode(context.Background(), Task{})
	if err != nil || q.Expected != 0.10 || q.Least < 0.6799999 || q.Least > 0.6800001 {
		t.Fatalf("quote = %+v, %v", q, err)
	}
	got, err := c.CodePaid(context.Background(), dir, Task{Partial: true}, Room{Left: 1, Ceiling: 1.1})
	if err != nil {
		t.Fatal(err)
	}
	if got.Summary != "did it" || got.Billing != llm.BillingMetered || got.CostUSD == nil || *got.CostUSD != 0.25 {
		t.Errorf("result = %+v", got)
	}
	// The CLI's output names no model that answered.
	if got.Model != PaidCoderModel || got.Served != "" {
		t.Errorf("models %q %q", got.Model, got.Served)
	}
	if s := read(t, seenKey); s != key+"|" {
		t.Errorf("podman's environment held %q", s)
	}
	if raw := read(t, filepath.Join(seen, "run")); strings.Contains(raw, key) || strings.Contains(raw, ".credentials.json") ||
		strings.Contains(raw, "CLAUDE_CODE_OAUTH_TOKEN") {
		t.Errorf("command line:\n%s", raw)
	}
	if !strings.Contains(read(t, filepath.Join(seen, "stdin")), "hold part of the work") {
		t.Error("the coder was not told of partial work")
	}
	tree := realPath(t, dir)
	args, _ := recorded(t, seen, "agency-coder-")
	// min(1 left, 1.1 ceiling - 0.58 worst request).
	assertArgs(t, args, append(runFlags(t, "1830"), "-i", "--tmpfs", "/tmp",
		"--tmpfs", "/home/agency:rw,mode=1777", "--tmpfs", "/home/agency/.claude:rw,mode=1777",
		"--workdir", tree, "-v", tree+":"+tree+":rw", "-v", tree+"/.git:"+tree+"/.git:ro",
		"-v", binary+":/usr/local/bin/claude:ro",
		"--env", "ANTHROPIC_BASE_URL=https://openrouter.ai/api", "--env", "ANTHROPIC_AUTH_TOKEN", "--env", "ANTHROPIC_API_KEY=",
		"--env", "CLAUDE_CODE_MAX_OUTPUT_TOKENS=8000", "--env", "CLAUDE_CODE_DISABLE_1M_CONTEXT=1",
		"--env", "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1", "--env", "ANTHROPIC_DEFAULT_HAIKU_MODEL=anthropic/claude-sonnet-5.6",
		"--env", "HOME=/home/agency", "--env", "CLAUDE_CONFIG_DIR=/home/agency/.claude",
		"docker.io/library/node:24-bookworm-slim", "/usr/local/bin/claude",
		"-p", "--output-format", "stream-json", "--verbose", "--model", "anthropic/claude-sonnet-5.6",
		"--restricted", "--tools=Read,Edit,Write,Grep,Glob", "--allowedTools=Read,Edit,Write,Grep,Glob",
		"--permission-mode", "acceptEdits", "--no-session-persistence", "--disable-slash-commands", "--strict-mcp-config",
		"--max-budget-usd", "0.52"))
}

func TestOpenRouterCoderBudget(t *testing.T) {
	_, dir := fakeWorktree(t)
	_, claude, _ := fakeLogin(t)
	for _, tt := range []struct {
		room Room
		want string // Empty means refused.
	}{
		{Room{Left: 0.3, Ceiling: 5}, "0.3"},
		{Room{Left: 0.1, Ceiling: 0.68}, "0.1"},
		{Room{Left: 0.099, Ceiling: 5}, ""},
		{Room{Left: 5, Ceiling: 0.6799}, ""},
		{Room{Left: 0.1234567891, Ceiling: 5}, "0.123456"},
	} {
		podman, seen := fakePodman(t, paidEvents(paidResult))
		c := &OpenRouterCoder{Path: claude, PodmanPath: podman, KeyEnv: "K", Prices: sonnetPrice,
			Getenv: func(string) string { return "key-value" }}
		_, err := c.CodePaid(context.Background(), dir, Task{}, tt.room)
		if tt.want == "" {
			if !errors.Is(err, errLimit) {
				t.Errorf("%+v: %v", tt.room, err)
			}
			continue
		}
		if err != nil || !strings.HasSuffix(read(t, filepath.Join(seen, "run")), "\n--max-budget-usd\n"+tt.want+"\n") {
			t.Errorf("%+v: %v", tt.room, err)
		}
	}
}

func TestOpenRouterCoderBudgetReachedIsALimit(t *testing.T) {
	_, dir := fakeWorktree(t)
	_, claude, _ := fakeLogin(t)
	podman, _ := fakePodman(t, paidEvents(budgetResult)+"\nexit 1")
	c := &OpenRouterCoder{Path: claude, PodmanPath: podman, KeyEnv: "K", Prices: sonnetPrice,
		Getenv: func(string) string { return "key-value" }}
	got, err := c.CodePaid(context.Background(), dir, Task{}, Room{Left: 1, Ceiling: 1.1})
	if !errors.Is(err, errLimit) || !errors.Is(err, claudecode.ErrBudget) || errors.Is(err, llm.ErrQuota) ||
		got.CostUSD == nil || *got.CostUSD != 0.6 {
		t.Fatalf("%+v %v", got, err)
	}
}

// What fails before a container is started is known to be free, so the run can
// go on later.
func TestOpenRouterCoderNotStartedCostsNothing(t *testing.T) {
	_, dir := fakeWorktree(t)
	_, claude, _ := fakeLogin(t)
	podman, seen := fakePodman(t, paidEvents(paidResult))
	for name, change := range map[string]func(*OpenRouterCoder){
		"no podman": func(c *OpenRouterCoder) { c.PodmanPath = filepath.Join(t.TempDir(), "gone") },
		"no claude": func(c *OpenRouterCoder) { c.Path = filepath.Join(t.TempDir(), "gone") },
		"cut key":   func(c *OpenRouterCoder) { c.Getenv = func(string) string { return "key\nvalue" } },
		"no key":    func(c *OpenRouterCoder) { c.Getenv = func(string) string { return "" } },
	} {
		c := &OpenRouterCoder{Path: claude, PodmanPath: podman, KeyEnv: "K", Prices: sonnetPrice,
			Getenv: func(string) string { return "key-value" }}
		change(c)
		got, err := c.CodePaid(context.Background(), dir, Task{}, Room{Left: 1, Ceiling: 1.1})
		if err == nil || got.CostUSD == nil || *got.CostUSD != 0 {
			t.Errorf("%s: %+v %v", name, got, err)
		}
	}
	if _, err := os.Stat(filepath.Join(seen, "run")); err == nil {
		t.Error("a container was started")
	}
	broken, _ := fakePodman(t, "exit 1")
	c := &OpenRouterCoder{Path: claude, PodmanPath: broken, KeyEnv: "K", Prices: sonnetPrice,
		Getenv: func(string) string { return "key-value" }}
	if got, err := c.CodePaid(context.Background(), dir, Task{}, Room{Left: 1, Ceiling: 1.1}); err == nil || got.CostUSD != nil {
		t.Errorf("started, no output: %+v %v", got, err)
	}
}
