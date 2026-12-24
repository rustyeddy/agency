package develop

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rustyeddy/agency/internal/llm"
	"github.com/rustyeddy/agency/internal/llm/claudecode"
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

// What a subscription session prints: the login `auth status` reports, the init
// and rate-limit events of a call, and its result.
const (
	planAuth  = `{"loggedIn":true,"authMethod":"claude.ai","apiProvider":"firstParty"}`
	initEvent = `{"type":"system","subtype":"init","apiKeySource":"none","tools":["Read","Edit","Write","Grep","Glob"]}`
	rateEvent = `{"type":"rate_limit_event","rate_limit_info":{"status":"allowed","isUsingOverage":false,` +
		`"unifiedWindows":{"five_hour":{"utilization":0.1,"resetsAt":99999999999,"status":"allowed"}}}}`
	planEvents = "echo '" + initEvent + "'\necho '" + rateEvent + "'\n"
	resultLine = `echo '{"type":"result","subtype":"success","is_error":false,"result":"did it","total_cost_usd":0.25}'`
	okEvent    = planEvents + resultLine
	// authReply answers `auth status` as the CLI does: a setup token in the
	// environment is another auth method than a stored login.
	authReply = `if [ -n "$CLAUDE_CODE_OAUTH_TOKEN" ]; then echo '{"loggedIn":true,"authMethod":"oauth_token","apiProvider":"firstParty"}'; ` +
		`else echo '` + planAuth + `'; fi`
)

// claudeScript is a claude that reports a subscription login and then does body.
func claudeScript(t *testing.T, body string) string {
	t.Helper()
	return script(t, "if [ \"$1\" = auth ]; then "+authReply+"; exit 0; fi\n"+body)
}

func TestClaudeCoderSuccess(t *testing.T) {
	if _, err := os.Stat("/proc/self/environ"); err != nil {
		t.Skip("/proc is not available")
	}
	checkout, dir := fakeWorktree(t)
	seen := t.TempDir()
	path := claudeScript(t, `cat > '`+seen+`/prompt'
printf '%s\n' "$@" > '`+seen+`/args'
cat /proc/$$/environ > '`+seen+`/env'
echo edited > made.txt
`+okEvent)
	env := map[string]string{"PATH": os.Getenv("PATH"), "HOME": seen, "CLAUDE_CONFIG_DIR": seen}
	for _, name := range credentialNames {
		env[name] = "secret"
	}
	plan := planFor(strings.Repeat("a", 40))

	got, err := (&ClaudeCoder{Host: true, Path: path, Getenv: func(n string) string { return env[n] }}).Code(context.Background(), dir, Task{Plan: plan})
	if err != nil {
		t.Fatal(err)
	}
	if got.Summary != "did it" || got.CostUSD == nil || *got.CostUSD != 0.25 {
		t.Errorf("result = %+v", got)
	}
	// The CLI's output names no model that answered.
	if got.Model != "claude-sonnet-5-6" || got.Served != "" {
		t.Errorf("models %q %q", got.Model, got.Served)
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
	args := read(t, filepath.Join(seen, "args"))
	for _, want := range []string{"\n--model\nclaude-sonnet-5-6\n", "\n--tools=Read,Edit,Write,Grep,Glob\n",
		"\n--allowedTools=Read,Edit,Write,Grep,Glob\n", "\n--permission-mode\nacceptEdits\n", "\n--restricted\n"} {
		if !strings.Contains(args, want) {
			t.Errorf("args lack %q:\n%s", want, args)
		}
	}
	got2 := read(t, filepath.Join(seen, "env"))
	for _, name := range credentialNames {
		if strings.Contains(got2, name+"=") {
			t.Errorf("the CLI received %s", name)
		}
	}
}

var credentialNames = []string{"GH_TOKEN", "GITHUB_TOKEN", "SSH_AUTH_SOCK", "ANTHROPIC_API_KEY", "CLAUDE_CODE_OAUTH_TOKEN"}

func TestClaudeCoderHostToken(t *testing.T) {
	_, dir := fakeWorktree(t)
	seen := t.TempDir()
	path := claudeScript(t, `printf '%s\n' "$@" > '`+seen+`/args'
printf '%s' "$CLAUDE_CODE_OAUTH_TOKEN" > '`+seen+`/token'
`+okEvent)
	env := map[string]string{"HOME": seen, "MY_TOKEN": "tok-value", "CLAUDE_CODE_OAUTH_TOKEN": "inherited"}
	_, err := (&ClaudeCoder{Host: true, Path: path, TokenEnv: "MY_TOKEN",
		Getenv: func(n string) string { return env[n] }}).Code(context.Background(), dir, Task{})
	if err != nil {
		t.Fatal(err)
	}
	if args := read(t, filepath.Join(seen, "args")); strings.Contains(args, "tok-value") {
		t.Errorf("token on the command line:\n%s", args)
	}
	if got := read(t, filepath.Join(seen, "token")); got != "tok-value" {
		t.Errorf("CLAUDE_CODE_OAUTH_TOKEN = %q", got)
	}
}

func TestClaudeCoderUnknownCost(t *testing.T) {
	_, dir := fakeWorktree(t)
	path := claudeScript(t, planEvents+`echo '{"type":"result","subtype":"success","is_error":false,"result":"ok"}'`)
	got, err := (&ClaudeCoder{Host: true, Path: path}).Code(context.Background(), dir, Task{})
	if err != nil || got.CostUSD != nil {
		t.Fatalf("result = %+v, err = %v", got, err)
	}
}

// The adapter's refusals and failures reach the caller, still recognisable.
func TestClaudeCoderPassesAdapterErrorsThrough(t *testing.T) {
	_, dir := fakeWorktree(t)
	tests := []struct {
		name, body string
		want       error
		cost       bool // The call ran and reported a cost.
	}{
		{"api key", strings.Replace(okEvent, `"none"`, `"ANTHROPIC_API_KEY"`, 1), claudecode.ErrAPIBilling, true},
		{"extra tool", strings.Replace(okEvent, `"Glob"]`, `"Glob","Bash"]`, 1), claudecode.ErrToolPolicy, true},
		{"extra usage", strings.Replace(okEvent, `"isUsingOverage":false`, `"isUsingOverage":true`, 1), claudecode.ErrExtraUsage, true},
		{"quota", planEvents + `echo '{"type":"result","subtype":"success","is_error":true,"result":"You have hit your session limit"}'`, llm.ErrQuota, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := (&ClaudeCoder{Host: true, Path: claudeScript(t, tt.body)}).Code(context.Background(), dir, Task{})
			if !errors.Is(err, tt.want) {
				t.Fatalf("error = %v, want %v", err, tt.want)
			}
			if got.Summary != "" || (got.CostUSD != nil) != tt.cost {
				t.Errorf("result = %+v", got)
			}
		})
	}
	t.Run("login", func(t *testing.T) {
		marker := filepath.Join(t.TempDir(), "ran")
		path := script(t, `[ "$1" = auth ] && { echo '{"loggedIn":true,"authMethod":"console","apiProvider":"firstParty"}'; exit 0; }
touch '`+marker+`'`)
		_, err := (&ClaudeCoder{Host: true, Path: path}).Code(context.Background(), dir, Task{})
		if !errors.Is(err, claudecode.ErrAPIBilling) || !errors.Is(err, llm.ErrRefused) {
			t.Fatalf("error = %v", err)
		}
		if _, err := os.Lstat(marker); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("the model call ran: %v", err)
		}
	})
}

// The coder asks the adapter for its strict result check.
func TestClaudeCoderIsStrict(t *testing.T) {
	_, dir := fakeWorktree(t)
	path := claudeScript(t, okEvent+"\n"+resultLine+"\necho oops >&2")
	_, err := (&ClaudeCoder{Host: true, Path: path}).Code(context.Background(), dir, Task{})
	if err == nil || !strings.Contains(err.Error(), "2 result events") || !strings.Contains(err.Error(), "stderr: oops") {
		t.Fatalf("error = %v", err)
	}
}

func TestClaudeCoderTimeout(t *testing.T) {
	_, dir := fakeWorktree(t)
	path := claudeScript(t, planEvents+"sleep 5")
	start := time.Now()
	_, err := (&ClaudeCoder{Host: true, Path: path, Timeout: 500 * time.Millisecond}).Code(context.Background(), dir, Task{})
	if !errors.Is(err, proc.ErrTimeout) {
		t.Fatalf("error = %v", err)
	}
	if d := time.Since(start); d >= 3*time.Second {
		t.Errorf("returned after %s", d)
	}
}

// What one call learns about the plan's quota applies to the next: a reported
// limit refuses it without starting the CLI again.
func TestClaudeCoderRemembersTheLimit(t *testing.T) {
	_, dir := fakeWorktree(t)
	calls := filepath.Join(t.TempDir(), "calls")
	reset := strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10)
	// Every start of the CLI, `auth status` included, is recorded.
	path := script(t, "echo \"$1\" >> '"+calls+"'\n"+
		"if [ \"$1\" = auth ]; then echo '"+planAuth+"'; exit 0; fi\n"+
		"echo '"+initEvent+"'\n"+
		`echo '{"type":"rate_limit_event","rate_limit_info":{"status":"rejected","resetsAt":`+reset+`,"isUsingOverage":false}}'`+"\n"+
		`echo '{"type":"result","subtype":"success","is_error":true,"result":"You have hit your session limit"}'`)
	coder := &ClaudeCoder{Host: true, Path: path}
	for i := range 2 {
		if _, err := coder.Code(context.Background(), dir, Task{}); !errors.Is(err, llm.ErrQuota) {
			t.Fatalf("call %d: error = %v", i+1, err)
		}
	}
	if got := read(t, calls); got != "auth\n-p\n" {
		t.Errorf("the CLI was started as %q, want one auth status and one call", got)
	}
}

// Run with -race: concurrent calls, each in its own worktree, share the adapter.
func TestClaudeCoderConcurrentCalls(t *testing.T) {
	dirs := make([]string, 8)
	for i := range dirs {
		_, dirs[i] = fakeWorktree(t)
	}
	windows := `{"type":"rate_limit_event","rate_limit_info":{"status":"allowed","isUsingOverage":false,` +
		`"unifiedWindows":{"five_hour":{"utilization":0.5,"resetsAt":99999999999,"status":"allowed"}}}}`
	coder := &ClaudeCoder{Host: true, Path: claudeScript(t, "echo '"+initEvent+"'\necho '"+windows+"'\n"+resultLine)}
	var wg sync.WaitGroup
	for _, dir := range dirs {
		wg.Go(func() {
			for range 2 {
				if _, err := coder.Code(context.Background(), dir, Task{}); err != nil {
					t.Error(err)
				}
			}
		})
	}
	wg.Wait()
}

// A worktree takes one call at a time, by whatever path it is named; others and
// later calls are not affected.
func TestClaudeCoderOneCallPerWorktree(t *testing.T) {
	_, dir := fakeWorktree(t)
	_, other := fakeWorktree(t)
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	flags := t.TempDir()
	started, finish := filepath.Join(flags, "started"), filepath.Join(flags, "finish")
	coder := &ClaudeCoder{Host: true, Path: claudeScript(t, `if [ ! -e '`+started+`' ]; then
  touch '`+started+`'
  while [ ! -e '`+finish+`' ]; do sleep 0.05; done
fi
`+okEvent)}
	code := func(dir string) error {
		_, err := coder.Code(context.Background(), dir, Task{})
		return err
	}
	first := make(chan error)
	go func() { first <- code(dir) }()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(started); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the first call did not start")
		}
	}
	for _, d := range []string{dir, link} {
		if err := code(d); err == nil || !strings.Contains(err.Error(), "already working") {
			t.Errorf("%s: err = %v", d, err)
		}
	}
	if err := code(other); err != nil {
		t.Errorf("another worktree: %v", err)
	}
	write(t, finish, "", 0o600)
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	if err := code(dir); err != nil {
		t.Errorf("afterwards: %v", err)
	}
}

func TestClaudeCoderRefusesDirectory(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "ran")
	path := claudeScript(t, "touch '"+marker+"'")
	dirs := refusedDirs(t)
	dirs["file"] = path
	for name, dir := range dirs {
		if _, err := (&ClaudeCoder{Host: true, Path: path}).Code(context.Background(), dir, Task{}); err == nil {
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
