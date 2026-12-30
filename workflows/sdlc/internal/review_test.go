package internal

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/rustyeddy/agency/engine"
	"github.com/rustyeddy/agency/engine/durable"
	"github.com/rustyeddy/agency/engine/enginetest"
	"github.com/rustyeddy/agency/github"
)

const (
	firstSHA  = "1111111111111111111111111111111111111111"
	secondSHA = "2222222222222222222222222222222222222222"
)

var pr = github.PullRequestID{Repo: "owner/docs", Number: 7}

// world is the fake pull request and reviewer.
type world struct {
	head    github.Head
	check   string // conclusion of the one check run
	reads   int
	headErr error // returned by Head
	inputs  []Input
	review  func(Input) (Verdict, error) // nil approves
}

func newWorld() *world {
	return &world{head: github.Head{PR: pr, State: github.StateOpen, SHA: firstSHA}, check: "failure"}
}

func (w *world) Head(context.Context, github.PullRequestID) (github.Head, error) {
	w.reads++
	return w.head, w.headErr
}

func (w *world) Evidence(context.Context, github.PullRequestID) (github.Evidence, error) {
	w.reads++
	return github.Evidence{
		Head:      w.head,
		CheckRuns: []github.CheckRun{{Name: "build", Status: "completed", Conclusion: w.check}},
	}, nil
}

func (w *world) Review(_ context.Context, in Input) (Verdict, error) {
	w.inputs = append(w.inputs, in)
	if w.review != nil {
		return w.review(in)
	}
	return approve(in)
}

func approve(in Input) (Verdict, error) {
	return Verdict{Verdict: VerdictApprove, Commit: in.Evidence.Head.SHA}, nil
}

type reviewTestHost struct {
	*testing.T
	world *world
	cfg   ReviewConfig
	w     *ReviewWorkflow
}

func reviewTestNewHost(t *testing.T) *reviewTestHost {
	t.Helper()
	store, err := durable.OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	world := newWorld()
	h := &reviewTestHost{T: t, world: world, cfg: ReviewConfig{
		Store: store, Instance: "review-7", PR: pr, Reader: world, Reviewer: world,
		Clock: enginetest.NewClock(time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)),
	}}
	h.open()
	return h
}

func (h *reviewTestHost) open() {
	h.Helper()
	w, err := OpenReview(h.cfg)
	if err != nil {
		h.Fatal(err)
	}
	h.w = w
	h.Cleanup(func() { _ = w.Close() })
}

func (h *reviewTestHost) reopen() {
	h.Helper()
	if err := h.w.Close(); err != nil {
		h.Fatal(err)
	}
	h.open()
}

func (h *reviewTestHost) request(id string) {
	h.Helper()
	if err := h.w.RequestReview(h.Context(), id); err != nil {
		h.Fatal(err)
	}
}

func (h *reviewTestHost) refresh() {
	h.Helper()
	if err := h.w.Refresh(h.Context()); err != nil {
		h.Fatal(err)
	}
}

func (h *reviewTestHost) step() {
	h.Helper()
	if progressed, err := h.w.Step(h.Context()); err != nil || !progressed {
		h.Fatalf("step: progressed %v, %v", progressed, err)
	}
}

// drain steps until there is no more work.
func (h *reviewTestHost) drain() {
	h.Helper()
	for range 100 {
		progressed, err := h.w.Step(h.Context())
		if err != nil {
			h.Fatal(err)
		}
		if !progressed {
			return
		}
	}
	h.Fatal("the work does not end")
}

func (h *reviewTestHost) want(state engine.State, verdict string) ReviewStatus {
	h.Helper()
	s := h.w.Status()
	got := ""
	if s.Verdict != nil {
		got = s.Verdict.Verdict
	}
	if s.State != state || got != verdict {
		h.Fatalf("state %s, verdict %q (failure %q); want %s, %q", s.State, got, s.Failure, state, verdict)
	}
	return s
}

func (h *reviewTestHost) wantReviews(n int) {
	h.Helper()
	if len(h.world.inputs) != n {
		h.Fatalf("%d reviews, want %d", len(h.world.inputs), n)
	}
}

func TestOpenReadsNothingAndKeepsItsPullRequest(t *testing.T) {
	h := reviewTestNewHost(t)
	h.reopen()
	if h.world.reads != 0 || len(h.world.inputs) != 0 {
		t.Fatalf("opening made %d reads and %d reviews", h.world.reads, len(h.world.inputs))
	}
	h.want(AwaitingReview, "")
	if err := h.w.Close(); err != nil {
		t.Fatal(err)
	}
	other := h.cfg
	other.PR.Number = 8
	if w, err := OpenReview(other); err == nil {
		_ = w.Close()
		t.Fatal("the instance was opened for another pull request")
	}
	h.open() // The refusal released the instance.
}

func TestRefreshSchedulesNoReview(t *testing.T) {
	h := reviewTestNewHost(t)
	h.refresh()
	h.drain()
	s := h.want(AwaitingReview, "")
	if s.Head == nil || s.Head.SHA != firstSHA {
		t.Fatalf("head %+v", s.Head)
	}
	h.wantReviews(0)
}

func TestPendingReviewSurvivesReopening(t *testing.T) {
	h := reviewTestNewHost(t)
	h.request("a")
	h.step() // The request commits the action.
	h.reopen()
	h.wantReviews(0)
	h.drain()
	s := h.want(Reviewed, VerdictApprove)
	h.wantReviews(1)
	in := h.world.inputs[0]
	if in.RequestID != "a" || in.Evidence.Head.SHA != firstSHA || in.Evidence.CheckRuns[0].Conclusion != "failure" {
		t.Fatalf("input %+v", in)
	}
	if s.RequestID != "a" || s.Evidence.Head.SHA != firstSHA {
		t.Fatalf("status %+v", s)
	}
	h.reopen()
	h.want(Reviewed, VerdictApprove)
}

func TestSameRequestAndSameHeadAgain(t *testing.T) {
	h := reviewTestNewHost(t)
	h.request("a")
	h.request("a")
	h.drain()
	h.request("a")
	h.drain()
	h.wantReviews(1)

	h.world.check = "success"
	h.request("b")
	h.step()
	h.want(Reviewing, "")
	h.drain()
	s := h.want(Reviewed, VerdictApprove)
	h.wantReviews(2)
	if s.RequestID != "b" || s.Evidence.CheckRuns[0].Conclusion != "success" || h.world.inputs[1].Evidence.CheckRuns[0].Conclusion != "success" {
		t.Fatalf("evidence was not fresh: %+v", s.Evidence)
	}
}

func TestChangedOrClosedHeadClearsTheVerdict(t *testing.T) {
	for name, change := range map[string]func(*github.Head){
		"moved":  func(h *github.Head) { h.SHA = secondSHA },
		"closed": func(h *github.Head) { h.State = github.StateClosed },
	} {
		t.Run(name, func(t *testing.T) {
			h := reviewTestNewHost(t)
			h.request("a")
			h.drain()
			h.refresh()
			h.drain()
			h.want(Reviewed, VerdictApprove)
			change(&h.world.head)
			h.refresh()
			h.drain()
			if s := h.want(AwaitingReview, ""); s.Evidence != nil {
				t.Fatalf("evidence kept: %+v", s.Evidence)
			}
			h.wantReviews(1)
		})
	}
}

func TestRequestOnClosedPullRequest(t *testing.T) {
	h := reviewTestNewHost(t)
	h.world.head.State = github.StateClosed
	h.request("a")
	h.drain()
	h.want(AwaitingReview, "")
	h.wantReviews(0)
}

func TestStaleBeforeReview(t *testing.T) {
	h := reviewTestNewHost(t)
	h.request("a")
	h.step()
	h.world.head.SHA = secondSHA
	h.drain()
	s := h.want(AwaitingReview, "")
	h.wantReviews(0)
	if s.Head.SHA != secondSHA {
		t.Fatalf("head %+v", s.Head)
	}
}

func TestStaleDuringReview(t *testing.T) {
	for name, change := range map[string]func(*github.Head){
		"moved":  func(h *github.Head) { h.SHA = secondSHA },
		"closed": func(h *github.Head) { h.State = github.StateClosed },
	} {
		t.Run(name, func(t *testing.T) {
			h := reviewTestNewHost(t)
			h.world.review = func(in Input) (Verdict, error) {
				change(&h.world.head)
				return approve(in)
			}
			h.request("a")
			h.drain()
			h.want(AwaitingReview, "")
			h.wantReviews(1)
		})
	}
}

func TestUnusableReviewGivesNoVerdict(t *testing.T) {
	blocking := []Finding{{Blocking: true, Problem: "wrong"}}
	for name, review := range map[string]func(*reviewTestHost, Input) (Verdict, error){
		"other commit": func(*reviewTestHost, Input) (Verdict, error) {
			return Verdict{Verdict: VerdictApprove, Commit: secondSHA}, nil
		},
		"approve with blocker": func(_ *reviewTestHost, in Input) (Verdict, error) {
			return Verdict{Verdict: VerdictApprove, Commit: in.Evidence.Head.SHA, Findings: blocking}, nil
		},
		"blocked without blocker": func(_ *reviewTestHost, in Input) (Verdict, error) {
			return Verdict{Verdict: VerdictBlocked, Commit: in.Evidence.Head.SHA}, nil
		},
		"reviewer error": func(*reviewTestHost, Input) (Verdict, error) {
			return Verdict{}, errors.New("no model")
		},
		"failed read": func(h *reviewTestHost, in Input) (Verdict, error) {
			h.world.headErr = errors.New("no network")
			return approve(in)
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := reviewTestNewHost(t)
			h.world.review = func(in Input) (Verdict, error) { return review(h, in) }
			h.request("a")
			h.drain()
			if s := h.want(AwaitingReview, ""); s.Failure == "" {
				t.Fatal("no failure recorded")
			}
		})
	}
}

func TestBlockedVerdict(t *testing.T) {
	h := reviewTestNewHost(t)
	h.world.review = func(in Input) (Verdict, error) {
		return Verdict{Verdict: VerdictBlocked, Commit: in.Evidence.Head.SHA, Findings: []Finding{{Blocking: true, Problem: "wrong"}}}, nil
	}
	h.request("a")
	h.drain()
	h.want(Reviewed, VerdictBlocked)
}

// probe calls onNow whenever the runner or the workflow reads the time.
type probe struct {
	engine.Clock
	onNow func()
}

func (p probe) Now() time.Time {
	p.onNow()
	return p.Clock.Now()
}

// The adapter's read and the acceptance of its result are one step for other
// observations, so an older one cannot be accepted after it.
func TestResultIsOrderedWithObservations(t *testing.T) {
	h := reviewTestNewHost(t)
	held := func() bool {
		if h.w.observing.TryLock() {
			h.w.observing.Unlock()
			return false
		}
		return true
	}
	if err := h.w.Close(); err != nil {
		t.Fatal(err)
	}
	var atNow bool
	h.cfg.Clock = probe{Clock: h.cfg.Clock, onNow: func() { atNow = held() }}
	h.open()
	h.world.review = func(in Input) (Verdict, error) {
		h.refresh() // Would deadlock if the reviewer ran with the lock held.
		return approve(in)
	}
	h.request("a")
	h.step()
	h.step() // The review.
	if !atNow {
		t.Fatal("the result was accepted out of order with observations")
	}
	if held() {
		t.Fatal("the step did not release the observations")
	}
	h.drain()
	h.want(Reviewed, VerdictApprove)
}

func TestAbbreviatedHeadIsRefused(t *testing.T) {
	h := reviewTestNewHost(t)
	h.world.head.SHA = "1111111"
	if err := h.w.RequestReview(t.Context(), "a"); err == nil {
		t.Fatal("a short SHA was accepted")
	}
	h.drain()
	h.want(AwaitingReview, "")
	h.wantReviews(0)
}

func TestLateVerdictIsIgnored(t *testing.T) {
	h := reviewTestNewHost(t)
	h.world.review = func(in Input) (Verdict, error) {
		if in.RequestID == "b" {
			return Verdict{Verdict: VerdictBlocked, Commit: in.Evidence.Head.SHA, Findings: []Finding{{Blocking: true, Problem: "wrong"}}}, nil
		}
		return approve(in)
	}
	h.request("a")
	h.request("b")
	h.step() // Request a.
	h.step() // Its review, whose result is queued behind request b.
	h.step() // Request b supersedes it.
	h.step() // Its review.
	h.step() // The late result of a.
	h.want(Reviewing, "")
	h.drain()
	h.want(Reviewed, VerdictBlocked)
}

func TestUncertainReviewPauses(t *testing.T) {
	h := reviewTestNewHost(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	h.world.review = func(in Input) (Verdict, error) {
		cancel()
		return approve(in)
	}
	h.request("a")
	h.step()
	if _, err := h.w.Step(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("step: %v", err)
	}
	h.reopen()
	if _, err := h.w.Step(t.Context()); !errors.Is(err, durable.ErrAmbiguousOutcome) {
		t.Fatalf("step: %v", err)
	}
	h.wantReviews(1)
	if s := h.want(Reviewing, ""); !errors.Is(s.Err, durable.ErrPaused) {
		t.Fatalf("not paused: %v", s.Err)
	}
	if err := h.w.RequestReview(t.Context(), "b"); !errors.Is(err, durable.ErrPaused) {
		t.Fatalf("request while paused: %v", err)
	}
}
