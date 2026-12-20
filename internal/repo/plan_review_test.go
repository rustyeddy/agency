//go:build unix

package repo

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rustyeddy/agency/internal/journal"
	"github.com/rustyeddy/agency/internal/model"
	"github.com/rustyeddy/agency/internal/workflow"
)

// fakeCodexCLI is a stand-in `codex`: a ChatGPT login, no app server, and an
// exec that records its stdin and answers with a ready artifact.
func fakeCodexCLI(t *testing.T) (dir, stdin string) {
	t.Helper()
	dir = t.TempDir()
	stdin = filepath.Join(dir, "stdin.txt")
	write(t, filepath.Join(dir, "codex"), `#!/bin/sh
case "$1" in
login) echo "Logged in using ChatGPT" ;;
exec) pwd > `+filepath.Join(dir, "pwd")+`; cat > `+stdin+`
  echo '{"type":"item.completed","item":{"type":"agent_message","text":"{\"status\":\"ready\",\"reason\":\"no blockers\",\"findings\":[]}"}}'
  echo '{"type":"turn.completed","usage":{"input_tokens":10,"output_tokens":5}}' ;;
*) exit 1 ;;
esac
`)
	return dir, stdin
}

// planReview runs the shipped review workflow with a plan provider, the real
// tools, a fake gh and the session's guard.
func planReview(t *testing.T, f fixture) (rep Report, prompt string) {
	t.Helper()
	cli, stdin := fakeCodexCLI(t)
	out := runShippedWith(t, f, Options{PR: 3}, "review", func(c workflow.Config, j journal.Journal, s *Session) workflow.Runtime {
		l := workflow.LLM{Provider: "codex", Model: "m", Fallback: &workflow.LLM{Provider: "openrouter", Model: "fb", InputUSDPerMTok: 1, OutputUSDPerMTok: 1}}
		c.LLM, c.Roles = &l, nil
		rt, err := model.NewIn(c, func(k string) string {
			return map[string]string{"PATH": cli + string(os.PathListSeparator) + os.Getenv("PATH"), "HOME": t.TempDir(), "OPENROUTER_API_KEY": "k"}[k]
		}, "")
		if err != nil {
			t.Fatal(err)
		}
		rt.Journal, rt.Vars = j, s.ToolRepo().Vars
		return rt
	})
	rep, err := out.session.Finish(context.Background(), out.run, out.journal)
	if err != nil {
		t.Fatal(err)
	}
	return rep, mustRead(t, stdin)
}

// A plan-provider review has no agency tools: agency reads the pinned evidence
// with its own tools and the same guard judges the reads.
func TestPlanProviderReviewCanReachNoBlockers(t *testing.T) {
	f := newFixture(t, fixtureOpts{lang: "go"})
	rep, prompt := planReview(t, f)
	if rep.Verdict != "NO BLOCKERS" || len(rep.Incomplete) != 0 || rep.TruncatedReads != 0 {
		t.Fatalf("report = %+v", rep)
	}
	for _, want := range []string{"Pinned evidence", "=== pr-diff", "// changed", "=== pr-checks", `"name":"ci"`, "=== issue-view", "Add feature", `"title":"t"`} {
		if !strings.Contains(prompt, want) {
			t.Errorf("the CLI's input lacks %q", want)
		}
	}
}

func TestPlanProviderReviewIsDowngradedWhenAReadFailsOrIsCutOff(t *testing.T) {
	f := newFixture(t, fixtureOpts{lang: "go"})
	write(t, f.FailChecks, "x")
	rep, prompt := planReview(t, f)
	if rep.Verdict != "INCOMPLETE" || !strings.Contains(strings.Join(rep.Incomplete, ";"), "failed") || !strings.Contains(prompt, "[FAILED") {
		t.Fatalf("failed read: report = %+v", rep)
	}

	f = newFixture(t, fixtureOpts{lang: "go", bigDiff: true})
	rep, prompt = planReview(t, f)
	if rep.Verdict != "INCOMPLETE" || rep.TruncatedReads == 0 || !strings.Contains(prompt, "[TRUNCATED") {
		t.Fatalf("truncated read: report = %+v", rep)
	}
}

// planIssue runs the shipped plan workflow on a plan provider.
func planIssue(t *testing.T, f fixture) (rep Report, prompt, jdir string, j journal.Journal) {
	t.Helper()
	cli, stdin := fakeCodexCLI(t)
	out := runShippedWith(t, f, Options{Issue: 7}, "plan", func(c workflow.Config, j journal.Journal, s *Session) workflow.Runtime {
		l := workflow.LLM{Provider: "codex", Model: "m", Fallback: &workflow.LLM{Provider: "openrouter", Model: "fb", InputUSDPerMTok: 1, OutputUSDPerMTok: 1}}
		c.LLM, c.Roles = &l, nil
		rt, err := model.NewIn(c, func(k string) string {
			return map[string]string{"PATH": cli + string(os.PathListSeparator) + os.Getenv("PATH"), "HOME": t.TempDir(), "OPENROUTER_API_KEY": "k"}[k]
		}, "")
		if err != nil {
			t.Fatal(err)
		}
		rt.Journal, rt.Vars = j, s.ToolRepo().Vars
		return rt
	})
	rep, err := out.session.Finish(context.Background(), out.run, out.journal)
	if err != nil {
		t.Fatal(err)
	}
	return rep, mustRead(t, stdin), out.jdir, out.journal
}

// The shipped Planner has only parameterized tools: its declared evidence
// fills issue-view with the session's issue number.
func TestPlanProviderPlanReceivesTheIssueAndItsComments(t *testing.T) {
	f := newFixture(t, fixtureOpts{lang: "go"})
	rep, prompt, _, j := planIssue(t, f)
	for _, want := range []string{"Pinned evidence", "=== issue-view", "Do X.", "A COMMENT FROM THE THREAD"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("the CLI's input lacks %q", want)
		}
	}
	if rep.Verdict == "INCOMPLETE" || len(rep.Incomplete) != 0 {
		t.Fatalf("report = %+v", rep)
	}
	ids, err := j.List("tool_call")
	if err != nil || len(ids) != 1 {
		t.Fatalf("tool records = %v %v", ids, err)
	}
	rec, _ := j.Latest("tool_call", ids[0])
	var tr struct {
		Tool, Billing, Provider string
		ModelCall               int `json:"model_call"`
		Evidence                bool
		Arguments               struct{ Number int }
	}
	if err := json.Unmarshal(rec.Payload, &tr); err != nil || tr.Tool != "issue-view" || tr.Arguments.Number != 7 || tr.ModelCall != 0 ||
		!tr.Evidence || tr.Billing != "plan" || tr.Provider != "codex" {
		t.Errorf("record = %s (%v)", rec.Payload, err)
	}

	f = newFixture(t, fixtureOpts{lang: "go"})
	write(t, f.FailIssue, "x")
	rep, prompt, _, _ = planIssue(t, f)
	if rep.Verdict != "INCOMPLETE" || !strings.Contains(strings.Join(rep.Incomplete, ";"), "failed") || !strings.Contains(prompt, "[FAILED") {
		t.Fatalf("failed pre-read: report = %+v", rep)
	}
}
