package develop

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rustyeddy/agency/internal/proc"
)

func check(argv ...string) Check { return Check{Argv: argv} }

var onHost = CheckOptions{Host: true}

func TestRunChecks(t *testing.T) {
	_, dir := fakeWorktree(t)
	head := gitT(t, dir, "rev-parse", "HEAD")
	t.Setenv("ANTHROPIC_API_KEY", "secret")
	noisy := script(t, `head -c 5000 /dev/zero | tr '\0' a; echo END-OUT; echo END-ERR >&2
echo "key=$ANTHROPIC_API_KEY"; echo written > by-check.txt; echo END-OUT`)

	got, err := RunChecks(context.Background(), dir, []Check{check("true"), check(noisy)}, onHost)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("results = %+v", got)
	}
	for _, r := range got {
		if r.ExitCode != 0 || r.Err != "" || r.Commit != head {
			t.Errorf("result = %+v", r)
		}
	}
	if out := got[1].StdoutTail; len(out) != 2<<10 || !strings.HasSuffix(out, "key=\nEND-OUT\n") {
		t.Errorf("stdout tail: %d bytes ending %q", len(out), out[max(0, len(out)-40):])
	}
	if got[1].StderrTail != "END-ERR\n" {
		t.Errorf("stderr tail = %q", got[1].StderrTail)
	}
	if !slices.Equal(got[0].Argv, []string{"true"}) {
		t.Errorf("argv = %q", got[0].Argv)
	}
	// The check's own file is the only change: RunChecks wrote nothing.
	if s := gitT(t, dir, "status", "--porcelain"); s != "?? by-check.txt" {
		t.Errorf("status = %q", s)
	}
	if gitT(t, dir, "rev-parse", "HEAD") != head {
		t.Error("HEAD moved")
	}
}

func TestRunChecksFailures(t *testing.T) {
	_, dir := fakeWorktree(t)
	marker := filepath.Join(t.TempDir(), "ran")
	after := script(t, "touch '"+marker+"'")
	tests := []struct {
		name string
		c    Check
		exit int
		want string // Substring of Err.
	}{
		{"non-zero exit", check(script(t, "exit 4")), 4, "status 4"},
		{"signal", check(script(t, "kill -9 $$")), -1, "killed"},
		{"unknown executable", check("agency-no-such-command"), -1, "not found"},
		{"no command", check(), -1, "no command"},
		{"timeout", Check{Argv: []string{script(t, "sleep 5")}, Timeout: 100 * time.Millisecond}, -1, "timed out"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			start := time.Now()
			got, err := RunChecks(context.Background(), dir, []Check{check("true"), tt.c, check(after)}, onHost)
			if err == nil || len(got) != 2 {
				t.Fatalf("results = %+v, err = %v", got, err)
			}
			if got[0].Err != "" || got[1].ExitCode != tt.exit || !strings.Contains(got[1].Err, tt.want) {
				t.Errorf("results = %+v", got)
			}
			if _, err := os.Lstat(marker); err == nil {
				t.Error("a check ran after the failure")
			}
			if d := time.Since(start); d >= 3*time.Second {
				t.Errorf("returned after %s", d)
			}
		})
	}
}

func TestRunChecksRefuses(t *testing.T) {
	for name, dir := range refusedDirs(t) {
		if got, err := RunChecks(context.Background(), dir, []Check{check("true")}, onHost); err == nil || got != nil {
			t.Errorf("%s: results = %+v, err = %v", name, got, err)
		}
	}
	_, dir := fakeWorktree(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := RunChecks(ctx, dir, []Check{check("true")}, onHost); err == nil {
		t.Error("cancelled context: no error")
	}
}

func TestRunChecksNoChecks(t *testing.T) {
	_, dir := fakeWorktree(t)
	for _, checks := range [][]Check{nil, {}} {
		got, err := RunChecks(context.Background(), dir, checks, onHost)
		if got != nil || err == nil || !strings.Contains(err.Error(), "no checks to run") {
			t.Errorf("results = %+v, err = %v", got, err)
		}
	}
}

func TestRunChecksHeadMoved(t *testing.T) {
	const commit = "GIT_CONFIG_NOSYSTEM=1 GIT_CONFIG_GLOBAL=/dev/null git commit -q --allow-empty -m moved"
	for name, tt := range map[string]struct {
		tail string
		exit int
	}{"passing check": {"", 0}, "failing check": {"; exit 4", 4}} {
		t.Run(name, func(t *testing.T) {
			_, dir := fakeWorktree(t)
			before := gitT(t, dir, "rev-parse", "HEAD")
			marker := filepath.Join(t.TempDir(), "ran")
			got, err := RunChecks(context.Background(), dir,
				[]Check{check(script(t, commit+tt.tail)), check(script(t, "touch '"+marker+"'"))}, onHost)
			after := gitT(t, dir, "rev-parse", "HEAD")
			want := "HEAD moved from " + before + " to " + after
			if before == after || err == nil || len(got) != 1 {
				t.Fatalf("results = %+v, err = %v", got, err)
			}
			if got[0].Commit != before || got[0].ExitCode != tt.exit || !strings.Contains(got[0].Err, want) || !strings.Contains(err.Error(), want) {
				t.Errorf("results = %+v, err = %v, want %q", got, err, want)
			}
			if _, err := os.Lstat(marker); err == nil {
				t.Error("the following check ran")
			}
		})
	}
}

func TestRunChecksEnvironment(t *testing.T) {
	if _, err := os.Stat("/proc/self/environ"); err != nil {
		t.Skip("/proc is not available")
	}
	_, dir := fakeWorktree(t)
	home, out := t.TempDir(), filepath.Join(t.TempDir(), "env")
	t.Setenv("HOME", home)
	for _, name := range credentialNames {
		t.Setenv(name, "secret")
	}
	if _, err := RunChecks(context.Background(), dir, []Check{check(script(t, "cat /proc/$$/environ > '"+out+"'"))}, onHost); err != nil {
		t.Fatal(err)
	}
	assertEnv(t, out, map[string]string{"PATH": os.Getenv("PATH"), "HOME": home})
}

func TestRunChecksArgumentsAreLiteral(t *testing.T) {
	_, dir := fakeWorktree(t)
	got, err := RunChecks(context.Background(), dir, []Check{check(script(t, `printf '%s\n' "$@"`), "a;b", "$(x)", "`y` | z")}, onHost)
	if err != nil {
		t.Fatal(err)
	}
	if want := "a;b\n$(x)\n`y` | z\n"; got[0].StdoutTail != want {
		t.Errorf("stdout = %q, want %q", got[0].StdoutTail, want)
	}
}

func TestRunChecksStderrTail(t *testing.T) {
	_, dir := fakeWorktree(t)
	noisy := script(t, `head -c 5000 /dev/zero | tr '\0' e >&2; echo END >&2`)
	got, err := RunChecks(context.Background(), dir, []Check{check(noisy)}, onHost)
	if err != nil {
		t.Fatal(err)
	}
	if want := strings.Repeat("e", 2<<10-4) + "END\n"; got[0].StderrTail != want {
		t.Errorf("stderr tail: %d bytes", len(got[0].StderrTail))
	}
}

func TestRunChecksTimeoutKillsChildren(t *testing.T) {
	_, dir := fakeWorktree(t)
	pidFile := filepath.Join(t.TempDir(), "pid")
	c := check(script(t, "sleep 30 & echo $! > '"+pidFile+"'; wait"))
	c.Timeout = 500 * time.Millisecond
	got, err := RunChecks(context.Background(), dir, []Check{c}, onHost)
	if !errors.Is(err, proc.ErrTimeout) || len(got) != 1 || got[0].ExitCode != -1 {
		t.Fatalf("results = %+v, err = %v", got, err)
	}
	pid := strings.TrimSpace(read(t, pidFile))
	// The killed child exists until whatever adopted it reaps it.
	deadline := time.Now().Add(5 * time.Second)
	for exec.Command("/bin/sh", "-c", `kill -0 "$1"`, "sh", pid).Run() == nil {
		if time.Now().After(deadline) {
			t.Fatalf("child %s is still there", pid)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A command that exited before the deadline did not time out, even if a child
// holding its output kept the run going past it.
func TestRunChecksExitBeforeDeadline(t *testing.T) {
	_, dir := fakeWorktree(t)
	for _, tt := range []struct {
		body, want string
		exit       int
	}{
		{"sleep 30 & exit 3", "status 3", 3},
		{"sleep 30 & exit 0", "holding its output open", 0},
	} {
		c := check(script(t, tt.body))
		c.Timeout = 500 * time.Millisecond
		got, err := RunChecks(context.Background(), dir, []Check{c}, onHost)
		if err == nil || len(got) != 1 || got[0].ExitCode != tt.exit || !strings.Contains(got[0].Err, tt.want) || strings.Contains(got[0].Err, "timed out") {
			t.Errorf("%s: results = %+v, err = %v", tt.body, got, err)
		}
	}
}
