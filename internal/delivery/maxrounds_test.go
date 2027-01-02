//go:build unix

package delivery

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rustyeddy/agency/internal/develop"
	"github.com/rustyeddy/agency/internal/llm"
)

// A limit that Deliver would refuse gets no preview.
func TestPlanStartRefusesMaxRounds(t *testing.T) {
	for _, n := range []int{-1, develop.MaxRoundsLimit + 1} {
		_, err := Service{JournalDir: t.TempDir()}.PlanStart(context.Background(), StartRequest{RunOptions: RunOptions{MaxRounds: n}})
		if err == nil || !strings.Contains(err.Error(), "MaxRounds") {
			t.Errorf("%d: %v", n, err)
		}
	}
}

// moreRounds is a rig whose coder changes something at every call and whose
// review blocks until it is the approveAt-th one.
type moreRounds struct {
	roundRig
	feedback  []*develop.Feedback
	approveAt int
	sessions  int
}

func newMoreRounds(t *testing.T, approveAt int) *moreRounds {
	t.Helper()
	r := &moreRounds{roundRig: newRoundRig(t), approveAt: approveAt}
	r.coder = develop.FakeCoder{Func: func(_ context.Context, dir string, task develop.Task) (develop.Result, error) {
		r.feedback = append(r.feedback, task.Feedback)
		return develop.Result{Billing: llm.BillingPlan},
			os.WriteFile(filepath.Join(dir, "summary.txt"), []byte(strings.Repeat("x", len(r.feedback))), 0o644)
	}}
	r.reviewer = develop.FakeReviewer{Func: func(_ context.Context, in develop.ReviewInput) (develop.ReviewResult, error) {
		r.reviews++
		answer := `{"verdict":"APPROVE","commit":"` + in.Commit + `","findings":[]}`
		if r.reviews != r.approveAt {
			answer = `{"verdict":"BLOCKED","commit":"` + in.Commit + `","findings":[{"blocking":true,"path":"summary.txt","line":1,"problem":"problem ` +
				strings.Repeat("i", r.reviews) + `"}]}`
		}
		return develop.ReviewResult{Billing: llm.BillingPlan, Answer: answer}, nil
	}}
	return r
}

// more resumes the run in a new directory.
func (r *moreRounds) more(runID string, opts develop.ResumeOptions) (develop.Report, error) {
	r.sessions++
	opts.Dir = filepath.Join(filepath.Dir(r.path), "more"+strings.Repeat("i", r.sessions))
	if opts.Journal == nil {
		opts.Journal = r.j
	}
	opts.Validate, opts.Rounds = r.validate, roundRunner{r.journalDir}
	return develop.Resume(context.Background(), r.checkout, runID, r.coder, r.reviewer, opts)
}

func (r *moreRounds) blocked() develop.Report {
	r.t.Helper()
	report, err := r.deliver(context.Background(), r.options())
	if err == nil || report.Outcome != develop.OutcomeBlocked || len(report.Rounds) != 3 {
		r.t.Fatalf("%s: %v", report.Outcome, err)
	}
	return report
}

func TestMoreRoundsAfterABlockingReview(t *testing.T) {
	r := newMoreRounds(t, 4)
	first := r.blocked()
	checks := r.checkRuns()
	got, err := r.more(first.RunID, develop.ResumeOptions{MaxRounds: 4, MaxCalls: 8})
	if err != nil || got.Outcome != develop.OutcomeApproved || len(got.Rounds) != 4 {
		t.Fatalf("%s, %d rounds: %v", got.Outcome, len(got.Rounds), err)
	}
	// One coder call and one review more, and checks of the new commit only.
	if len(r.feedback) != 4 || r.reviews != 4 || len(got.Calls) != 8 || r.checkRuns() != checks+1 {
		t.Errorf("%d coder calls, %d reviews, %d calls, %d check runs after %d", len(r.feedback), r.reviews, len(got.Calls), r.checkRuns(), checks)
	}
	if f := r.feedback[3]; f == nil || len(f.Findings) != 1 || f.Findings[0].Problem != "problem iii" {
		t.Errorf("feedback %+v", f)
	}
}

func TestMoreRoundsAfterAFailedCheck(t *testing.T) {
	r := newMoreRounds(t, 1)
	opts := r.options()
	// It passes from the fourth commit on.
	opts.Checks = []develop.Check{{Argv: []string{"sh", "-c", `echo x >>"$0"; grep -q xxxx summary.txt`, r.checkLog}}}
	first, err := r.deliver(context.Background(), opts)
	if err == nil || first.Outcome != develop.OutcomeBlocked || r.checkRuns() != 3 || r.reviews != 0 {
		t.Fatalf("%s: %v", first.Outcome, err)
	}
	got, err := r.more(first.RunID, develop.ResumeOptions{MaxRounds: 4})
	if err != nil || got.Outcome != develop.OutcomeApproved || len(r.feedback) != 4 || r.reviews != 1 || r.checkRuns() != 4 {
		t.Fatalf("%s, %d coder calls, %d reviews, %d check runs: %v", got.Outcome, len(r.feedback), r.reviews, r.checkRuns(), err)
	}
	if f := r.feedback[3]; f == nil || len(f.Checks) != 1 || f.Checks[0].Commit != first.Rounds[2].Commit {
		t.Errorf("feedback %+v", f)
	}
}

func TestMoreRoundsTwice(t *testing.T) {
	r := newMoreRounds(t, 5)
	first := r.blocked()
	got, err := r.more(first.RunID, develop.ResumeOptions{MaxRounds: 4, MaxCalls: 10})
	if err == nil || got.Outcome != develop.OutcomeBlocked || len(got.Rounds) != 4 || !strings.Contains(err.Error(), "after 3 fix rounds") {
		t.Fatalf("%s: %v", got.Outcome, err)
	}
	if _, err := r.more(first.RunID, develop.ResumeOptions{}); err == nil || !strings.Contains(err.Error(), "--max-rounds 5") {
		t.Fatal(err)
	}
	got, err = r.more(first.RunID, develop.ResumeOptions{MaxRounds: 5})
	if err != nil || got.Outcome != develop.OutcomeApproved || len(got.Rounds) != 5 || len(r.feedback) != 5 || r.reviews != 5 {
		t.Fatalf("%s: %v", got.Outcome, err)
	}
}

// The process dies after the first record of the new session and before the
// round workflow has the session.
func TestMoreRoundsKilledBeforeTheWorkflowGoesOn(t *testing.T) {
	r := newMoreRounds(t, 4)
	first := r.blocked()
	func() {
		defer func() {
			p := recover()
			if _, ok := p.(killed); !ok {
				t.Fatalf("not killed: %v", p)
			}
		}()
		got, err := r.more(first.RunID, develop.ResumeOptions{MaxRounds: 4, MaxCalls: 8,
			Journal: &dying{Journal: r.j, mark: `"max_rounds":4`, stored: true}})
		t.Fatalf("ended: %s: %v", got.Outcome, err)
	}()
	if len(r.feedback) != 3 {
		t.Fatalf("%d coder calls", len(r.feedback))
	}
	got, err := r.more(first.RunID, develop.ResumeOptions{})
	if err != nil || got.Outcome != develop.OutcomeApproved || len(got.Rounds) != 4 || len(r.feedback) != 4 || r.reviews != 4 {
		t.Fatalf("%s, %d coder calls: %v", got.Outcome, len(r.feedback), err)
	}
}

func TestMoreRoundsBeforeTheRunWasBlocked(t *testing.T) {
	r := newMoreRounds(t, 4)
	work := r.coder
	r.coder = develop.FakeCoder{Func: func(ctx context.Context, dir string, task develop.Task) (develop.Result, error) {
		if len(r.feedback) == 1 {
			r.coder = work
			return develop.Result{Billing: llm.BillingPlan}, os.ErrInvalid
		}
		return work.Code(ctx, dir, task)
	}}
	opts := r.options()
	opts.MaxCalls = 10
	first, err := r.deliver(context.Background(), opts)
	if err == nil || first.Outcome != develop.OutcomeStopped {
		t.Fatalf("%s: %v", first.Outcome, err)
	}
	got, err := r.more(first.RunID, develop.ResumeOptions{MaxRounds: 4})
	if err != nil || got.Outcome != develop.OutcomeApproved || len(got.Rounds) != 4 {
		t.Fatalf("%s, %d rounds: %v", got.Outcome, len(got.Rounds), err)
	}
}
