package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const sdlcConfig = "../../workflows/sdlc/workflow.json"
const exampleConfig = "../../examples/document-review/workflow.json"

func runCLI(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var out, errOut bytes.Buffer
	err := execute(context.Background(), args, &out, &errOut)
	return out.String(), err
}

func tinyRepo(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	dir := t.TempDir()
	for _, args := range [][]string{
		{"init", "-q", "-b", "main"},
		{"remote", "add", "origin", "https://user:token@example.com/acme/tiny.git"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: %v\n%s", args, err, out)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("hi\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"add", "-A"}, {"-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "-m", "base"},
		{"update-ref", "refs/remotes/origin/main", "HEAD"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: %v\n%s", args, err, out)
		}
	}
	return dir
}

func TestShippedWorkflowsValidateAndPlan(t *testing.T) {
	if out, err := runCLI(t, "validate", "--config", sdlcConfig); err != nil || !strings.Contains(out, `"valid": true`) {
		t.Fatalf("%s %v", out, err)
	}
	for wf, tools := range map[string][]string{"plan": {"issue-view", "repo-file"}, "review": {"pr-diff", "pr-checks", "repo-file"}} {
		out, err := runCLI(t, "plan", "--workflow", wf, "--config", sdlcConfig)
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range tools {
			if !strings.Contains(out, want) {
				t.Errorf("%s plan lacks %s: %s", wf, want, out)
			}
		}
	}
}

func TestRepoFlagAndOptInToolsAgree(t *testing.T) {
	dir := tinyRepo(t)
	// A configuration that opts in cannot run without --repo, even as a dry run.
	if _, err := runCLI(t, "run", "--workflow", "plan", "--config", sdlcConfig); err == nil || !strings.Contains(err.Error(), "pass --repo") {
		t.Fatalf("err = %v", err)
	}
	// An existing configuration has no tool that opts in, so --repo is refused.
	if _, err := runCLI(t, "run", "--repo", dir, "--config", exampleConfig); err == nil || !strings.Contains(err.Error(), "in_repo") {
		t.Fatalf("err = %v", err)
	}
	// ... and without --repo it runs as before: a bare run object, no repo report.
	out, err := runCLI(t, "run", "--objective", "x", "--config", exampleConfig)
	if err != nil || strings.Contains(out, `"repo"`) || !strings.Contains(out, `"status": "succeeded"`) {
		t.Fatalf("%s %v", out, err)
	}
	for name, args := range map[string][]string{
		"pr without repo":    {"run", "--pr", "3", "--config", exampleConfig},
		"bad repo":           {"run", "--repo", filepath.Join(dir, "nope"), "--issue", "1", "--config", sdlcConfig},
		"models need target": {"run", "--runtime", "model", "--repo", dir, "--config", sdlcConfig, "--journal", t.TempDir()},
		"both targets":       {"run", "--repo", dir, "--pr", "1", "--issue", "2", "--config", sdlcConfig},
	} {
		if _, err := runCLI(t, args...); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestDryRunAndPlanWithARepository(t *testing.T) {
	dir := tinyRepo(t)
	journal := filepath.Join(t.TempDir(), "journal")
	out, err := runCLI(t, "run", "--repo", dir, "--issue", "4", "--workflow", "plan", "--config", sdlcConfig, "--journal", journal, "--objective", "keep it short")
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Run  struct{ Objective, Mode, Status string }
		Repo struct {
			Repository string `json:"repository"`
			Base       string `json:"base_commit"`
			Verdict    string
		}
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if got.Run.Mode != "dry-run" || got.Run.Status != "succeeded" || got.Repo.Repository != "example.com/acme/tiny" || got.Repo.Verdict != "" ||
		!strings.Contains(got.Run.Objective, "plan issue #4") || !strings.Contains(got.Run.Objective, got.Repo.Base) ||
		!strings.Contains(got.Run.Objective, "keep it short") || strings.Contains(out, "token") {
		t.Fatalf("%s", out)
	}
	if out, err := runCLI(t, "plan", "--repo", dir, "--workflow", "review", "--config", sdlcConfig); err != nil || !strings.Contains(out, `"repository": "example.com/acme/tiny"`) || !strings.Contains(out, `"agents"`) {
		t.Fatalf("%s %v", out, err)
	}
	// The journal must not be inside the checkout.
	if _, err := runCLI(t, "run", "--repo", dir, "--issue", "4", "--config", sdlcConfig, "--journal", filepath.Join(dir, "journal")); err == nil || !strings.Contains(err.Error(), "inside the target repository") {
		t.Fatalf("err = %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "journal")); err == nil {
		t.Fatal("a journal was created in the checkout")
	}
}
