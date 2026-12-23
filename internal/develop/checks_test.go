package develop

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func check(argv ...string) Check { return Check{Argv: argv} }

func TestRunChecks(t *testing.T) {
	_, dir := fakeWorktree(t)
	head := gitT(t, dir, "rev-parse", "HEAD")
	t.Setenv("ANTHROPIC_API_KEY", "secret")
	noisy := script(t, `head -c 5000 /dev/zero | tr '\0' a; echo END-OUT; echo END-ERR >&2
echo "key=$ANTHROPIC_API_KEY"; echo written > by-check.txt; echo END-OUT`)

	got, err := RunChecks(context.Background(), dir, []Check{check("true"), check(noisy)})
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
			got, err := RunChecks(context.Background(), dir, []Check{check("true"), tt.c, check(after)})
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
	for _, dir := range []string{"relative", t.TempDir()} {
		if got, err := RunChecks(context.Background(), dir, []Check{check("true")}); err == nil || got != nil {
			t.Errorf("%s: results = %+v, err = %v", dir, got, err)
		}
	}
	_, dir := fakeWorktree(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := RunChecks(ctx, dir, []Check{check("true")}); err == nil {
		t.Error("cancelled context: no error")
	}
}
