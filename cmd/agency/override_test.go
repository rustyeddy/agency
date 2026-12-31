//go:build unix

package main

import (
	"context"
	"strings"
	"testing"

	"github.com/rustyeddy/agency/internal/develop"
	"github.com/rustyeddy/agency/internal/llm"
)

// blockedRun takes the rig's plan to a run that the review blocks.
func blockedRun(r *devRig) devReport {
	r.t.Helper()
	coders, lines := 0, ""
	r.coder = nil
	newAgents = func(string, string) (develop.Coder, develop.Reviewer) {
		return develop.FakeCoder{Func: func(_ context.Context, dir string, _ develop.Task) (develop.Result, error) {
				coders++
				lines += "x\n"
				r.write(dir+"/summary.txt", lines)
				return develop.Result{Summary: "done", Billing: llm.BillingPlan}, nil
			}}, develop.FakeReviewer{Func: func(_ context.Context, in develop.ReviewInput) (develop.ReviewResult, error) {
				return develop.ReviewResult{Billing: llm.BillingPlan, Answer: `{"verdict":"BLOCKED","commit":"` + in.Commit +
					`","findings":[{"blocking":true,"path":"summary.txt","line":1,"problem":"private\u001b[2J problem"}]}`}, nil
			}}
	}
	out, err := r.start("--host-checks", "--approve", r.digest())
	if err == nil {
		r.t.Fatalf("approved:\n%s", out)
	}
	run := decodeReport(r.t, out)
	if run.Outcome != "blocked" {
		r.t.Fatalf("%v\n%s", err, out)
	}
	return run
}

func TestDevelopOverride(t *testing.T) {
	r := newDevRig(t)
	old := operatorName
	t.Cleanup(func() { operatorName = old })
	operatorName = func() (string, error) { return "op", nil }
	run := blockedRun(r)

	if _, err := runCLI(t, "develop", "publish", run.RunID); err == nil {
		t.Fatal("a blocked run was previewed")
	}
	if _, err := runCLI(t, "develop", "override", run.RunID, "--reason", " "); err == nil {
		t.Error("a blank reason")
	}
	before := fileBytes(t, r.state)
	out, err := runCLI(t, "develop", "override", "tiny", "7", "--reason", "accepted\u202e")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for _, want := range []string{run.RunID, "BLOCKED", `["true"] passed (exit 0)`, "Blocking findings to waive (1)",
		`private\u001b[2J problem`, "Operator:   op", `accepted\u202e`, "Nothing was recorded"} {
		if !strings.Contains(out, want) {
			t.Errorf("the preview lacks %q:\n%s", want, out)
		}
	}
	if strings.ContainsAny(out, "\x1b\u202e") {
		t.Errorf("not escaped: %q", out)
	}
	if got := fileBytes(t, r.state); len(got) != len(before) {
		t.Errorf("the preview wrote: %d files, then %d", len(before), len(got))
	} else {
		for path, data := range before {
			if got[path] != data {
				t.Errorf("the preview changed %s", path)
			}
		}
	}
	_, digest, ok := strings.Cut(out, "--approve ")
	if !ok {
		t.Fatalf("no digest:\n%s", out)
	}
	digest = strings.TrimSpace(digest)
	if _, err := runCLI(t, "develop", "override", run.RunID, "--reason", "another", "--approve", digest); err == nil {
		t.Fatal("another reason was recorded")
	}
	out, err = runCLI(t, "develop", "override", run.RunID, "--reason", "accepted\u202e", "--approve", digest)
	if err != nil || !strings.Contains(out, "Nothing was published or merged") {
		t.Fatalf("%v\n%s", err, out)
	}

	for _, command := range []string{"status", "show"} {
		out, err = runCLI(t, "develop", command, run.RunID)
		if err != nil || !strings.Contains(out, "APPROVED (OPERATOR OVERRIDE)") || !strings.Contains(out, "Approved by operator op") ||
			!strings.Contains(out, "1 blocking finding") || strings.ContainsAny(out, "\x1b\u202e") {
			t.Errorf("%s: %v\n%s", command, err, out)
		}
	}
	if out, err = runCLI(t, "develop", "list"); err != nil || !strings.Contains(out, "OPERATOR OVERRIDE") {
		t.Errorf("list: %v\n%s", err, out)
	}
	out, err = runCLI(t, "develop", "publish", run.RunID)
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	_, body, _ := strings.Cut(out, "----- body -----")
	body, after, _ := strings.Cut(body, "----- end of body -----")
	if !strings.Contains(body, "Operator override") || strings.Contains(body, "private") || strings.Contains(body, "accepted") ||
		!strings.Contains(after, "OPERATOR OVERRIDE by op") || !strings.Contains(after, "blocking \"summary.txt\"") {
		t.Errorf("publish preview:\n%s", out)
	}
	if _, err = runCLI(t, "develop", "revise", run.RunID, "--pr-comment", "1"); err == nil || !strings.Contains(err.Error(), "operator override") {
		t.Errorf("revise: %v", err)
	}
}
