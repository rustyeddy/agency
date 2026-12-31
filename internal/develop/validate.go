package develop

// The validation of a committed candidate: its checks and then its review, for a
// caller that saves what they are pinned to before either is started.

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/rustyeddy/agency/internal/llm"
)

// ValidationState is what a validation came to.
type ValidationState string

// The states a validation can end in.
const (
	ValidationChecksFailed ValidationState = "checks_failed"
	ValidationBlocked      ValidationState = "blocked"
	ValidationApproved     ValidationState = "approved"
)

// Validation is one committed candidate to be checked and reviewed.
type Validation struct {
	RunID string
	// Attempt is different for every validation, also of the same commit.
	Attempt string
	Round   int
	Plan    Plan
	Commit  string
	Branch  string
	Path    string // Of the worktree.
	Token   string // What its ownership marker holds.
	Checks  []Check
	// Previous and Rerun are what the reviewer is told, as in ReviewInput.
	Previous []Finding
	Rerun    *Rerun

	// Check runs the checks on Commit and records them. A failed check is a
	// result, not an error.
	Check func(context.Context) ([]CheckResult, error)
	// Review has Commit reviewed and records it. It is refused unless every check
	// passed.
	Review func(context.Context) (Verdict, error)
}

// validateDirect is the validation of a caller that saves nothing.
func validateDirect(ctx context.Context, v Validation) (ValidationState, error) {
	checks, err := v.Check(ctx)
	if err != nil {
		return "", err
	}
	if len(checks) > 0 && checks[len(checks)-1].Err != "" {
		return ValidationChecksFailed, nil
	}
	verdict, err := v.Review(ctx)
	if err != nil {
		return "", err
	}
	if len(blocking(verdict.Findings)) > 0 {
		return ValidationBlocked, nil
	}
	return ValidationApproved, nil
}

// passed reports whether r holds a passing result on head of every check.
func (d *delivery) passed(head string, r *Round) bool {
	return slices.EqualFunc(d.opts.Checks, r.Checks, func(c Check, res CheckResult) bool {
		return res.Err == "" && res.Commit == head && slices.Equal(c.Argv, res.Argv)
	})
}

// validateRound checks and reviews head, the commit of round i, through
// opts.Validate. What it returns is borne out by what d recorded.
func (d *delivery) validateRound(ctx context.Context, i int, head string, previous []Finding, r *Round) (ValidationState, error) {
	// The first error of a callback: a hook cannot get past it.
	var failure error
	keep := func(err error) error {
		if failure == nil {
			failure = err
		}
		return err
	}
	d.validations++
	s := d.sessions[len(d.sessions)-1]
	v := Validation{
		RunID: d.log.id, Attempt: d.log.writer + "." + strconv.Itoa(d.validations), Round: i + 1,
		Plan: d.plan, Commit: head, Branch: d.tree.wt.Branch, Path: d.tree.wt.Path, Token: s.Token,
		Checks: slices.Clone(d.opts.Checks), Previous: previous, Rerun: r.Rerun,
		Check: func(ctx context.Context) ([]CheckResult, error) {
			if err := d.check(ctx, i, head, r); err != nil {
				return nil, keep(err)
			}
			return slices.Clone(r.Checks), nil
		},
		Review: func(ctx context.Context) (Verdict, error) {
			if !d.passed(head, r) {
				return Verdict{}, keep(fmt.Errorf("commit %s is not reviewed: not every check has passed on it", head))
			}
			if err := d.review(ctx, i, head, previous, r); err != nil {
				return Verdict{}, keep(err)
			}
			return *r.Verdict, nil
		},
	}
	hook := d.opts.Validate
	if hook == nil {
		hook = validateDirect
	}
	state, err := hook(ctx, v)
	if err != nil {
		return "", err
	}
	if failure != nil {
		return "", failure
	}
	var recorded bool
	switch state {
	case ValidationChecksFailed:
		recorded = d.stages[i] == stageCheckFailed
	case ValidationBlocked:
		recorded = d.stages[i] == stageBlocked
	case ValidationApproved:
		recorded = d.passed(head, r) && r.Verdict != nil && r.Verdict.Verdict == VerdictApprove &&
			r.Verdict.Commit == head && len(blocking(r.Verdict.Findings)) == 0
	}
	if !recorded {
		return "", errors.New("the validation of commit " + head + " ended " + strconv.Quote(string(state)) + ", which was not recorded")
	}
	return state, nil
}

// check records and runs the checks on head, the commit of round i. A failed
// check, which the coder can be told about, is recorded as the round's stage; an
// error ends the run.
func (d *delivery) check(ctx context.Context, i int, head string, r *Round) error {
	d.checkStarts++
	if err := d.save(stepChecks); err != nil {
		return err
	}
	failed, err := d.runChecks(ctx, i, head, r)
	if failed {
		d.stages[i] = stageCheckFailed
	}
	return d.saveResult(err)
}

func (d *delivery) runChecks(ctx context.Context, i int, head string, r *Round) (bool, error) {
	t := d.tree
	// Looked at after each check: a later one could pass on what an earlier one
	// changed, and put it back.
	var changed error
	opts := d.observed(d.opts.CheckOptions, i+1, StageCheck)
	opts.afterEach = func(c Check) error {
		if err := t.intact(ctx, head); err != nil {
			changed = fmt.Errorf("after check %q: %w", c.Argv, err)
		}
		return changed
	}
	results, cerr := RunChecks(ctx, t.wt.Path, d.opts.Checks, opts)
	r.Checks = results
	// A check that ran because HEAD had moved says nothing about head, and is
	// not recorded.
	for i, res := range results {
		if res.Commit != head {
			r.Checks = results[:i]
			return false, errors.Join(final(fmt.Errorf("check %q ran on commit %s, not %s", res.Argv, res.Commit, head)), cerr)
		}
	}
	if ctx.Err() != nil {
		return false, errors.Join(ctx.Err(), cerr)
	}
	if changed != nil {
		return false, cerr // It wraps changed.
	}
	if cerr == nil {
		return false, nil
	}
	if errors.Is(cerr, ErrCheckNotRun) || errors.Is(cerr, errCheckNotStarted) ||
		len(results) == 0 || results[len(results)-1].Err == "" {
		return false, fmt.Errorf("the checks could not be run: %w", cerr)
	}
	return true, nil
}

// review has head, the commit of round i, reviewed. A review with blocking
// findings is recorded as the round's stage.
func (d *delivery) review(ctx context.Context, i int, head string, previous []Finding, r *Round) error {
	t := d.tree
	diff, err := t.diff(ctx, head)
	if err != nil {
		return err
	}
	in := ReviewInput{Plan: d.plan, Base: d.plan.Base, Commit: head, Diff: diff, Checks: r.Checks, Previous: previous, Rerun: r.Rerun}
	if d.revision != nil {
		in.Amendments = d.revision.Amendments
	}
	var res ReviewResult
	planErr := d.planOut["reviewer"]
	if planErr == nil {
		if err := d.allow(ctx); err != nil {
			return err
		}
		if err := d.startCall(stepReview, "reviewer"); err != nil {
			return err
		}
		d.emit(StageStarted{Round: i + 1, Stage: StageReviewer, Model: modelOf(d.reviewer)})
		began := time.Now()
		var rerr error
		res, rerr = d.reviewer.Review(ctx, in)
		d.emit(StageEnded{Round: i + 1, Stage: StageReviewer, Elapsed: time.Since(began), Failed: rerr != nil})
		err = d.account("reviewer", res.Billing, res.CostUSD, res.Model, res.Served, rerr)
		if d.fallsBack("reviewer", err) {
			planErr = err
			if serr := d.saveResult(nil); serr != nil {
				return errors.Join(serr, err)
			}
		}
	}
	if planErr != nil {
		res, err = d.paidReview(ctx, i+1, in, planErr)
	}
	if err == nil {
		err = d.verdict(ctx, head, res.Answer, r)
	}
	if err == nil && len(blocking(r.Verdict.Findings)) > 0 {
		d.stages[i] = stageBlocked
	}
	// The round workflow takes a recorded verdict as the review's result, so none
	// is kept of a review that something failed after.
	if err != nil && !isFinal(err) {
		r.Verdict = nil
	}
	reviewed := err == nil && r.Verdict != nil
	if serr := d.saveResult(err); serr != nil {
		return serr
	}
	if reviewed {
		d.emit(Reviewed{Round: i + 1, Verdict: r.Verdict.Verdict, Findings: len(r.Verdict.Findings)})
	}
	return nil
}

// paidReview is the paid route's call of the reviewer. Its result is not yet
// recorded.
func (d *delivery) paidReview(ctx context.Context, round int, in ReviewInput, planErr error) (ReviewResult, error) {
	var none ReviewResult
	if err := d.allow(ctx); err != nil {
		return none, paidStop(planErr, err)
	}
	quote, err := d.opts.PaidReviewer.QuoteReview(ctx, in)
	if err != nil {
		return none, paidStop(planErr, err)
	}
	room, err := d.afford("reviewer", quote)
	if err != nil {
		return none, paidStop(planErr, err)
	}
	if err := d.startCall(stepReview, "reviewer"); err != nil {
		return none, err
	}
	d.emit(StageStarted{Round: round, Stage: StageReviewer, Model: PaidReviewerModel, Paid: true})
	began := time.Now()
	res, rerr := d.opts.PaidReviewer.ReviewPaid(ctx, in, room)
	d.emit(StageEnded{Round: round, Stage: StageReviewer, Elapsed: time.Since(began), Failed: rerr != nil})
	return res, d.account("reviewer", llm.BillingMetered, res.CostUSD, res.Model, res.Served, rerr)
}

// verdict reads the reviewer's answer about head into r.
func (d *delivery) verdict(ctx context.Context, head, answer string, r *Round) error {
	v, err := parseVerdict(answer, head)
	if err != nil {
		err = fmt.Errorf("the review is unusable: %w", err)
	} else {
		r.Verdict = &v
	}
	// Whatever the answer; also the last look before an approval is returned.
	if ierr := d.tree.intact(ctx, head); ierr != nil {
		err = errors.Join(err, fmt.Errorf("after the review: %w", ierr))
	}
	return err
}
