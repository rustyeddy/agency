//go:build unix

package develop

import (
	"context"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/rustyeddy/agency/internal/llm"
)

// paidRig is a rig whose paid routes are counted.
type paidRig struct {
	*rig
	tasks []Task // The paid coder's.
	rooms []Room
	paid  int // Paid reviewer calls.
}

var cheap = Quote{Expected: 0.1, Least: 0.2}

func newPaidRig(t *testing.T) *paidRig {
	t.Helper()
	p := &paidRig{rig: newRig(t)}
	p.opts.MaxUSD = 10
	p.opts.PaidCoder = FakePaidCoder{Price: cheap, Func: func(_ context.Context, dir string, task Task, room Room) (Result, error) {
		p.tasks, p.rooms = append(p.tasks, task), append(p.rooms, room)
		writes(fmt.Sprintf("paid%d.txt", len(p.tasks)), "x\n")(t, dir)
		return Result{Summary: "paid", CostUSD: usd(0.5)}, nil
	}}
	p.opts.PaidReviewer = FakePaidReviewer{Price: cheap, Func: func(_ context.Context, in ReviewInput, _ Room) (ReviewResult, error) {
		p.paid++
		return ReviewResult{Answer: approval(in.Commit), CostUSD: usd(0.25), Billing: llm.BillingPlan}, nil
	}}
	return p
}

func usd(v float64) *float64 { return &v }

// quotaCoder is a plan coder that is out, after doing what step does.
func quotaCoder(t *testing.T, calls *int, err error, do ...step) Coder {
	return FakeCoder{Func: func(_ context.Context, dir string, _ Task) (Result, error) {
		*calls++
		for _, s := range do {
			s(t, dir)
		}
		return Result{Billing: llm.BillingPlan}, err
	}}
}

func billings(r Report) []string {
	var out []string
	for _, c := range r.Calls {
		out = append(out, c.Role+":"+c.Billing)
	}
	return out
}

func TestPaidCoderTakesOverOnceAndStays(t *testing.T) {
	p := newPaidRig(t)
	plan := 0
	p.coder = quotaCoder(t, &plan, llm.ErrQuota, writes("partial.txt", "half\n"))
	p.reviews = []func(ReviewInput) string{
		func(in ReviewInput) string { return blockedAnswer(in.Commit, "no") },
		func(in ReviewInput) string { return approval(in.Commit) },
	}
	var events []Event
	p.opts.Progress = gather(t, &events)
	report, err := p.deliver(t, context.Background())
	want(t, report, err, OutcomeApproved, "")
	got := billings(report)
	if !slices.Equal(got, []string{"coder:plan", "coder:metered", "reviewer:plan", "coder:metered", "reviewer:plan"}) || plan != 1 || p.paid != 0 {
		t.Fatalf("calls %v, %d plan coder calls", got, plan)
	}
	for _, e := range []Event{
		StageEnded{Round: 1, Stage: StageCoder, Failed: true},
		StageStarted{Round: 1, Stage: StageCoder, Model: PaidCoderModel, Paid: true},
		StageStarted{Round: 2, Stage: StageCoder, Model: PaidCoderModel, Paid: true},
		StageEnded{Round: 2, Stage: StageCoder},
	} {
		if !reported(events, e) {
			t.Errorf("no %#v in %#v", e, events)
		}
	}
	if !p.tasks[0].Partial || p.tasks[1].Partial || p.tasks[1].Feedback == nil {
		t.Errorf("tasks = %+v", p.tasks)
	}
	if report.MeteredUSD == nil || *report.MeteredUSD != 1 || report.MaxUSD != 10 || report.Rounds[0].Summary != "paid" {
		t.Errorf("report = %+v", report)
	}
	// What the plan coder left is kept and committed.
	if files := gitT(t, p.checkout, "ls-tree", "--name-only", report.Commit); !strings.Contains(files, "partial.txt") {
		t.Errorf("committed %q", files)
	}
	if p.rooms[0] != (Room{Left: 10, Ceiling: capCeiling * 10}) || p.rooms[1].Left != 9.5 {
		t.Errorf("rooms = %+v", p.rooms)
	}
}

func TestPaidReviewerTakesOverOnceAndStays(t *testing.T) {
	p := newPaidRig(t)
	plan := 0
	p.reviewer = FakeReviewer{Func: func(context.Context, ReviewInput) (ReviewResult, error) {
		plan++
		return ReviewResult{Billing: llm.BillingPlan}, fmt.Errorf("codex: %w", llm.ErrQuota)
	}}
	blocked := true
	p.opts.PaidReviewer = FakePaidReviewer{Price: cheap, Func: func(_ context.Context, in ReviewInput, _ Room) (ReviewResult, error) {
		p.paid++
		answer := approval(in.Commit)
		if blocked {
			answer, blocked = blockedAnswer(in.Commit, "no"), false
		}
		return ReviewResult{Answer: answer, CostUSD: usd(0.25)}, nil
	}}
	var events []Event
	p.opts.Progress = gather(t, &events)
	report, err := p.deliver(t, context.Background())
	want(t, report, err, OutcomeApproved, "")
	got := billings(report)
	if !slices.Equal(got, []string{"coder:plan", "reviewer:plan", "reviewer:metered", "coder:plan", "reviewer:metered"}) || plan != 1 || p.paid != 2 {
		t.Fatalf("calls %v, %d plan reviews, %d paid", got, plan, p.paid)
	}
	if !reported(events, StageStarted{Round: 1, Stage: StageReviewer, Model: PaidReviewerModel, Paid: true}) ||
		!reported(events, Reviewed{Round: 1, Verdict: VerdictBlocked, Findings: 1}) {
		t.Errorf("events: %#v", events)
	}
}

func TestPaidNeverAfterARefusalOrAnotherError(t *testing.T) {
	for name, err := range map[string]error{
		"refused":             llm.ErrRefused,
		"refused with quota":  errors.Join(llm.ErrQuota, llm.ErrRefused),
		"may pass":            llm.MayPass(llm.ErrRefused),
		"may pass with quota": errors.Join(llm.ErrQuota, llm.MayPass(llm.ErrRefused)),
		"other":               errors.New("boom"),
		"final quota":         final(llm.ErrQuota),
	} {
		for _, role := range []string{"coder", "reviewer"} {
			t.Run(role+" "+name, func(t *testing.T) {
				p := newPaidRig(t)
				n := 0
				if role == "coder" {
					p.coder = quotaCoder(t, &n, err)
				} else {
					p.reviewer = FakeReviewer{Err: err, Result: ReviewResult{Billing: llm.BillingPlan}}
				}
				report, derr := p.deliver(t, context.Background())
				if derr == nil || len(p.tasks) != 0 || p.paid != 0 {
					t.Fatalf("%v: %d paid coder, %d paid review; %+v", derr, len(p.tasks), p.paid, report)
				}
			})
		}
	}
}

func TestPaidStopsAndLimits(t *testing.T) {
	quote := func(q Quote, qerr error) func(*paidRig) {
		return func(p *paidRig) {
			f := p.opts.PaidCoder.(FakePaidCoder)
			f.Price, f.QuoteErr = q, qerr
			p.opts.PaidCoder = f
		}
	}
	call := func(res Result, err error) func(*paidRig) {
		return func(p *paidRig) {
			p.opts.PaidCoder = FakePaidCoder{Price: cheap, Func: func(context.Context, string, Task, Room) (Result, error) {
				p.tasks = append(p.tasks, Task{})
				return res, err
			}}
		}
	}
	for _, tt := range []struct {
		name    string
		rig     func(*paidRig)
		outcome Outcome
		reason  string
		calls   int // Recorded.
		quota   bool
	}{
		{"expected over the cap", quote(Quote{Expected: 10.01, Least: 10.01}, nil), OutcomeLimit, "not started", 1, true},
		{"hard maximum over the ceiling", quote(Quote{Expected: 1, Least: 11.01}, nil), OutcomeLimit, "110%", 1, true},
		{"no quote", quote(Quote{}, nil), OutcomeLimit, "cannot say", 1, true},
		{"not a number", quote(Quote{Expected: math.NaN(), Least: 1}, nil), OutcomeLimit, "cannot say", 1, true},
		{"no price", quote(cheap, errors.New("no price")), OutcomeStopped, "paid route cannot be used", 1, false},
		{"calls", func(p *paidRig) { p.opts.MaxCalls = 1 }, OutcomeLimit, "1 model calls", 1, true},
		{"unknown cost", call(Result{}, nil), OutcomeLimit, "unknown cost", 2, false},
		{"failed call", call(Result{CostUSD: usd(0.3)}, errors.New("402")), OutcomeStopped, "402", 2, false},
		{"its own quota", call(Result{CostUSD: usd(0.3)}, llm.ErrQuota), OutcomeLimit, "coder", 2, true},
		{"unknown plan cost", func(p *paidRig) {
			p.coder = FakeCoder{Err: llm.ErrQuota}
		}, OutcomeLimit, "not confirmed", 1, true},
		{"unconfirmed plan, costed", func(p *paidRig) {
			p.coder = FakeCoder{Err: llm.ErrQuota, Result: Result{CostUSD: usd(0.01)}}
		}, OutcomeLimit, "not confirmed", 1, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p := newPaidRig(t)
			n := 0
			p.coder = quotaCoder(t, &n, llm.ErrQuota)
			tt.rig(p)
			report, err := p.deliver(t, context.Background())
			want(t, report, err, tt.outcome, tt.reason)
			// One plan call, never again, and at most one paid call.
			if len(report.Calls) != tt.calls || len(p.tasks) != tt.calls-1 || n > 1 || errors.Is(err, llm.ErrQuota) != tt.quota {
				t.Errorf("calls %v, %d paid, %d plan, quota %t", billings(report), len(p.tasks), n, errors.Is(err, llm.ErrQuota))
			}
			if tt.calls == 2 && report.Calls[1].Billing != llm.BillingMetered {
				t.Errorf("calls %+v", report.Calls)
			}
		})
	}
}

func TestPaidNeedsACap(t *testing.T) {
	p := newPaidRig(t)
	p.opts.MaxUSD = 0
	report, err := p.deliver(t, context.Background())
	want(t, report, err, OutcomeStopped, "needs a dollar cap")
	if report.RunID != "" {
		t.Errorf("a run was made: %+v", report)
	}
}

func TestIntegrityEvidenceBeforeThePaidCallIsFinal(t *testing.T) {
	for name, do := range map[string]step{
		"ignored file": writes(".gitignore", "secret\n", "secret", "x"),
		"nested repo":  writes("sub/.git/HEAD", "x"),
		"moved head": func(t *testing.T, dir string) {
			gitT(t, dir, "-c", "user.name=x", "-c", "user.email=x@example.com", "commit", "--allow-empty", "-qm", "x")
		},
		"git file": func(t *testing.T, dir string) { write(t, filepath.Join(dir, ".git"), "gitdir: /none\n", 0o644) },
	} {
		t.Run(name, func(t *testing.T) {
			p := newPaidRig(t)
			n := 0
			p.coder = quotaCoder(t, &n, llm.ErrQuota, do)
			report, err := p.deliver(t, context.Background())
			want(t, report, err, OutcomeFailed, "")
			if len(p.tasks) != 0 || len(report.Calls) != 1 {
				t.Errorf("a paid call was made: %+v", report.Calls)
			}
		})
	}
}

func TestAffordBoundaries(t *testing.T) {
	for _, tt := range []struct {
		cap, spent, expected, least float64
		ok                          bool
	}{
		{1, 0, 1, 1.1, true}, // 1.1*1 is not exactly 1.1.
		{1, 0, 1.000001, 1.1, false},
		{1, 0, 1, 1.100001, false},
		{1, 0.9, 0.1, 0.2, true},                    // 1-0.9 is a little under 0.1.
		{0.3, 0.1 + 0.1, 0.1, 0.13, true},           // As is 0.3-0.2.
		{0.3, 0.1 + 0.1, 0.100001, 0.13, false},     //
		{1, 1, 0.000001, 0.05, false},               // Nothing left.
		{1, 1.05, 0.01, 0.01, false},                // Over the cap, under the ceiling.
		{1, 0, 0.1, math.Inf(1), false},             //
		{math.Inf(1), math.Inf(1), 0.1, 0.1, false}, // Not a number is left.
	} {
		d := &delivery{opts: DeliverOptions{MaxUSD: tt.cap}}
		d.tally.Start(accounted(Call{Billing: llm.BillingMetered, CostUSD: &tt.spent}))
		if _, err := d.afford("coder", Quote{tt.expected, tt.least}); (err == nil) != tt.ok || err != nil && !errors.Is(err, errLimit) {
			t.Errorf("%+v: %v", tt, err)
		}
	}
}

// A coder that spends its whole budget and one worst request more never takes
// the total over the ceiling.
func TestPaidTotalStaysWithinTheCeiling(t *testing.T) {
	const worst = 0.58
	for _, limit := range []float64{0.619, 0.62, 0.7, 1, 1.5, 2.37, 10} {
		t.Run(fmt.Sprint(limit), func(t *testing.T) {
			p := newPaidRig(t)
			n := 0
			p.opts.MaxUSD = limit
			p.coder = quotaCoder(t, &n, llm.ErrQuota)
			p.opts.PaidCoder = FakePaidCoder{Price: Quote{minPaidBudget, worst + minPaidBudget},
				Func: func(_ context.Context, dir string, _ Task, room Room) (Result, error) {
					p.tasks = append(p.tasks, Task{})
					writes(fmt.Sprintf("p%d", len(p.tasks)), "x")(t, dir)
					budget := min(room.Left, room.Ceiling-worst)
					if budget < minPaidBudget-moneySlack {
						t.Errorf("started with a budget of %v", budget)
					}
					return Result{CostUSD: usd(budget + worst)}, nil
				}}
			p.reviews = []func(ReviewInput) string{func(in ReviewInput) string { return blockedAnswer(in.Commit, "no") }}
			report, _ := p.deliver(t, context.Background())
			if report.MeteredUSD == nil || *report.MeteredUSD > capCeiling*limit+moneySlack {
				t.Errorf("spent %v of a cap of %v", *report.MeteredUSD, limit)
			}
			if started := limit >= (worst+minPaidBudget)/capCeiling; started != (len(p.tasks) > 0) {
				t.Errorf("%d paid calls", len(p.tasks))
			}
		})
	}
}

// outOfPlan makes the flow's plan coder out of quota.
func outOfPlan(f *flow) {
	f.coder.Func = func(context.Context, string, Task) (Result, error) {
		return Result{Billing: llm.BillingPlan}, llm.ErrQuota
	}
}

func countedPaid(t *testing.T, calls *int) PaidCoder {
	return FakePaidCoder{Price: cheap, Func: func(_ context.Context, dir string, _ Task, _ Room) (Result, error) {
		*calls++
		writes("summary.txt", "three\n")(t, dir)
		return Result{CostUSD: usd(0.5)}, nil
	}}
}

// A process that died between the plan's call and the paid one leaves a step
// that is not done again, on either route.
func TestResumeAfterDyingBeforeThePaidCall(t *testing.T) {
	for after, reason := range map[bool]string{false: "is uncertain", true: "unknown cost"} {
		t.Run(fmt.Sprint(after), func(t *testing.T) {
			f := newFlow(t)
			outOfPlan(f)
			paid := 0
			// The fifth append is the one that starts the paid call.
			opts := f.options(t, &crash{Journal: f.journal, at: 5, after: after, panics: true})
			opts.MaxUSD, opts.PaidCoder = 5, countedPaid(t, &paid)
			if _, _, dead := f.deliver(t, context.Background(), opts); !dead || paid != 0 {
				t.Fatalf("dead %t, %d paid", dead, paid)
			}
			refused(t, f, runID(t, f.journal), ResumeOptions{PaidCoder: countedPaid(t, &paid)}, reason)
			if paid != 0 {
				t.Errorf("%d paid calls", paid)
			}
		})
	}
}

// That the fallback was asked for is not recorded.
func TestResumeWithoutTheFallbackMakesNoPaidCall(t *testing.T) {
	f := newFlow(t)
	code := f.coder.Func
	outOfPlan(f)
	opts := f.options(t, f.journal)
	opts.MaxUSD, opts.PaidCoder = 5, FakePaidCoder{Price: cheap, QuoteErr: errors.New("no price")}
	report, err, _ := f.deliver(t, context.Background(), opts)
	want(t, report, err, OutcomeStopped, "paid route cannot be used")
	id := report.RunID
	report, err = f.resume(t, context.Background(), id, ResumeOptions{})
	want(t, report, err, OutcomeLimit, "usage limit")
	if report.MaxUSD != 5 || slices.Contains(billings(report), "coder:metered") {
		t.Errorf("%+v", report)
	}
	f.coder.Func = code
	report, err = f.resume(t, context.Background(), id, ResumeOptions{MaxCalls: 12})
	want(t, report, err, OutcomeApproved, "")
}

func TestResumeAddsAndRaisesTheCap(t *testing.T) {
	f := newFlow(t)
	outOfPlan(f)
	report, err, _ := f.deliver(t, context.Background(), f.options(t, f.journal))
	want(t, report, err, OutcomeLimit, "usage limit")
	id := report.RunID

	paid := 0
	refused(t, f, id, ResumeOptions{PaidCoder: countedPaid(t, &paid)}, "needs a dollar cap")
	// Too small to start: the cap is recorded all the same.
	report, err = f.resume(t, context.Background(), id, ResumeOptions{MaxUSD: 0.05, PaidCoder: countedPaid(t, &paid)})
	want(t, report, err, OutcomeLimit, "not started")
	refused(t, f, id, ResumeOptions{MaxUSD: 0.04}, "lower than")
	report, err = f.resume(t, context.Background(), id, ResumeOptions{MaxUSD: 3, PaidCoder: countedPaid(t, &paid)})
	want(t, report, err, OutcomeApproved, "")
	if paid == 0 || report.MaxUSD != 3 {
		t.Errorf("%d paid calls, %+v", paid, report)
	}
}

func TestResumeRefusesACapAfterACallNotBilledToAPlan(t *testing.T) {
	for name, res := range map[string]Result{
		"unknown":          {},
		"unknown, costed":  {CostUSD: usd(1)},
		"metered, costed":  {Billing: llm.BillingMetered, CostUSD: usd(1)},
		"something others": {Billing: "api"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFlow(t)
			f.coder.Func = func(context.Context, string, Task) (Result, error) { return res, errors.New("boom") }
			report, err, _ := f.deliver(t, context.Background(), f.options(t, f.journal))
			want(t, report, err, OutcomeStopped, "boom")
			refused(t, f, report.RunID, ResumeOptions{MaxUSD: 100}, "not known to be billed to a plan")
		})
	}
}

// Paid work that used up the cap is still reviewed on the plan, in the same
// session and in a resumed one, but no paid call follows.
func TestPlanCallsGoOnAtTheCap(t *testing.T) {
	over := FakePaidCoder{Price: cheap, Func: func(_ context.Context, dir string, _ Task, _ Room) (Result, error) {
		writes("summary.txt", "three\n")(t, dir)
		return Result{CostUSD: usd(1.05)}, nil
	}}
	f := newFlow(t)
	outOfPlan(f)
	review := f.reviewer
	f.reviewer = FakeReviewer{Err: errors.New("no network"), Result: ReviewResult{Billing: llm.BillingPlan}}
	opts := f.options(t, f.journal)
	opts.MaxUSD, opts.PaidCoder = 1, over
	report, err, _ := f.deliver(t, context.Background(), opts)
	want(t, report, err, OutcomeStopped, "no network")
	f.reviewer = review
	report, err = f.resume(t, context.Background(), report.RunID, ResumeOptions{MaxCalls: 20, PaidCoder: over})
	if n := len(slices.DeleteFunc(billings(report), func(s string) bool { return s != "coder:metered" })); n != 1 {
		t.Errorf("%d paid calls: %v %v", n, billings(report), err)
	}
	if got := billings(report); got[len(got)-1] == "coder:metered" || !slices.Contains(got, "reviewer:plan") {
		t.Errorf("calls %v, %v", got, err)
	}
}

func TestNoPaidReviewAfterAnUnconfirmedQuota(t *testing.T) {
	p := newPaidRig(t)
	p.reviewer = FakeReviewer{Err: llm.ErrQuota, Result: ReviewResult{CostUSD: usd(0.01)}}
	report, err := p.deliver(t, context.Background())
	want(t, report, err, OutcomeLimit, "not confirmed")
	if p.paid != 0 {
		t.Errorf("%d paid reviews", p.paid)
	}
}
