//go:build unix

package develop

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rustyeddy/agency/internal/llm"
)

// changing has the coder of f change something at every call.
func changing(t *testing.T, f *flow) {
	f.coder.Func = func(_ context.Context, dir string, task Task) (Result, error) {
		f.coded = append(f.coded, task)
		writes("summary.txt", fmt.Sprintln(len(f.coded)))(t, dir)
		return Result{Billing: llm.BillingPlan}, nil
	}
}

func payload(t *testing.T, f *flow, id string) string {
	t.Helper()
	_, rec := latest(t, f.journal, id)
	// The journal indents what it stores.
	var b bytes.Buffer
	if err := json.Compact(&b, rec.Payload); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

func TestResumeBlocked(t *testing.T) {
	f := newFlow(t)
	changing(t, f)
	opts := f.options(t, f.journal)
	opts.Checks = []Check{check("false")}
	opts.MaxCalls = 4
	report, err, _ := f.deliver(t, context.Background(), opts)
	want(t, report, err, OutcomeBlocked, "after 2 fix rounds")
	id := report.RunID
	// The default is not recorded, so this is a record as it was written before
	// there was a limit of rounds.
	if strings.Contains(payload(t, f, id), "max_rounds") {
		t.Errorf("record: %s", payload(t, f, id))
	}
	refused(t, f, id, ResumeOptions{}, "the run is blocked after 3 rounds")
	refused(t, f, id, ResumeOptions{}, "--max-rounds 4")
	refused(t, f, id, ResumeOptions{MaxRounds: 3, MaxCalls: 50}, "--max-rounds")
	refused(t, f, id, ResumeOptions{MaxRounds: 2, MaxCalls: 50}, "--max-rounds")
	refused(t, f, id, ResumeOptions{MaxRounds: 11, MaxCalls: 50}, "above 10")
	refused(t, f, id, ResumeOptions{MaxRounds: -1}, "negative")
	refused(t, f, id, ResumeOptions{MaxRounds: 4}, "--max-calls 5 or more")

	report, err = f.resume(t, context.Background(), id, ResumeOptions{MaxRounds: 4, MaxCalls: 5})
	want(t, report, err, OutcomeBlocked, "after 3 fix rounds")
	s, _ := latest(t, f.journal, id)
	if len(report.Rounds) != 4 || s.Limits.MaxRounds != 4 || s.restore().opts.MaxRounds != 4 ||
		!strings.Contains(payload(t, f, id), `"max_rounds":4`) {
		t.Errorf("%d rounds, limits %+v", len(report.Rounds), s.Limits)
	}
	refused(t, f, id, ResumeOptions{}, "--max-rounds 5")
}

func TestResumeBlockedRefusesOverriddenAndFailed(t *testing.T) {
	f := newFlow(t)
	changing(t, f)
	f.reviewer.Func = func(_ context.Context, in ReviewInput) (ReviewResult, error) {
		return ReviewResult{Answer: blockedAnswer(in.Commit, "no"), Billing: llm.BillingPlan}, nil
	}
	opts := f.options(t, f.journal)
	opts.Checks = []Check{check("true")}
	report, err, _ := f.deliver(t, context.Background(), opts)
	want(t, report, err, OutcomeBlocked, "")
	got, err := Blocked(f.journal, report.RunID)
	if err != nil || got != (BlockedRun{MaxRounds: 4, MaxCalls: 10, Overridable: true}) {
		t.Errorf("%+v %v", got, err)
	}
	plan, err := PlanOverride(f.journal, report.RunID, "op", "accepted")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ApplyOverride(f.journal, report.RunID, "op", "accepted", plan.Digest()); err != nil {
		t.Fatal(err)
	}
	refused(t, f, report.RunID, ResumeOptions{MaxRounds: 4, MaxCalls: 50}, "is approved, which is final")

	f = newFlow(t)
	opts = f.options(t, f.journal)
	opts.Checks = []Check{check("sh", "-c", "echo x >>kept.txt")}
	report, err, _ = f.deliver(t, context.Background(), opts)
	want(t, report, err, OutcomeFailed, "")
	refused(t, f, report.RunID, ResumeOptions{MaxRounds: 4, MaxCalls: 50}, "is failed, which is final")
}

// A blocked revision gets no more rounds: it is not a run.
func TestBlockedRevisionGetsNoRounds(t *testing.T) {
	r := newRig(t)
	run, err := r.deliver(t, context.Background())
	want(t, run, err, OutcomeApproved, "")
	head := gitT(t, r.dir, "rev-parse", "HEAD")
	calls := 0
	coder := FakeCoder{Func: func(_ context.Context, dir string, _ Task) (Result, error) {
		calls++
		writes("summary.txt", fmt.Sprintln("revised", calls))(t, dir)
		return Result{Billing: llm.BillingPlan}, nil
	}}
	reviewer := FakeReviewer{Func: func(_ context.Context, in ReviewInput) (ReviewResult, error) {
		return ReviewResult{Answer: blockedAnswer(in.Commit, "no"), Billing: llm.BillingPlan}, nil
	}}
	const id = "revision-1"
	report, err := Revise(context.Background(), r.checkout, ReviseRequest{ID: id, RunID: run.RunID, Parent: head},
		coder, reviewer, r.opts.Journal, r.opts.Rounds)
	want(t, report, err, OutcomeBlocked, "after 2 fix rounds")

	if b, err := Blocked(r.opts.Journal, id); err == nil || b != (BlockedRun{}) {
		t.Errorf("Blocked: %+v %v", b, err)
	}
	opts := ResumeOptions{Dir: filepath.Join(t.TempDir(), "resumed"), Journal: r.opts.Journal, Rounds: r.opts.Rounds,
		MaxRounds: 4, MaxCalls: 50}
	if got, err := Resume(context.Background(), r.checkout, id, coder, reviewer, opts); err == nil || got.RunID != "" {
		t.Errorf("Resume: %+v %v", got, err)
	}
	if _, _, _, _, err := Limits(r.opts.Journal, id, opts); err == nil {
		t.Error("Limits took a revision")
	}

	// A record of a revision with another limit of rounds is refused.
	rec, err := r.opts.Journal.Latest(revisionKind, id)
	if err != nil {
		t.Fatal(err)
	}
	var s runState
	if err := decodeStored(rec.Payload, &s); err != nil {
		t.Fatal(err)
	}
	s.Limits.MaxRounds = 4
	log := runLog{journal: r.opts.Journal, kind: revisionKind, id: "revision-2", writer: "w", created: rec.CreatedAt}
	if err := log.append(s); err != nil {
		t.Fatal(err)
	}
	if _, _, err := LoadRevision(r.opts.Journal, "revision-2"); err == nil {
		t.Error("a revision with max_rounds 4 was read")
	}
}

func TestLimitsRefusesMaxRounds(t *testing.T) {
	f := newFlow(t)
	report, err, _ := f.deliver(t, context.Background(), f.options(t, f.journal))
	want(t, report, err, OutcomeApproved, "")
	for _, n := range []int{-1, MaxRoundsLimit + 1} {
		if _, _, _, _, err := Limits(f.journal, report.RunID, ResumeOptions{MaxRounds: n}); err == nil {
			t.Errorf("%d was taken", n)
		}
	}
}

func TestDeliverMaxRounds(t *testing.T) {
	for _, n := range []int{-1, 11} {
		f := newFlow(t)
		opts := f.options(t, f.journal)
		opts.MaxRounds = n
		report, err, _ := f.deliver(t, context.Background(), opts)
		if err == nil || report.RunID != "" || runID(t, f.journal) != "" {
			t.Errorf("%d: %+v %v", n, report, err)
		}
	}
	f := newFlow(t)
	changing(t, f)
	opts := f.options(t, f.journal)
	opts.Checks = []Check{check("false")}
	opts.MaxRounds = 1
	report, err, _ := f.deliver(t, context.Background(), opts)
	want(t, report, err, OutcomeBlocked, "after 0 fix rounds")
	if len(report.Rounds) != 1 {
		t.Errorf("%d rounds", len(report.Rounds))
	}
}
