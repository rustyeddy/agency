package validate

import (
	"context"
	"errors"
	"testing"

	"github.com/rustyeddy/agency/engine"
	"github.com/rustyeddy/agency/engine/durable"
	"github.com/rustyeddy/agency/internal/reviewverdict"
)

// host counts the calls and gives the answers it was set up with.
type host struct {
	checks, reviews     int
	check               CheckResult
	review              ReviewResult
	checkErr, reviewErr error
}

func (h *host) Check(context.Context, Pins) (CheckResult, error) {
	h.checks++
	return h.check, h.checkErr
}

func (h *host) Review(context.Context, Pins) (ReviewResult, error) {
	h.reviews++
	return h.review, h.reviewErr
}

const instance = "val-1"

func pins() Pins {
	return Pins{RunID: "run", Attempt: "writer.1", Round: 1, Repo: "acme/tiny", PlanDigest: "digest", Base: "base",
		Candidate: "candidate", Branch: "agency/issue-7", Path: []byte("/worktree"), Token: "token",
		Checks: []Check{{Argv: []string{"a"}}, {Argv: []string{"b"}}}, Context: []byte(`{}`)}
}

// passing is a host whose checks pass and whose review approves.
func passing() *host {
	return &host{
		check: CheckResult{Checks: []CheckRun{
			{Argv: []string{"a"}, Commit: "candidate"}, {Argv: []string{"b"}, Commit: "candidate"},
		}},
		review: ReviewResult{Commit: "candidate", Verdict: reviewverdict.Approve, VerdictCommit: "candidate"},
	}
}

func open(t *testing.T, dir string, h Host) *Workflow {
	t.Helper()
	store, err := durable.OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	w, err := Open(Config{Store: store, Instance: instance, Host: h})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = w.Close() })
	return w
}

func request1(t *testing.T, h *host) Status {
	t.Helper()
	s, err := open(t, t.TempDir(), h).Request(t.Context(), pins())
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestApproved(t *testing.T) {
	h := passing()
	s := request1(t, h)
	if s.State != Approved || h.checks != 1 || h.reviews != 1 || s.Check == nil || s.Review == nil {
		t.Fatalf("%+v, %d checks, %d reviews", s, h.checks, h.reviews)
	}
}

func TestNoPinnedChecks(t *testing.T) {
	h := passing()
	h.check.Checks = nil
	p := pins()
	p.Checks = nil
	s, err := open(t, t.TempDir(), h).Request(t.Context(), p)
	if err != nil || s.State != Approved || h.checks != 1 || h.reviews != 1 {
		t.Fatalf("%s, %d checks, %d reviews: %v", s.State, h.checks, h.reviews, err)
	}
}

func TestFailedCheck(t *testing.T) {
	h := passing()
	h.check.Checks = []CheckRun{{Argv: []string{"a"}, ExitCode: 1, Commit: "candidate", Error: "exit status 1"}}
	if s := request1(t, h); s.State != ChecksFailed || h.reviews != 0 {
		t.Fatalf("%s, %d reviews", s.State, h.reviews)
	}
}

func TestBlocked(t *testing.T) {
	h := passing()
	h.review.Verdict = reviewverdict.Blocked
	h.review.Findings = []reviewverdict.Finding{{Blocking: true, Problem: "no"}}
	if s := request1(t, h); s.State != Blocked {
		t.Fatal(s.State)
	}
}

func TestResultsThatDoNotApprove(t *testing.T) {
	for name, tt := range map[string]struct {
		change func(*host)
		want   engine.State
	}{
		"check of another commit":   {func(h *host) { h.check.Checks[1].Commit = "other" }, Checking},
		"a check is missing":        {func(h *host) { h.check.Checks = h.check.Checks[:1] }, Checking},
		"no checks":                 {func(h *host) { h.check.Checks = nil }, Checking},
		"another command":           {func(h *host) { h.check.Checks[1].Argv = []string{"c"} }, Checking},
		"an early failure":          {func(h *host) { h.check.Checks[0].Error = "failed" }, Checking},
		"review of another commit":  {func(h *host) { h.review.Commit = "other" }, Reviewing},
		"verdict of another commit": {func(h *host) { h.review.VerdictCommit = "other" }, Reviewing},
		"approval with a blocking finding": {func(h *host) {
			h.review.Findings = []reviewverdict.Finding{{Blocking: true, Problem: "no"}}
		}, Reviewing},
		"blocked without a blocking finding": {func(h *host) { h.review.Verdict = reviewverdict.Blocked }, Reviewing},
	} {
		t.Run(name, func(t *testing.T) {
			h := passing()
			tt.change(h)
			s := request1(t, h)
			if s.State != tt.want || tt.want == Checking && h.reviews != 0 {
				t.Errorf("%s, %d reviews", s.State, h.reviews)
			}
		})
	}
}

func TestUnknownOutcomeIsNotReplayed(t *testing.T) {
	for name, tt := range map[string]struct {
		fail            func(*host)
		checks, reviews int
	}{
		"check":  {func(h *host) { h.checkErr = errors.New("lost") }, 1, 0},
		"review": {func(h *host) { h.reviewErr = errors.New("lost") }, 1, 1},
	} {
		t.Run(name, func(t *testing.T) {
			dir, h := t.TempDir(), passing()
			tt.fail(h)
			w := open(t, dir, h)
			if _, err := w.Request(t.Context(), pins()); !errors.Is(err, durable.ErrPaused) {
				t.Fatal(err)
			}
			if err := w.Close(); err != nil {
				t.Fatal(err)
			}
			h.checkErr, h.reviewErr = nil, nil
			if _, err := open(t, dir, h).Request(t.Context(), pins()); !errors.Is(err, durable.ErrAmbiguousOutcome) {
				t.Fatal(err)
			}
			if h.checks != tt.checks || h.reviews != tt.reviews {
				t.Errorf("%d checks, %d reviews", h.checks, h.reviews)
			}
		})
	}
}

func TestOtherPinsAreRefused(t *testing.T) {
	h := passing()
	w := open(t, t.TempDir(), h)
	if _, err := w.Request(t.Context(), pins()); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*Pins){
		"candidate": func(p *Pins) { p.Candidate = "other" },
		"checks":    func(p *Pins) { p.Checks = p.Checks[:1] },
		"context":   func(p *Pins) { p.Context = []byte(`[]`) },
	} {
		p := pins()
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
	if _, found, err := Peek(dir, instance); err != nil || found {
		t.Fatal(found, err)
	}
	w := open(t, dir, h)
	if _, err := w.Request(t.Context(), pins()); err != nil {
		t.Fatal(err)
	}
	// While it is open.
	s, found, err := Peek(dir, instance)
	if err != nil || !found || s.State != Approved || !s.Pins.Equal(pins()) || s.Review == nil {
		t.Fatalf("%+v %t %v", s, found, err)
	}
	if h.checks != 1 || h.reviews != 1 {
		t.Errorf("%d checks, %d reviews", h.checks, h.reviews)
	}
}
