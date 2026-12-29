package develop

import (
	"context"

	"github.com/rustyeddy/agency/internal/reviewverdict"
)

// The two verdicts a review can give.
const (
	VerdictApprove = reviewverdict.Approve
	VerdictBlocked = reviewverdict.Blocked
)

// Finding is one thing a reviewer reports.
type Finding = reviewverdict.Finding

// Verdict is a reviewer's answer about one commit.
type Verdict = reviewverdict.Verdict

// ReviewInput is what a Reviewer is given.
type ReviewInput struct {
	Plan     Plan
	Base     string
	Commit   string
	Diff     string // The whole diff from Base to Commit.
	Checks   []CheckResult
	Previous []Finding // The findings of the previous review, if any.
	// Rerun is set if a check of Commit failed before Checks, its second run.
	Rerun *Rerun
	// Amendments are clarifications of the plan that the operator approved, in a
	// revision; with the plan they are the scope.
	Amendments []string
}

// ReviewResult is what a Reviewer reports.
type ReviewResult struct {
	// Answer is the reviewer's text: one JSON object holding a Verdict.
	Answer string
	// Billing and CostUSD are as in Result.
	Billing string
	CostUSD *float64
	// Model and Served are as in Result.
	Model, Served string
}

// Reviewer reviews one commit. It changes nothing.
type Reviewer interface {
	Review(ctx context.Context, in ReviewInput) (ReviewResult, error)
}

// FakeReviewer is a Reviewer for tests. If Func is set it is the whole
// behavior; otherwise Result and Err are returned.
type FakeReviewer struct {
	Func   func(ctx context.Context, in ReviewInput) (ReviewResult, error)
	Result ReviewResult
	Err    error
}

// Review implements Reviewer.
func (f FakeReviewer) Review(ctx context.Context, in ReviewInput) (ReviewResult, error) {
	if f.Func != nil {
		return f.Func(ctx, in)
	}
	return f.Result, f.Err
}

// parseVerdict reads a reviewer's answer about commit, as
// [reviewverdict.Parse] does.
func parseVerdict(answer, commit string) (Verdict, error) {
	return reviewverdict.Parse(answer, commit)
}
