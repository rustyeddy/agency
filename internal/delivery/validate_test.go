//go:build unix

package delivery

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rustyeddy/agency/engine"
	"github.com/rustyeddy/agency/engine/durable"
	"github.com/rustyeddy/agency/internal/develop"
	"github.com/rustyeddy/agency/internal/llm"
	"github.com/rustyeddy/agency/workflows/sdlc"
)

// validateRig is an admitRig whose check counts its runs and whose validations
// are kept.
type validateRig struct {
	*admitRig
	coder    develop.Coder
	reviewer develop.Reviewer
	reviews  int
	checkLog string
	seen     []develop.Validation
}

func newValidateRig(t *testing.T) *validateRig {
	t.Helper()
	r := &validateRig{admitRig: newAdmitRig(t), checkLog: filepath.Join(t.TempDir(), "checks")}
	coder, reviewer := r.agents()
	r.coder = coder
	r.reviewer = develop.FakeReviewer{Func: func(ctx context.Context, in develop.ReviewInput) (develop.ReviewResult, error) {
		r.reviews++
		return reviewer.Review(ctx, in)
	}}
	return r
}

func (r *validateRig) validate(ctx context.Context, v develop.Validation) (develop.ValidationState, error) {
	r.seen = append(r.seen, v)
	return Validate(ctx, r.journalDir, v)
}

func (r *validateRig) options() develop.DeliverOptions {
	return develop.DeliverOptions{
		Dir: r.path, Journal: r.j, CheckOptions: develop.CheckOptions{Host: true},
		Checks:   []develop.Check{{Argv: []string{"sh", "-c", `echo x >>"$0"`, r.checkLog}}},
		Admit:    func(ctx context.Context, a develop.Admission) error { return Admit(ctx, r.journalDir, a) },
		Validate: r.validate,
		Rounds:   roundRunner{r.journalDir},
	}
}

func (r *validateRig) deliver(ctx context.Context, opts develop.DeliverOptions) (develop.Report, error) {
	return develop.Deliver(ctx, r.checkout, r.plan, r.approval, r.coder, r.reviewer, opts)
}

// resume takes up the run. A maxCalls of zero keeps the run's limit.
func (r *validateRig) resume(runID string, maxCalls int) (develop.Report, error) {
	return develop.Resume(context.Background(), r.checkout, runID, r.coder, r.reviewer, develop.ResumeOptions{
		Dir: filepath.Join(filepath.Dir(r.path), "resumed"), Journal: r.j, Validate: r.validate, MaxCalls: maxCalls,
		Rounds: roundRunner{r.journalDir},
	})
}

func (r *validateRig) checkRuns() int {
	r.t.Helper()
	data, err := os.ReadFile(r.checkLog)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		r.t.Fatal(err)
	}
	return strings.Count(string(data), "x")
}

func (r *validateRig) saved(v develop.Validation) sdlc.ValidationStatus {
	r.t.Helper()
	s, found, err := sdlc.PeekValidation(filepath.Join(r.journalDir, validateStore), validateName(v.Plan.Repo, v.RunID, v.Attempt))
	if err != nil || !found {
		r.t.Fatal(found, err)
	}
	return s
}

// notReplayed fails unless the validation v is left ambiguous, calling nothing.
func (r *validateRig) notReplayed(v develop.Validation, state engine.State) {
	r.t.Helper()
	v.Check = func(context.Context) ([]develop.CheckResult, error) {
		r.t.Error("checked again")
		return nil, errors.New("checked again")
	}
	v.Review = func(context.Context) (develop.Verdict, error) {
		r.t.Error("reviewed again")
		return develop.Verdict{}, errors.New("reviewed again")
	}
	if _, err := Validate(context.Background(), r.journalDir, v); !errors.Is(err, durable.ErrAmbiguousOutcome) {
		r.t.Error(err)
	}
	if got := r.saved(v).State; got != state {
		r.t.Errorf("state %s, not %s", got, state)
	}
}

func TestDeliverValidated(t *testing.T) {
	r := newValidateRig(t)
	report, err := r.deliver(context.Background(), r.options())
	if err != nil || report.Outcome != develop.OutcomeApproved || len(r.seen) != 1 {
		t.Fatalf("%s: %v", report.Outcome, err)
	}
	s := r.saved(r.seen[0])
	if s.State != sdlc.ValidationApproved || s.Pins.Candidate != report.Commit || report.Commit == "" {
		t.Errorf("%s of %q, delivered %q", s.State, s.Pins.Candidate, report.Commit)
	}
}

func TestResumeAfterCommit(t *testing.T) {
	r := newValidateRig(t)
	opts := r.options()
	opts.Validate = func(context.Context, develop.Validation) (develop.ValidationState, error) {
		return "", errors.New("crashed")
	}
	first, err := r.deliver(context.Background(), opts)
	if err == nil || first.Outcome != develop.OutcomeStopped || r.checkRuns() != 0 || r.reviews != 0 {
		t.Fatalf("%s: %v", first.Outcome, err)
	}
	got, err := r.resume(first.RunID, 0)
	if err != nil || got.Outcome != develop.OutcomeApproved {
		t.Fatalf("%s: %v", got.Outcome, err)
	}
	if r.calls != 1 || r.checkRuns() != 1 || r.reviews != 1 || got.Commit != first.Rounds[0].Commit {
		t.Errorf("%d coder calls, %d check runs, %d reviews, commit %s", r.calls, r.checkRuns(), r.reviews, got.Commit)
	}
}

func TestResumeAfterInterruptedCheck(t *testing.T) {
	r := newValidateRig(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// The first run of the check says that it started and then waits to be
	// stopped; a later one passes.
	started := filepath.Join(t.TempDir(), "started")
	opts := r.options()
	opts.Checks = []develop.Check{{Argv: []string{"sh", "-c",
		`echo x >>"$0"; [ -e "$1" ] && exit 0; : >"$1"; exec sleep 60`, r.checkLog, started}}}
	go func() {
		for ctx.Err() == nil {
			if _, err := os.Stat(started); err == nil {
				cancel()
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	first, err := r.deliver(ctx, opts)
	if !errors.Is(err, context.Canceled) || first.Outcome != develop.OutcomeInterrupted || r.checkRuns() != 1 || r.reviews != 0 {
		t.Fatalf("%s, %d check runs, %d reviews: %v", first.Outcome, r.checkRuns(), r.reviews, err)
	}
	got, err := r.resume(first.RunID, 0)
	if err != nil || got.Outcome != develop.OutcomeApproved {
		t.Fatalf("%s: %v", got.Outcome, err)
	}
	if r.calls != 1 || r.checkRuns() != 2 || len(r.seen) != 2 || r.seen[0].Attempt == r.seen[1].Attempt {
		t.Fatalf("%d coder calls, %d check runs, %d validations", r.calls, r.checkRuns(), len(r.seen))
	}
	r.notReplayed(r.seen[0], "checking")
}

func TestResumeAfterInterruptedReview(t *testing.T) {
	r := newValidateRig(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	approving := r.reviewer
	r.reviewer = develop.FakeReviewer{Func: func(ctx context.Context, in develop.ReviewInput) (develop.ReviewResult, error) {
		if ctx.Err() == nil && r.reviews == 0 {
			r.reviews++
			cancel()
			return develop.ReviewResult{}, context.Canceled
		}
		return approving.Review(ctx, in)
	}}
	// The coder's call and the lost review use up the limit.
	opts := r.options()
	opts.MaxCalls = 2
	first, err := r.deliver(ctx, opts)
	if !errors.Is(err, context.Canceled) || first.Outcome != develop.OutcomeInterrupted {
		t.Fatalf("%s: %v", first.Outcome, err)
	}
	// The lost call counts, so there is no room for another review.
	if _, err := r.resume(first.RunID, 0); err == nil || !strings.Contains(err.Error(), "raise MaxCalls") {
		t.Fatal(err)
	}
	if r.reviews != 1 || r.checkRuns() != 1 || len(r.seen) != 1 {
		t.Fatalf("%d reviews, %d check runs, %d validations", r.reviews, r.checkRuns(), len(r.seen))
	}
	got, err := r.resume(first.RunID, 3)
	if err != nil || got.Outcome != develop.OutcomeApproved {
		t.Fatalf("%s: %v", got.Outcome, err)
	}
	if r.calls != 1 || r.checkRuns() != 2 || r.reviews != 2 || len(got.Calls) != 3 {
		t.Fatalf("%d coder calls, %d check runs, %d reviews, %d calls", r.calls, r.checkRuns(), r.reviews, len(got.Calls))
	}
	if len(r.seen) != 2 || r.seen[0].Attempt == r.seen[1].Attempt {
		t.Fatalf("%d validations", len(r.seen))
	}
	r.notReplayed(r.seen[0], "reviewing")
}

func TestValidationFixRounds(t *testing.T) {
	r := newValidateRig(t)
	var feedback []*develop.Feedback
	r.coder = develop.FakeCoder{Func: func(_ context.Context, dir string, task develop.Task) (develop.Result, error) {
		text := "one\n"
		switch f := task.Feedback; {
		case f == nil:
		case len(f.Checks) > 0:
			text = "two\n"
		default:
			text = "three\n"
		}
		feedback = append(feedback, task.Feedback)
		return develop.Result{Summary: "done", Billing: llm.BillingPlan}, os.WriteFile(filepath.Join(dir, "summary.txt"), []byte(text), 0o644)
	}}
	r.reviewer = develop.FakeReviewer{Func: func(_ context.Context, in develop.ReviewInput) (develop.ReviewResult, error) {
		answer := `{"verdict":"APPROVE","commit":"` + in.Commit + `","findings":[]}`
		if strings.Contains(in.Diff, "+two\n") {
			answer = `{"verdict":"BLOCKED","commit":"` + in.Commit + `","findings":[{"blocking":true,"path":"summary.txt","line":1,"problem":"say three"}]}`
		}
		return develop.ReviewResult{Billing: llm.BillingPlan, Answer: answer}, nil
	}}
	opts := r.options()
	opts.Checks = []develop.Check{{Argv: []string{"grep", "-q", "-e", "two", "-e", "three", "summary.txt"}}}
	report, err := r.deliver(context.Background(), opts)
	if err != nil || report.Outcome != develop.OutcomeApproved || len(report.Rounds) != 3 {
		t.Fatalf("%s, %d rounds: %v", report.Outcome, len(report.Rounds), err)
	}
	if len(feedback) != 3 || len(feedback[1].Checks) != 1 || len(feedback[2].Findings) != 1 || feedback[2].Findings[0].Problem != "say three" {
		t.Fatalf("feedback %+v", feedback)
	}
	var states []engine.State
	for _, v := range r.seen {
		states = append(states, r.saved(v).State)
	}
	want := []engine.State{sdlc.ValidationChecksFailed, sdlc.ValidationBlocked, sdlc.ValidationApproved}
	if !slices.Equal(states, want) {
		t.Errorf("states %v", states)
	}
}

func TestChangedWorktreeIsNotApproved(t *testing.T) {
	r := newValidateRig(t)
	approving := r.reviewer
	r.reviewer = develop.FakeReviewer{Func: func(ctx context.Context, in develop.ReviewInput) (develop.ReviewResult, error) {
		if err := os.WriteFile(filepath.Join(r.path, "doc.txt"), []byte("changed\n"), 0o644); err != nil {
			return develop.ReviewResult{}, err
		}
		return approving.Review(ctx, in)
	}}
	report, err := r.deliver(context.Background(), r.options())
	if err == nil || report.Outcome == develop.OutcomeApproved || report.Commit != "" || len(r.seen) != 1 {
		t.Fatalf("%s, commit %q: %v", report.Outcome, report.Commit, err)
	}
	if got := r.saved(r.seen[0]).State; got == sdlc.ValidationApproved {
		t.Errorf("state %s", got)
	}
}

func TestInterruptedPaidReviewIsNotResumed(t *testing.T) {
	r := newValidateRig(t)
	r.reviewer = develop.FakeReviewer{Result: develop.ReviewResult{Billing: llm.BillingPlan}, Err: llm.ErrQuota}
	paid := 0
	opts := r.options()
	opts.MaxUSD = 1
	opts.PaidReviewer = develop.FakePaidReviewer{Price: develop.Quote{Expected: 0.01, Least: 0.01},
		Func: func(context.Context, develop.ReviewInput, develop.Room) (develop.ReviewResult, error) {
			paid++
			return develop.ReviewResult{}, errors.New("lost")
		}}
	first, err := r.deliver(context.Background(), opts)
	if err == nil || first.Outcome != develop.OutcomeStopped || paid != 1 {
		t.Fatalf("%s, %d paid calls: %v", first.Outcome, paid, err)
	}
	if _, err := r.resume(first.RunID, 0); err == nil || !strings.Contains(err.Error(), "unknown cost") {
		t.Fatal(err)
	}
	if r.calls != 1 || paid != 1 || len(r.seen) != 1 {
		t.Errorf("%d coder calls, %d paid calls, %d validations", r.calls, paid, len(r.seen))
	}
}
