package internal

import (
	"context"
	"errors"
	"testing"

	"github.com/rustyeddy/agency/engine"
	"github.com/rustyeddy/agency/engine/durable"
	"github.com/rustyeddy/agency/internal/reviewverdict"
)

// validationTestHost counts the calls and gives the answers it was set up with.
type validationTestHost struct {
	checks, reviews     int
	check               ValidationCheckResult
	review              ValidationReviewResult
	checkErr, reviewErr error
}

func (h *validationTestHost) Check(context.Context, ValidationPins) (ValidationCheckResult, error) {
	h.checks++
	return h.check, h.checkErr
}

func (h *validationTestHost) Review(context.Context, ValidationPins) (ValidationReviewResult, error) {
	h.reviews++
	return h.review, h.reviewErr
}

const validationTestInstance = "val-1"

func validationTestPins() ValidationPins {
	return ValidationPins{RunID: "run", Attempt: "writer.1", Round: 1, Repo: "acme/tiny", PlanDigest: "digest", Base: "base",
		Candidate: "candidate", Branch: "agency/issue-7", Path: []byte("/worktree"), Token: "token",
		Checks: []ValidationCheck{{Argv: []string{"a"}}, {Argv: []string{"b"}}}, Context: []byte(`{}`)}
}

// passing is a host whose checks pass and whose review approves.
func passing() *validationTestHost {
	return &validationTestHost{
		check: ValidationCheckResult{Checks: []ValidationCheckRun{
			{Argv: []string{"a"}, Commit: "candidate"}, {Argv: []string{"b"}, Commit: "candidate"},
		}},
		review: ValidationReviewResult{Commit: "candidate", Verdict: reviewverdict.Approve, VerdictCommit: "candidate"},
	}
}

func validationTestOpen(t *testing.T, dir string, h ValidationHost) *Validation {
	t.Helper()
	store, err := durable.OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	w, err := OpenValidation(ValidationConfig{Store: store, Instance: validationTestInstance, Host: h})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = w.Close() })
	return w
}

func request1(t *testing.T, h *validationTestHost) ValidationStatus {
	t.Helper()
	s, err := validationTestOpen(t, t.TempDir(), h).Request(t.Context(), validationTestPins())
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestApproved(t *testing.T) {
	h := passing()
	s := request1(t, h)
	if s.State != ValidationApproved || h.checks != 1 || h.reviews != 1 || s.Check == nil || s.Review == nil {
		t.Fatalf("%+v, %d checks, %d reviews", s, h.checks, h.reviews)
	}
}

func TestNoPinnedChecks(t *testing.T) {
	h := passing()
	h.check.Checks = nil
	p := validationTestPins()
	p.Checks = nil
	s, err := validationTestOpen(t, t.TempDir(), h).Request(t.Context(), p)
	if err != nil || s.State != ValidationApproved || h.checks != 1 || h.reviews != 1 {
		t.Fatalf("%s, %d checks, %d reviews: %v", s.State, h.checks, h.reviews, err)
	}
}

func TestFailedCheck(t *testing.T) {
	h := passing()
	h.check.Checks = []ValidationCheckRun{{Argv: []string{"a"}, ExitCode: 1, Commit: "candidate", Error: "exit status 1"}}
	if s := request1(t, h); s.State != ValidationChecksFailed || h.reviews != 0 {
		t.Fatalf("%s, %d reviews", s.State, h.reviews)
	}
}

func TestBlocked(t *testing.T) {
	h := passing()
	h.review.Verdict = reviewverdict.Blocked
	h.review.Findings = []reviewverdict.Finding{{Blocking: true, Problem: "no"}}
	if s := request1(t, h); s.State != ValidationBlocked {
		t.Fatal(s.State)
	}
}

func TestResultsThatDoNotApprove(t *testing.T) {
	for name, tt := range map[string]struct {
		change func(*validationTestHost)
		want   engine.State
	}{
		"check of another commit":   {func(h *validationTestHost) { h.check.Checks[1].Commit = "other" }, ValidationChecking},
		"a check is missing":        {func(h *validationTestHost) { h.check.Checks = h.check.Checks[:1] }, ValidationChecking},
		"no checks":                 {func(h *validationTestHost) { h.check.Checks = nil }, ValidationChecking},
		"another command":           {func(h *validationTestHost) { h.check.Checks[1].Argv = []string{"c"} }, ValidationChecking},
		"an early failure":          {func(h *validationTestHost) { h.check.Checks[0].Error = "failed" }, ValidationChecking},
		"review of another commit":  {func(h *validationTestHost) { h.review.Commit = "other" }, ValidationReviewing},
		"verdict of another commit": {func(h *validationTestHost) { h.review.VerdictCommit = "other" }, ValidationReviewing},
		"approval with a blocking finding": {func(h *validationTestHost) {
			h.review.Findings = []reviewverdict.Finding{{Blocking: true, Problem: "no"}}
		}, ValidationReviewing},
		"blocked without a blocking finding": {func(h *validationTestHost) { h.review.Verdict = reviewverdict.Blocked }, ValidationReviewing},
	} {
		t.Run(name, func(t *testing.T) {
			h := passing()
			tt.change(h)
			s := request1(t, h)
			if s.State != tt.want || tt.want == ValidationChecking && h.reviews != 0 {
				t.Errorf("%s, %d reviews", s.State, h.reviews)
			}
		})
	}
}

func TestUnknownOutcomeIsNotReplayed(t *testing.T) {
	for name, tt := range map[string]struct {
		fail            func(*validationTestHost)
		checks, reviews int
	}{
		"check":  {func(h *validationTestHost) { h.checkErr = errors.New("lost") }, 1, 0},
		"review": {func(h *validationTestHost) { h.reviewErr = errors.New("lost") }, 1, 1},
	} {
		t.Run(name, func(t *testing.T) {
			dir, h := t.TempDir(), passing()
			tt.fail(h)
			w := validationTestOpen(t, dir, h)
			if _, err := w.Request(t.Context(), validationTestPins()); !errors.Is(err, durable.ErrPaused) {
				t.Fatal(err)
			}
			if err := w.Close(); err != nil {
				t.Fatal(err)
			}
			h.checkErr, h.reviewErr = nil, nil
			if _, err := validationTestOpen(t, dir, h).Request(t.Context(), validationTestPins()); !errors.Is(err, durable.ErrAmbiguousOutcome) {
				t.Fatal(err)
			}
			if h.checks != tt.checks || h.reviews != tt.reviews {
				t.Errorf("%d checks, %d reviews", h.checks, h.reviews)
			}
		})
	}
}

// cancellingHost cancels the request while its checks run, which still pass.
type cancellingHost struct {
	*validationTestHost
	cancel context.CancelFunc
}

func (h cancellingHost) Check(ctx context.Context, p ValidationPins) (ValidationCheckResult, error) {
	h.cancel()
	return h.validationTestHost.Check(ctx, p)
}

func TestCancelledRequestKeepsCheckResult(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	h := passing()
	w := validationTestOpen(t, t.TempDir(), cancellingHost{h, cancel})
	s, err := w.Request(ctx, validationTestPins())
	if !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if s.State != ValidationReviewing || s.Check == nil || h.reviews != 0 {
		t.Fatalf("%+v, %d reviews", s, h.reviews)
	}
	s, err = w.Request(t.Context(), validationTestPins())
	if err != nil || s.State != ValidationApproved || h.checks != 1 || h.reviews != 1 {
		t.Fatalf("%s, %d checks, %d reviews: %v", s.State, h.checks, h.reviews, err)
	}
}

func TestValidationOtherPinsAreRefused(t *testing.T) {
	h := passing()
	w := validationTestOpen(t, t.TempDir(), h)
	if _, err := w.Request(t.Context(), validationTestPins()); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*ValidationPins){
		"candidate": func(p *ValidationPins) { p.Candidate = "other" },
		"checks":    func(p *ValidationPins) { p.Checks = p.Checks[:1] },
		"context":   func(p *ValidationPins) { p.Context = []byte(`[]`) },
	} {
		p := validationTestPins()
		change(&p)
		if _, err := w.Request(t.Context(), p); err == nil {
			t.Errorf("%s: taken up", name)
		}
	}
	if h.checks != 1 || h.reviews != 1 {
		t.Errorf("%d checks, %d reviews", h.checks, h.reviews)
	}
}

func TestPeek(t *testing.T) {
	dir, h := t.TempDir(), passing()
	if _, found, err := PeekValidation(dir, validationTestInstance); err != nil || found {
		t.Fatal(found, err)
	}
	w := validationTestOpen(t, dir, h)
	if _, err := w.Request(t.Context(), validationTestPins()); err != nil {
		t.Fatal(err)
	}
	// While it is open.
	s, found, err := PeekValidation(dir, validationTestInstance)
	if err != nil || !found || s.State != ValidationApproved || !s.Pins.Equal(validationTestPins()) || s.Review == nil {
		t.Fatalf("%+v %t %v", s, found, err)
	}
	if h.checks != 1 || h.reviews != 1 {
		t.Errorf("%d checks, %d reviews", h.checks, h.reviews)
	}
}
