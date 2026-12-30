package develop

// The validation of a committed candidate: its checks and then its review, for a
// caller that saves what they are pinned to before either is started.

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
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
			if _, err := d.check(ctx, i, head, r); err != nil {
				return nil, keep(err)
			}
			return slices.Clone(r.Checks), nil
		},
		Review: func(ctx context.Context) (Verdict, error) {
			if !d.passed(head, r) {
				return Verdict{}, keep(fmt.Errorf("commit %s is not reviewed: not every check has passed on it", head))
			}
			if _, err := d.review(ctx, i, head, previous, r); err != nil {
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
