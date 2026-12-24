//go:build unix

package tool

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rustyeddy/agency/internal/workflow"
)

// sh builds a tool that runs a shell script as a test fixture. The script is
// declared by the operator (fixed args); the model supplies only $1.
func sh(t *testing.T, script string, mod func(*workflow.CommandSpec)) workflow.ToolFunc {
	t.Helper()
	spec := &workflow.CommandSpec{ReadOnly: true, Executable: "sh", WorkDir: t.TempDir(),
		Args:   []string{"-c", script, "sh"},
		Params: []workflow.Param{{Name: "arg", Type: "string", Description: "d", Required: true}}}
	if mod != nil {
		mod(spec)
	}
	c, err := newCommand(spec, func(n string) (string, bool) { v, ok := map[string]string{"LISTED": "yes"}[n]; return v, ok }, nil)
	if err != nil {
		t.Fatal(err)
	}
	return c.run
}

func call(t *testing.T, f workflow.ToolFunc, ctx context.Context, arg string) (workflow.CommandResult, error) {
	t.Helper()
	out, err := f(ctx, json.RawMessage(`{"arg":"`+arg+`"}`))
	var r workflow.CommandResult
	if len(out) > 0 {
		if jerr := json.Unmarshal(out, &r); jerr != nil {
			t.Fatal(jerr)
		}
	}
	return r, err
}

func TestSuccessAndArgumentsAreNotShellInterpreted(t *testing.T) {
	f := sh(t, `printf '%s|' "$1"; echo err >&2`, nil)
	r, err := call(t, f, context.Background(), `$(echo pwned);`+"`id`")
	if err != nil || r.ExitCode != 0 || r.Stdout != "$(echo pwned);`id`|" || r.Stderr != "err\n" || r.StdoutTruncated {
		t.Fatalf("%+v, %v", r, err)
	}
}

func TestRefusedArgumentsDoNotRun(t *testing.T) {
	out, err := sh(t, `touch ran`, nil)(context.Background(), json.RawMessage(`{"arg":"-x","more":1}`))
	if !errors.Is(err, workflow.ErrToolRefused) || out != nil {
		t.Fatalf("%s, %v", out, err)
	}
}

func TestNonzeroExit(t *testing.T) {
	r, err := call(t, sh(t, `echo bad >&2; exit 3`, nil), context.Background(), "x")
	if err == nil || errors.Is(err, workflow.ErrToolRefused) || r.ExitCode != 3 || r.Stderr != "bad\n" || !strings.Contains(err.Error(), "status 3") {
		t.Fatalf("%+v, %v", r, err)
	}
}

func TestOutputLimitTruncatesAndSaysSo(t *testing.T) {
	f := sh(t, `head -c 100000 /dev/zero | tr '\0' a; head -c 50 /dev/zero | tr '\0' b >&2`, func(s *workflow.CommandSpec) { s.MaxOutputBytes = 1000 })
	r, err := call(t, f, context.Background(), "x")
	if err != nil || len(r.Stdout) != 1000 || !r.StdoutTruncated || r.StdoutBytes != 100000 || r.StderrTruncated || r.StderrBytes != 50 {
		t.Fatalf("stdout=%d %+v, %v", len(r.Stdout), r, err)
	}
}

func TestTimeoutKillsTheWholeProcessGroup(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "survivor")
	// The child writes 1s after the timeout kill, and 1s before the later group
	// kill (about 3s in) that would hide a first kill which missed it.
	f := sh(t, `(sleep 2; touch "$1") & sleep 30`, func(s *workflow.CommandSpec) { s.TimeoutSeconds = 1 })
	start := time.Now()
	out, err := f(context.Background(), json.RawMessage(`{"arg":"`+marker+`"}`))
	var r workflow.CommandResult
	_ = json.Unmarshal(out, &r)
	if err == nil || !r.TimedOut || time.Since(start) > 10*time.Second {
		t.Fatalf("%+v, %v after %s", r, err, time.Since(start))
	}
	time.Sleep(time.Until(start.Add(4 * time.Second))) // A surviving child has written by now.
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("a descendant survived the timeout")
	}
}

func TestOrphanHoldingThePipeCannotHangTheRun(t *testing.T) {
	f := sh(t, `sleep 30 & echo done`, nil)
	start := time.Now()
	r, err := call(t, f, context.Background(), "x")
	if err == nil || !strings.Contains(err.Error(), "holding its output") || r.Stdout != "done\n" || time.Since(start) > 10*time.Second {
		t.Fatalf("%+v, %v after %s", r, err, time.Since(start))
	}
}

func TestCancellationKillsAndReportsContextError(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(200*time.Millisecond, cancel)
	start := time.Now()
	_, err := call(t, sh(t, `sleep 30`, nil), ctx, "x")
	if !errors.Is(err, context.Canceled) || time.Since(start) > 10*time.Second {
		t.Fatalf("%v after %s", err, time.Since(start))
	}
}

func TestEnvironmentIsExplicit(t *testing.T) {
	t.Setenv("SECRET_API_KEY", "hunter2")
	t.Setenv("LISTED", "from-parent")
	f := sh(t, `env | sort`, func(s *workflow.CommandSpec) { s.Env = []string{"LISTED", "UNSET_ONE"} })
	r, err := call(t, f, context.Background(), "x")
	if err != nil || strings.Contains(r.Stdout, "hunter2") || !strings.Contains(r.Stdout, "LISTED=yes") || !strings.Contains(r.Stdout, "LC_ALL=C") || strings.Contains(r.Stdout, "UNSET_ONE") || strings.Contains(r.Stdout, "HOME=") {
		t.Fatalf("env = %q, %v", r.Stdout, err)
	}
}

func TestStdinIsEmptyAndWorkdirIsSet(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f := sh(t, `cat; pwd -P`, func(s *workflow.CommandSpec) { s.WorkDir = dir }) // cat returns at once only if stdin is empty.
	r, err := call(t, f, context.Background(), "x")
	if err != nil || strings.TrimSpace(r.Stdout) != dir {
		t.Fatalf("%+v, %v", r, err)
	}
}

func TestBuildResolvesAtStartup(t *testing.T) {
	cfg := func(exe string) workflow.Config {
		return workflow.Config{Agents: []workflow.Agent{{ID: "a", Tools: []string{"t"}}},
			Tools: []workflow.Tool{{ID: "t", Description: "d", Command: &workflow.CommandSpec{ReadOnly: true, Executable: exe, WorkDir: t.TempDir()}}}}
	}
	lookup := func(string) (string, bool) { return "", false }
	if m, err := Build(cfg("sh"), lookup); err != nil || m["t"] == nil {
		t.Fatalf("%v %v", m, err)
	}
	for _, exe := range []string{"no-such-program-xyz", "/nonexistent/prog", "relative/prog"} {
		if _, err := Build(cfg(exe), lookup); err == nil {
			t.Errorf("%q: expected an error", exe)
		}
	}
	// A relative PATH entry must not resolve a bare name against the working directory.
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "localprog"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	t.Setenv("PATH", ".")
	if _, err := Build(cfg("localprog"), lookup); err == nil {
		t.Error("a program in the working directory was found through PATH")
	}
	// An unused tool is not resolved.
	c := cfg("no-such-program-xyz")
	c.Agents[0].Tools = nil
	if m, err := Build(c, lookup); err != nil || len(m) != 0 {
		t.Errorf("%v, %v", m, err)
	}
}

func TestDescendantsDoNotOutliveTheCall(t *testing.T) {
	for name, script := range map[string]string{
		"failed, pipe held":      `(sleep 4; touch "$1") & exit 3`,
		"succeeded, pipe closed": `(sleep 1; touch "$1") >/dev/null 2>&1 & exit 0`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			marker := filepath.Join(t.TempDir(), "survivor")
			r, err := call(t, sh(t, script, nil), context.Background(), marker)
			if failed := strings.HasPrefix(name, "failed"); (err != nil) != failed || (failed && r.ExitCode != 3) {
				t.Fatalf("%+v, %v", r, err)
			}
			time.Sleep(3 * time.Second)
			if _, err := os.Stat(marker); err == nil {
				t.Fatal("a descendant outlived the call")
			}
		})
	}
}
