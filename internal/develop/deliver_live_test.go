//go:build unix

package develop

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rustyeddy/agency/internal/journal"
	"github.com/rustyeddy/agency/internal/llm"
)

// A live run of the whole loop: it calls Claude Code once and Codex twice, on
// the operator's plans, and runs the checks in Podman. The first two rounds are
// scripted so that both ways back to the coder are taken: a failing check, then
// a change that passes the checks but not the plan, which only the reviewer can
// see. The third round is the real coder's.
func TestLiveDeliver(t *testing.T) {
	if os.Getenv("AGENCY_LIVE_DELIVER") != "1" {
		t.Skip("set AGENCY_LIVE_DELIVER=1 and AGENCY_PODMAN_TESTS=1 to call models")
	}
	checkout, _ := newCheckout(t)
	write(t, filepath.Join(checkout, "go.mod"), "module example.invalid/greet\n\ngo 1.25\n", 0o644)
	write(t, filepath.Join(checkout, "greet.go"), "// Package greet makes greetings.\npackage greet\n", 0o644)
	gitT(t, checkout, "add", "go.mod", "greet.go")
	gitT(t, checkout, "commit", "-q", "-m", "greet: start")
	plan := planFor(gitT(t, checkout, "rev-parse", "HEAD"))
	plan.Body = "Add `func Greet(name string) string` to greet.go. It returns \"Hello, NAME!\". " +
		"If name is empty or only white space it returns \"Hello, world!\". " +
		"Add greet_test.go covering a name, the empty string and white space."

	const test = "package greet\n\nimport \"testing\"\n\nfunc TestGreet(t *testing.T) {\n\tif got := Greet(\"Ann\"); got != \"Hello, Ann!\" {\n\t\tt.Error(got)\n\t}\n}\n"
	source := func(greeting string) string {
		return "// Package greet makes greetings.\npackage greet\n\n// Greet greets name.\nfunc Greet(name string) string { return \"" + greeting + ", \" + name + \"!\" }\n"
	}
	real, calls := &ClaudeCoder{Timeout: 5 * time.Minute, TokenEnv: os.Getenv("AGENCY_CLAUDE_TOKEN_ENV")}, 0
	coder := FakeCoder{Func: func(ctx context.Context, dir string, task Task) (Result, error) {
		calls++
		switch calls {
		case 1:
			return FakeCoder{Files: map[string]string{"greet.go": source("Goodbye"), "greet_test.go": test}}.Code(ctx, dir, task)
		case 2:
			return FakeCoder{Files: map[string]string{"greet.go": source("Hello")}}.Code(ctx, dir, task)
		}
		return real.Code(ctx, dir, task)
	}}
	j, err := journal.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	report, err := Deliver(context.Background(), checkout, plan,
		Approval{PlanDigest: plan.Digest(), Approver: "tester"}, coder, CodexReviewer{},
		DeliverOptions{Dir: filepath.Join(t.TempDir(), "wt"), Journal: j, Timeout: 20 * time.Minute, Rounds: testRunner(t),
			CheckOptions: CheckOptions{Image: "docker.io/library/golang:1.25.1-bookworm"},
			Checks:       []Check{check("go", "vet", "./..."), check("go", "test", "./...")}})
	for i, r := range report.Rounds {
		t.Log(describeRound(i, r))
	}
	t.Logf("calls %+v", report.Calls)
	if err != nil {
		t.Fatalf("Deliver: %v", err)
	}
	if err := liveSequence(report, 2); err != nil {
		t.Errorf("%v; report = %+v", err, report)
	}
}

// A live run of the paid fallback, billed to an OpenRouter key: both plans are
// scripted to be out of quota, so the real paid coder and reviewer do the work.
// AGENCY_LIVE_PAID names the variable that holds the key.
func TestLivePaid(t *testing.T) {
	keyEnv := os.Getenv("AGENCY_LIVE_PAID")
	if keyEnv == "" {
		t.Skip("set AGENCY_LIVE_PAID to the name of a variable holding an OpenRouter key to make paid calls")
	}
	checkout, _ := newCheckout(t)
	write(t, filepath.Join(checkout, "go.mod"), "module example.invalid/greet\n\ngo 1.25\n", 0o644)
	write(t, filepath.Join(checkout, "greet.go"), "// Package greet makes greetings.\npackage greet\n", 0o644)
	gitT(t, checkout, "add", "go.mod", "greet.go")
	gitT(t, checkout, "commit", "-q", "-m", "greet: start")
	plan := planFor(gitT(t, checkout, "rev-parse", "HEAD"))
	plan.Body = "Add `func Greet(name string) string` to greet.go. It returns \"Hello, NAME!\". Change nothing else."
	j, err := journal.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const limit = 0.92
	prices := &Prices{}
	report, err := Deliver(context.Background(), checkout, plan, Approval{PlanDigest: plan.Digest(), Approver: "tester"},
		FakeCoder{Err: llm.ErrQuota, Result: Result{Billing: llm.BillingPlan}},
		FakeReviewer{Err: llm.ErrQuota, Result: ReviewResult{Billing: llm.BillingPlan}},
		DeliverOptions{Dir: filepath.Join(t.TempDir(), "wt"), Journal: j, Timeout: 10 * time.Minute, MaxUSD: limit, MaxCalls: 4, Rounds: testRunner(t),
			PaidCoder:    &OpenRouterCoder{KeyEnv: keyEnv, Prices: prices, Timeout: 5 * time.Minute},
			PaidReviewer: OpenRouterReviewer{KeyEnv: keyEnv, Prices: prices},
			CheckOptions: CheckOptions{Image: "docker.io/library/golang:1.25.1-bookworm"},
			Checks:       []Check{check("go", "vet", "./...")}})
	for i, r := range report.Rounds {
		t.Log(describeRound(i, r))
	}
	for _, c := range report.Calls {
		if c.CostUSD != nil {
			t.Logf("%s, %s: $%.6f", c.Role, c.Billing, *c.CostUSD)
		} else {
			t.Logf("%s, %s: cost unknown", c.Role, c.Billing)
		}
	}
	if err != nil {
		t.Fatalf("Deliver: %v", err)
	}
	if len(report.Calls) != 4 || report.MeteredUSD == nil || !(*report.MeteredUSD > 0 && *report.MeteredUSD <= capCeiling*limit) {
		t.Errorf("report = %+v", report)
	}
}

// describeRound is one log line about a round, which may have run no check.
func describeRound(i int, r Round) string {
	last := ""
	if n := len(r.Checks); n > 0 {
		last = r.Checks[n-1].Err
	}
	return fmt.Sprintf("round %d: commit %s, checks %d (last error %q), verdict %+v, summary %q",
		i+1, r.Commit, len(r.Checks), last, r.Verdict, r.Summary)
}

// liveSequence fails unless round 1 failed a check on its commit, round 2
// passed all checks and was blocked, and round 3 passed and was approved.
func liveSequence(report Report, checks int) error {
	if len(report.Rounds) != 3 {
		return fmt.Errorf("%d rounds, want 3", len(report.Rounds))
	}
	for i, r := range report.Rounds {
		if len(r.Checks) == 0 {
			return fmt.Errorf("round %d ran no check", i+1)
		}
		for j, c := range r.Checks {
			if c.Commit != r.Commit {
				return fmt.Errorf("round %d check %d ran on %s, not %s", i+1, j+1, c.Commit, r.Commit)
			}
			if failed := c.Err != ""; failed != (i == 0 && j == len(r.Checks)-1) {
				return fmt.Errorf("round %d check %d: error %q", i+1, j+1, c.Err)
			}
		}
		if i > 0 && len(r.Checks) != checks {
			return fmt.Errorf("round %d ran %d of %d checks", i+1, len(r.Checks), checks)
		}
	}
	r := report.Rounds
	switch {
	case r[0].Verdict != nil:
		return errors.New("round 1 was reviewed")
	case r[1].Verdict == nil || r[1].Verdict.Verdict != VerdictBlocked:
		return errors.New("round 2 was not blocked")
	case r[2].Verdict == nil || r[2].Verdict.Verdict != VerdictApprove:
		return errors.New("round 3 was not approved")
	case report.Commit != r[2].Commit:
		return errors.New("the report does not name round 3's commit")
	}
	return nil
}

// The live test's own checking, without models.
func TestLiveSequence(t *testing.T) {
	bare := Report{Rounds: []Round{{}, {}, {}}}
	if got := describeRound(0, bare.Rounds[0]); !strings.Contains(got, "checks 0") {
		t.Errorf("describeRound = %q", got)
	}
	if err := liveSequence(bare, 1); err == nil {
		t.Error("rounds without checks passed")
	}
	round := func(commit, failure, verdict string) Round {
		r := Round{Commit: commit, Checks: []CheckResult{{Commit: commit, Err: failure}}}
		if verdict != "" {
			r.Verdict = &Verdict{Verdict: verdict}
		}
		return r
	}
	good := func() Report {
		return Report{Commit: "c", Rounds: []Round{round("a", "failed", ""), round("b", "", VerdictBlocked), round("c", "", VerdictApprove)}}
	}
	if err := liveSequence(good(), 1); err != nil {
		t.Error(err)
	}
	for name, spoil := range map[string]func(*Report){
		"round 1 passed": func(r *Report) { r.Rounds[0].Checks[0].Err = "" },
		"round 2 failed": func(r *Report) { r.Rounds[1].Checks[0].Err = "x" },
		"other commit":   func(r *Report) { r.Rounds[2].Checks[0].Commit = "a" },
		"not approved":   func(r *Report) { r.Rounds[2].Verdict = nil },
		"not the commit": func(r *Report) { r.Commit = "b" },
	} {
		r := good()
		spoil(&r)
		if err := liveSequence(r, 1); err == nil {
			t.Errorf("%s passed", name)
		}
	}
}
