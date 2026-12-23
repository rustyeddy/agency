//go:build unix

package develop

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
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
	report, err := Deliver(context.Background(), checkout, plan,
		Approval{PlanDigest: plan.Digest(), Approver: "tester"}, coder, CodexReviewer{},
		DeliverOptions{Dir: filepath.Join(t.TempDir(), "wt"), Timeout: 20 * time.Minute,
			CheckOptions: CheckOptions{Image: "docker.io/library/golang:1.25.1-bookworm"},
			Checks:       []Check{check("go", "vet", "./..."), check("go", "test", "./...")}})
	for i, r := range report.Rounds {
		t.Logf("round %d: commit %s, checks %d (last error %q), verdict %+v, summary %q",
			i+1, r.Commit, len(r.Checks), r.Checks[len(r.Checks)-1].Err, r.Verdict, r.Summary)
	}
	t.Logf("calls %+v", report.Calls)
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Rounds) != 3 || report.Rounds[0].Verdict != nil || report.Rounds[1].Verdict == nil ||
		report.Rounds[1].Verdict.Verdict != VerdictBlocked || report.Commit != report.Rounds[2].Commit {
		t.Errorf("report = %+v", report)
	}
}
