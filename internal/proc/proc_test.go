//go:build unix

package proc

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLookPathUsesTheGivenPathOnly(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "tool")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "plain"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if got, err := LookPath("tool", "/nonexistent:"+dir); err != nil || got != bin {
		t.Fatalf("got %q, %v", got, err)
	}
	for _, name := range []string{"plain", "missing"} {
		if _, err := LookPath(name, dir); err == nil {
			t.Errorf("%s resolved", name)
		}
	}
	if _, err := LookPath("tool", "relative:."); err == nil {
		t.Error("a relative PATH entry must not be used")
	}
}

func TestEnvKeepsOnlyListedSetVariables(t *testing.T) {
	got := Env(func(k string) string { return map[string]string{"A": "1", "B": "2", "C": ""}[k] }, []string{"A", "C", "D"})
	if strings.Join(got, ",") != "A=1" {
		t.Fatalf("env = %v", got)
	}
}

func TestRunStdinOutputLimitAndTimeout(t *testing.T) {
	sh := "/bin/sh"
	res, err := Run(context.Background(), Spec{Path: sh, Args: []string{"-c", "cat; echo err >&2"}, Stdin: "hello", Limit: 100})
	if err != nil || string(res.Stdout) != "hello" || !strings.Contains(string(res.Stderr), "err") {
		t.Fatalf("res = %+v err = %v", res, err)
	}
	if _, err := Run(context.Background(), Spec{Path: sh, Args: []string{"-c", "echo 0123456789"}, Limit: 4}); err == nil || !strings.Contains(err.Error(), "exceeded") {
		t.Fatalf("truncated output must fail: %v", err)
	}
	if _, err := Run(context.Background(), Spec{Path: sh, Args: []string{"-c", "exit 3"}, Limit: 4}); err == nil {
		t.Fatal("a nonzero exit must fail")
	}
	start := time.Now()
	// A background child keeps the pipe open: the process group is killed.
	res, err = Run(context.Background(), Spec{Path: sh, Args: []string{"-c", "sleep 30 & sleep 30"}, Limit: 4, Timeout: 200 * time.Millisecond})
	if !errors.Is(err, ErrTimeout) || !res.TimedOut || time.Since(start) > 10*time.Second {
		t.Fatalf("err = %v after %s", err, time.Since(start))
	}
}

func TestAnEmptyEnvironmentIsEmptyNotInherited(t *testing.T) {
	t.Setenv("PARENT_API_KEY", "sk-parent-secret")
	env := Env(func(string) string { return "" }, []string{"PATH", "HOME"}) // Every variable absent.
	if env == nil || len(env) != 0 {
		t.Fatalf("env = %#v, want a non-nil empty slice", env)
	}
	for name, e := range map[string][]string{"empty": env, "nil": nil} {
		res, err := Run(context.Background(), Spec{Path: "/usr/bin/env", Env: e, Limit: 1 << 10})
		if err != nil || strings.Contains(string(res.Stdout), "PARENT_API_KEY") {
			t.Errorf("%s: child saw the parent's environment: %q %v", name, res.Stdout, err)
		}
	}
}
