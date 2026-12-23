package develop

import (
	"context"
	"errors"
	"maps"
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
	if _, err := os.Stat("/proc/self/environ"); err != nil {
		t.Skip("/proc is not available")
	}
	checkout, dir := fakeWorktree(t)
	seen := t.TempDir()
	path := script(t, `cat > '`+seen+`/prompt'
printf '%s\n' "$@" > '`+seen+`/args'
cat /proc/$$/environ > '`+seen+`/env'
echo edited > made.txt
echo '{"type":"system","subtype":"init"}'
`+okEvent)
	allowed := map[string]string{"PATH": os.Getenv("PATH"), "HOME": seen, "USER": "someone",
		"LOGNAME": "someone", "CLAUDE_CONFIG_DIR": seen}
	env := map[string]string{"HTTPS_PROXY": "http://u:secret@proxy"}
	maps.Copy(env, allowed)
	for _, name := range credentialNames {
		env[name] = "secret"
	}
	plan := planFor(strings.Repeat("a", 40))

	got, err := ClaudeCoder{Host: true, Path: path, Getenv: func(n string) string { return env[n] }}.Code(context.Background(), dir, plan)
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
	for _, flag := range []string{"-p", "--verbose", "--no-session-persistence", "--restricted", "--strict-mcp-config", "--disable-slash-commands"} {
		if got := values(flag); len(got) != 0 {
			t.Errorf("%s is followed by %q", flag, got)
		}
	}
	if slices.Contains(args, "Bash") {
		t.Errorf("args offer Bash: %q", args)
	}
	assertEnv(t, filepath.Join(seen, "env"), allowed)
}

var credentialNames = []string{"GH_TOKEN", "GITHUB_TOKEN", "SSH_AUTH_SOCK", "ANTHROPIC_API_KEY", "CLAUDE_CODE_OAUTH_TOKEN"}

// assertEnv fails unless the /proc environ copy at path holds exactly want.
func assertEnv(t *testing.T, path string, want map[string]string) {
	t.Helper()
	got := map[string]string{}
	for entry := range strings.SplitSeq(strings.TrimSuffix(read(t, path), "\x00"), "\x00") {
		name, value, _ := strings.Cut(entry, "=")
		got[name] = value
	}
	if !maps.Equal(got, want) {
		t.Errorf("environment = %q, want %q", got, want)
	}
}

func TestClaudeCoderHostToken(t *testing.T) {
	if _, err := os.Stat("/proc/self/environ"); err != nil {
		t.Skip("/proc is not available")
	}
	_, dir := fakeWorktree(t)
	seen := t.TempDir()
	path := script(t, `printf '%s\n' "$@" > '`+seen+`/args'
cat /proc/$$/environ > '`+seen+`/env'
`+okEvent)
	env := map[string]string{"HOME": seen, "MY_TOKEN": "tok-value", "ANTHROPIC_API_KEY": "secret",
		"CLAUDE_CODE_OAUTH_TOKEN": "inherited"}
	_, err := ClaudeCoder{Host: true, Path: path, TokenEnv: "MY_TOKEN",
		Getenv: func(n string) string { return env[n] }}.Code(context.Background(), dir, Plan{})
	if err != nil {
		t.Fatal(err)
	}
	if args := read(t, filepath.Join(seen, "args")); strings.Contains(args, "tok-value") {
		t.Errorf("token on the command line:\n%s", args)
	}
	assertEnv(t, filepath.Join(seen, "env"), map[string]string{"HOME": seen, "CLAUDE_CODE_OAUTH_TOKEN": "tok-value"})
}

func TestClaudeCoderUnknownCost(t *testing.T) {
	_, dir := fakeWorktree(t)
	path := script(t, `echo '{"type":"result","subtype":"success","is_error":false,"result":"ok"}'`)
	got, err := ClaudeCoder{Host: true, Path: path}.Code(context.Background(), dir, Plan{})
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
			_, err := ClaudeCoder{Host: true, Path: script(t, tt.body)}.Code(context.Background(), dir, Plan{})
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

func TestClaudeCoderResultEvents(t *testing.T) {
	_, dir := fakeWorktree(t)
	const ok = `"type":"result","subtype":"success","is_error":false`
	line := func(s string) string { return "echo '" + s + "'\n" }
	tests := []struct {
		name, body string
		want       string   // Error substring; empty means success.
		cost       *float64 // Expected on success.
	}{
		{"two results", okEvent + "\n" + okEvent, "2 result events", nil},
		{"error then success", line(`{"type":"result","subtype":"error_max_turns","is_error":true}`) + okEvent, "2 result events", nil},
		{"is_error absent", line(`{"type":"result","subtype":"success"}`), "no is_error", nil},
		{"is_error null", line(`{"type":"result","subtype":"success","is_error":null}`), "no is_error", nil},
		{"is_error not a bool", line(`{"type":"result","subtype":"success","is_error":"no"}`), "bad is_error", nil},
		{"subtype absent", line(`{"type":"result","is_error":false}`), "no subtype", nil},
		{"result not a string", line(`{` + ok + `,"result":7}`), "bad result", nil},
		{"cut-off after success", okEvent + "\n" + line(`{"type":"result","subtype":"succ`), "malformed result", nil},
		{"cut-off alone", line(`{"type": "result",`), "malformed result", nil},
		{"other case key", line(`{"Type":"result","subtype":"success","is_error":false}`), "without a result", nil},
		{"other noise", line("not json") + okEvent, "", usd(0.25)},
		{"cost string", line(`{` + ok + `,"total_cost_usd":"1.5"}`), "", nil},
		{"cost null", line(`{` + ok + `,"total_cost_usd":null}`), "", nil},
		{"cost overflow", line(`{` + ok + `,"total_cost_usd":1e999}`), "", nil},
		{"cost negative", line(`{` + ok + `,"total_cost_usd":-1}`), "", nil},
		{"cost zero", line(`{` + ok + `,"total_cost_usd":0}`), "", usd(0)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ClaudeCoder{Host: true, Path: script(t, tt.body)}.Code(context.Background(), dir, Plan{})
			if tt.want != "" {
				if err == nil || !strings.Contains(err.Error(), tt.want) {
					t.Fatalf("error = %v, want %q", err, tt.want)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if (got.CostUSD == nil) != (tt.cost == nil) || tt.cost != nil && *got.CostUSD != *tt.cost {
				t.Errorf("cost = %v, want %v", got.CostUSD, tt.cost)
			}
		})
	}
}

func TestClaudeCoderStderrExcerpt(t *testing.T) {
	_, dir := fakeWorktree(t)
	path := script(t, `head -c 1000 /dev/zero | tr '\0' x >&2; exit 1`)
	_, err := ClaudeCoder{Host: true, Path: path}.Code(context.Background(), dir, Plan{})
	if err == nil || strings.Count(err.Error(), "x") < 400 || strings.Contains(err.Error(), strings.Repeat("x", 401)) {
		t.Fatalf("error = %v", err)
	}
}

func TestClaudeCoderTimeout(t *testing.T) {
	_, dir := fakeWorktree(t)
	path := script(t, "sleep 5")
	start := time.Now()
	_, err := ClaudeCoder{Host: true, Path: path, Timeout: 100 * time.Millisecond}.Code(context.Background(), dir, Plan{})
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
	dirs := refusedDirs(t)
	dirs["file"] = path
	for name, dir := range dirs {
		if _, err := (ClaudeCoder{Host: true, Path: path}).Code(context.Background(), dir, Plan{}); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	if _, err := os.Lstat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("claude ran: %v", err)
	}
}

// refusedDirs are directories that are not the root of a linked worktree.
func refusedDirs(t *testing.T) map[string]string {
	t.Helper()
	checkout, linked := fakeWorktree(t)
	junk, copied, sub := t.TempDir(), t.TempDir(), filepath.Join(linked, "sub")
	write(t, filepath.Join(junk, ".git"), "gitdir: /nonexistent\n", 0o644)
	write(t, filepath.Join(copied, ".git"), read(t, filepath.Join(linked, ".git")), 0o644)
	pointed := t.TempDir()
	write(t, filepath.Join(pointed, ".git"), "gitdir: "+filepath.Join(checkout, ".git")+"\n", 0o644)
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	return map[string]string{
		"relative": ".", "missing": filepath.Join(t.TempDir(), "none"), "plain directory": t.TempDir(),
		"primary checkout": checkout, "junk .git file": junk, "copied .git file": copied,
		".git file naming a primary": pointed, "worktree subdirectory": sub,
	}
}

func TestRequireWorktreeAcceptsLinked(t *testing.T) {
	_, dir := fakeWorktree(t)
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{dir, link} {
		if err := requireWorktree(context.Background(), d); err != nil {
			t.Errorf("%s: %v", d, err)
		}
	}
}

func usd(v float64) *float64 { return &v }
