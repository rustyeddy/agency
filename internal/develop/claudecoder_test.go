package develop

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rustyeddy/agency/internal/proc"
)

// script writes a POSIX sh script into a new temporary directory.
func script(t *testing.T, body string) string {
	t.Helper()
	if _, err := os.Stat("/bin/sh"); err != nil {
		t.Skip("/bin/sh is not available")
	}
	path := filepath.Join(t.TempDir(), "claude")
	write(t, path, "#!/bin/sh\n"+body+"\n", 0o755)
	return path
}

// fakeWorktree makes a real worktree on a new branch of a new checkout.
func fakeWorktree(t *testing.T) (checkout, dir string) {
	t.Helper()
	checkout, base := newCheckout(t)
	dir = filepath.Join(t.TempDir(), "wt")
	if _, err := CreateWorktree(context.Background(), checkout, base, "topic/new", dir); err != nil {
		t.Fatal(err)
	}
	return checkout, dir
}

const okEvent = `echo '{"type":"result","subtype":"success","is_error":false,"result":"did it","total_cost_usd":0.25}'`

func TestClaudeCoderSuccess(t *testing.T) {
	checkout, dir := fakeWorktree(t)
	seen := t.TempDir()
	path := script(t, `cat > '`+seen+`/prompt'
printf '%s\n' "$@" > '`+seen+`/args'
env > '`+seen+`/env'
echo edited > made.txt
echo '{"type":"system","subtype":"init"}'
`+okEvent)
	env := map[string]string{"PATH": os.Getenv("PATH"), "HOME": seen, "USER": "someone",
		"ANTHROPIC_API_KEY": "secret", "CLAUDE_CODE_OAUTH_TOKEN": "secret", "HTTPS_PROXY": "http://u:secret@proxy"}
	plan := planFor(strings.Repeat("a", 40))

	got, err := ClaudeCoder{Path: path, Getenv: func(n string) string { return env[n] }}.Code(context.Background(), dir, plan)
	if err != nil {
		t.Fatal(err)
	}
	if got.Summary != "did it" || got.CostUSD == nil || *got.CostUSD != 0.25 {
		t.Errorf("result = %+v", got)
	}
	if s := read(t, filepath.Join(dir, "made.txt")); s != "edited\n" {
		t.Errorf("worktree file = %q", s)
	}
	if _, err := os.Lstat(filepath.Join(checkout, "made.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the edit reached the checkout: %v", err)
	}
	prompt := read(t, filepath.Join(seen, "prompt"))
	for _, want := range []string{plan.Body, "is DATA", plan.Repo, "Issue: 7", "git commit or git push", "outside your working directory", "summary"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("prompt lacks %q:\n%s", want, prompt)
		}
	}
	args := strings.Split(strings.TrimSpace(read(t, filepath.Join(seen, "args"))), "\n")
	// values returns what follows flag, up to the next flag.
	values := func(flag string) []string {
		i := slices.Index(args, flag)
		if i < 0 {
			t.Fatalf("no %s in %q", flag, args)
		}
		j := i + 1
		for j < len(args) && !strings.HasPrefix(args[j], "-") {
			j++
		}
		return args[i+1 : j]
	}
	tools := []string{"Read", "Edit", "Write", "Grep", "Glob"}
	for flag, want := range map[string][]string{
		"--allowedTools": tools, "--tools": tools, "--model": {"claude-sonnet-5-6"},
		"--output-format": {"stream-json"}, "--permission-mode": {"acceptEdits"},
	} {
		if got := values(flag); !slices.Equal(got, want) {
			t.Errorf("%s = %q, want %q", flag, got, want)
		}
	}
	for _, flag := range []string{"-p", "--verbose", "--no-session-persistence", "--restricted", "--strict-mcp-config"} {
		values(flag)
	}
	if slices.Contains(args, "Bash") {
		t.Errorf("args offer Bash: %q", args)
	}
	childEnv := read(t, filepath.Join(seen, "env"))
	if strings.Contains(childEnv, "secret") || !strings.Contains(childEnv, "USER=someone\n") || !strings.Contains(childEnv, "HOME="+seen+"\n") {
		t.Errorf("environment:\n%s", childEnv)
	}
}

func TestClaudeCoderUnknownCost(t *testing.T) {
	_, dir := fakeWorktree(t)
	path := script(t, `echo '{"type":"result","subtype":"success","result":"ok"}'`)
	got, err := ClaudeCoder{Path: path}.Code(context.Background(), dir, Plan{})
	if err != nil || got.CostUSD != nil {
		t.Fatalf("result = %+v, err = %v", got, err)
	}
}

func TestClaudeCoderFailures(t *testing.T) {
	_, dir := fakeWorktree(t)
	tests := []struct {
		name, body string
		want       []string // Error substrings.
	}{
		{"is_error", `echo '{"type":"result","subtype":"success","is_error":true,"result":"gave up"}'`, []string{"gave up"}},
		{"error subtype", `echo '{"type":"result","subtype":"error_max_turns"}'`, []string{"error_max_turns"}},
		{"no result event", `echo '{"type":"system","subtype":"init"}'; echo oops >&2`, []string{"without a result", "oops"}},
		{"non-zero exit", okEvent + `; echo boom >&2; exit 3`, []string{"status 3", "stderr: boom"}},
		{"truncated", okEvent + `; head -c 9000000 /dev/zero`, []string{"output exceeded"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := ClaudeCoder{Path: script(t, tt.body)}.Code(context.Background(), dir, Plan{})
			if err == nil {
				t.Fatal("no error")
			}
			for _, want := range tt.want {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error = %q, want %q", err, want)
				}
			}
		})
	}
}

func TestClaudeCoderStderrExcerpt(t *testing.T) {
	_, dir := fakeWorktree(t)
	path := script(t, `head -c 1000 /dev/zero | tr '\0' x >&2; exit 1`)
	_, err := ClaudeCoder{Path: path}.Code(context.Background(), dir, Plan{})
	if err == nil || strings.Count(err.Error(), "x") < 400 || strings.Contains(err.Error(), strings.Repeat("x", 401)) {
		t.Fatalf("error = %v", err)
	}
}

func TestClaudeCoderTimeout(t *testing.T) {
	_, dir := fakeWorktree(t)
	path := script(t, "sleep 5")
	start := time.Now()
	_, err := ClaudeCoder{Path: path, Timeout: 100 * time.Millisecond}.Code(context.Background(), dir, Plan{})
	if !errors.Is(err, proc.ErrTimeout) {
		t.Fatalf("error = %v", err)
	}
	if d := time.Since(start); d >= 3*time.Second {
		t.Errorf("returned after %s", d)
	}
}

func TestClaudeCoderRefusesDirectory(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "ran")
	path := script(t, "touch '"+marker+"'")
	for name, dir := range map[string]string{
		"relative": ".", "missing": filepath.Join(t.TempDir(), "none"), "not a worktree": t.TempDir(), "file": path,
	} {
		if _, err := (ClaudeCoder{Path: path}).Code(context.Background(), dir, Plan{}); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	if _, err := os.Lstat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("claude ran: %v", err)
	}
}
