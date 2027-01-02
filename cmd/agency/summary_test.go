//go:build unix

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rustyeddy/agency/internal/develop"
	"github.com/rustyeddy/agency/internal/llm"
)

// text runs a develop command with args as given, which may include --json, and
// returns its stdout.
func text(t *testing.T, args ...string) (string, error) {
	t.Helper()
	return runCLI(t, append([]string{"develop"}, args...)...)
}

// startText starts the plan without --json.
func (r *devRig) startText() (string, error) {
	r.t.Helper()
	return text(r.t, "start", "tiny", "7", "--plan", r.plan, "--host-checks", "--approve", r.digest())
}

// onlyRun is the run of `list --json`, which must have one.
func onlyRun(t *testing.T) listed {
	t.Helper()
	out, err := text(t, "list", "--json")
	var runs []listed
	if err != nil || json.Unmarshal([]byte(out), &runs) != nil || len(runs) != 1 {
		t.Fatalf("list: %v\n%s", err, out)
	}
	return runs[0]
}

func lacks(t *testing.T, out string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(out, want) {
			t.Errorf("the output lacks %q:\n%s", want, out)
		}
	}
}

func TestDevelopSummaryOfAnApprovedRun(t *testing.T) {
	r := newDevRig(t)
	out, err := r.startText()
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if !strings.HasPrefix(out, "APPROVED  acme/tiny #7  (commit ") || json.Valid([]byte(out)) {
		t.Errorf("%s", out)
	}
	lacks(t, out, "Checks:  true passed\n", "Review:  APPROVE\n")

	run := onlyRun(t)
	out, err = text(t, "show", run.RunID)
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	lacks(t, out, "Run:     "+run.RunID+"\n", "Worktree: "+run.Worktree+"\n", "Round 1: ",
		"  Checks:  true passed\n", "  Review:  APPROVE\n")

	out, err = text(t, "list")
	if err != nil || strings.Count(out, "\n") != 1 || strings.Join(strings.Fields(out), " ") != run.RunID+" APPROVED acme/tiny #7" {
		t.Errorf("list: %v\n%s", err, out)
	}
}

// blockedAgents replaces the models with a coder that changes something each
// time and a reviewer that always blocks with problem.
func blockedAgents(problem string) {
	n := 0
	newAgents = func(string, string) (develop.Coder, develop.Reviewer) {
		return develop.FakeCoder{Func: func(_ context.Context, dir string, _ develop.Task) (develop.Result, error) {
				n++
				return develop.Result{Summary: "done", Billing: llm.BillingPlan},
					os.WriteFile(filepath.Join(dir, "summary.txt"), fmt.Appendf(nil, "%d\n", n), 0o644)
			}}, develop.FakeReviewer{Func: func(_ context.Context, in develop.ReviewInput) (develop.ReviewResult, error) {
				answer, err := json.Marshal(develop.Verdict{Verdict: "BLOCKED", Commit: in.Commit,
					Findings: []develop.Finding{{Blocking: true, Path: "summary.txt", Line: 1, Problem: problem}}})
				return develop.ReviewResult{Billing: llm.BillingPlan, Answer: string(answer)}, err
			}}
	}
}

func TestDevelopSummaryOfABlockedRun(t *testing.T) {
	r := newDevRig(t)
	blockedAgents("The summary is wrong.") // newDevRig restores newAgents.
	out, err := r.startText()
	if err == nil {
		t.Fatalf("approved: %s", out)
	}
	if !strings.HasPrefix(out, "BLOCKED  acme/tiny #7  (commit ") {
		t.Errorf("%s", out)
	}
	lacks(t, out, "Checks:  true passed\n", "Review:  1 blocking finding\n", "  summary.txt:1  The summary is wrong.\n", "Reason:\n  ")

	run := onlyRun(t)
	full, err := text(t, "show", run.RunID, "--json")
	var report develop.Report
	if err != nil || json.Unmarshal([]byte(full), &report) != nil || report.Outcome != develop.OutcomeBlocked || len(report.Rounds) < 2 {
		t.Fatalf("show: %v\n%s", err, full)
	}
	out, err = text(t, "show", run.RunID)
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for i, round := range report.Rounds {
		lacks(t, out, fmt.Sprintf("Round %d: %s\n", i+1, round.Commit[:7]))
	}
}

func TestDevelopSummaryEscapes(t *testing.T) {
	r := newDevRig(t)
	blockedAgents("Bad\x1b[2J\u202e\nAPPROVED\tforged")
	out, err := r.startText()
	if err == nil {
		t.Fatalf("approved: %s", out)
	}
	shown, err := text(t, "show", onlyRun(t).RunID)
	if err != nil {
		t.Fatal(err)
	}
	for _, got := range []string{out, shown} {
		if strings.ContainsAny(got, "\x1b\u202e\t") || strings.Contains(got, "\nAPPROVED") {
			t.Errorf("%q", got)
		}
		lacks(t, got, `Bad\u001b[2J\u202e`+"\n", "    APPROVED    forged\n")
	}

	var b bytes.Buffer
	err = writeRuns(&b, []any{unreadable{"a\tb", "no\n\x1b\u2028\U000e0001"}})
	if want := `a\u0009b  UNREADABLE  no\u000a\u001b\u2028\udb40\udc01` + "\n"; err != nil || b.String() != want {
		t.Errorf("%v: %q, want %q", err, b.String(), want)
	}
}

func TestSummaryKeepsTrailingEmptyLines(t *testing.T) {
	var b strings.Builder
	writeReason(&b, "one\n")
	if want := "Reason:\n  one\n  \n"; b.String() != want {
		t.Errorf("%q, want %q", b.String(), want)
	}

	b.Reset()
	writeRound(&b, "", develop.Round{Verdict: &develop.Verdict{
		Verdict:  "BLOCKED",
		Findings: []develop.Finding{{Blocking: true, Problem: "two\n"}},
	}})
	if want := "Checks:  not run\nReview:  1 blocking finding\n  two\n    \n"; b.String() != want {
		t.Errorf("%q, want %q", b.String(), want)
	}
}

func TestSummaryOfDeletions(t *testing.T) {
	var b strings.Builder
	writeRound(&b, "  ", develop.Round{Deletions: []develop.Deletion{
		{Path: "extra.txt"}, {Path: "a\x1b", Refused: "there is no such file"},
	}})
	want := "  Deleted: extra.txt\n  Not deleted: a\\u001b (there is no such file)\n  Checks:  not run\n  Review:  not done\n"
	if b.String() != want {
		t.Errorf("%q, want %q", b.String(), want)
	}
}

func TestDevelopSummaryOfNoRuns(t *testing.T) {
	newDevRig(t)
	if out, err := text(t, "list"); err != nil || out != "No runs.\n" {
		t.Errorf("%q %v", out, err)
	}
	if out, err := text(t, "list", "--json"); err != nil || out != "[]\n" {
		t.Errorf("%q %v", out, err)
	}
}

func TestDevelopSummaryOfAbandon(t *testing.T) {
	for _, asJSON := range []bool{false, true} {
		r := newDevRig(t)
		r.coder = func(context.Context, string) error { return errors.New("boom") }
		if out, err := r.startText(); err == nil || !strings.HasPrefix(out, "STOPPED  acme/tiny #7\n") {
			t.Fatalf("%v\n%s", err, out)
		} else {
			lacks(t, out, "Checks:  not run\n", "Review:  not done\n")
		}
		id := onlyRun(t).RunID
		args := []string{"abandon", id}
		if asJSON {
			args = append(args, "--json")
		}
		out, err := text(t, args...)
		if err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		if asJSON {
			if decodeReport(t, out).Outcome != "abandoned" {
				t.Errorf("%s", out)
			}
		} else if want := "Abandoned run " + id + " (acme/tiny #7). No worktree or branch was deleted.\n"; out != want {
			t.Errorf("%q, want %q", out, want)
		}
	}
}

func TestAbandonedRevisionText(t *testing.T) {
	var b bytes.Buffer
	report := develop.Report{RunID: "x-rev", Plan: develop.Plan{Repo: "acme/tiny", Issue: 7}}
	want := "Abandoned revision x-rev of run x (acme/tiny #7). No worktree or branch was deleted.\n"
	if err := writeAbandoned(&b, "x", report); err != nil || b.String() != want {
		t.Errorf("%v: %q", err, b.String())
	}
}
