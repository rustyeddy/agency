//go:build unix

package develop

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/rustyeddy/agency/internal/llm"
)

func TestModelsAreRecorded(t *testing.T) {
	p := newPaidRig(t)
	longest := strings.Repeat("a", 100)
	p.coder = FakeCoder{Err: llm.ErrQuota, Result: Result{Billing: llm.BillingPlan, Model: longest, Served: longest + "a"}}
	p.opts.PaidCoder = FakePaidCoder{Price: cheap, Func: func(_ context.Context, dir string, _ Task, _ Room) (Result, error) {
		writes("paid.txt", "x\n")(t, dir)
		return Result{CostUSD: usd(0.5), Model: "vendor/paid-5.6", Served: "vendor/paid:beta_1"}, nil
	}}
	p.reviewer = FakeReviewer{Err: llm.ErrQuota, Result: ReviewResult{Billing: llm.BillingPlan, Model: "asked", Served: "not a name"}}
	p.opts.PaidReviewer = FakePaidReviewer{Price: cheap, Func: func(_ context.Context, in ReviewInput, _ Room) (ReviewResult, error) {
		return ReviewResult{Answer: approval(in.Commit), CostUSD: usd(0.25), Model: "-x", Served: "`y`"}, nil
	}}
	report, err := p.deliver(t, context.Background())
	want(t, report, err, OutcomeApproved, "")
	loaded, err := Load(p.opts.Journal, report.RunID)
	if err != nil {
		t.Fatal(err)
	}
	names := func(calls []Call) (out []string) {
		for _, c := range calls {
			out = append(out, c.Role+" "+c.Model+" "+c.Served)
		}
		return out
	}
	wanted := []string{"coder " + longest + " ", "coder vendor/paid-5.6 vendor/paid:beta_1", "reviewer asked ", "reviewer  "}
	if got := names(report.Calls); !slices.Equal(got, wanted) {
		t.Errorf("report: %q", got)
	}
	if got := names(loaded.Calls); !slices.Equal(got, wanted) {
		t.Errorf("loaded: %q", got)
	}
}

// A record of a run made before models were recorded has neither field.
func TestRecordWithoutModels(t *testing.T) {
	f := newFlow(t)
	report, err, _ := f.deliver(t, context.Background(), f.options(t, f.journal))
	want(t, report, err, OutcomeApproved, "")
	_, rec := latest(t, f.journal, report.RunID)
	if s := string(rec.Payload); strings.Contains(s, `"model"`) || strings.Contains(s, `"served"`) {
		t.Errorf("payload: %s", s)
	}
	if _, err := Load(f.journal, report.RunID); err != nil {
		t.Error(err)
	}
}
