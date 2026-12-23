package develop

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/rustyeddy/agency/internal/llm"
	"github.com/rustyeddy/agency/internal/repo"
)

const (
	// maxFixRounds is how many times failed checks or blocking findings, taken
	// together, go back to the coder.
	maxFixRounds    = 2
	defaultMaxCalls = 6 // Coder and reviewer calls of every round.
	defaultRunTime  = 2 * time.Hour
)

// Outcome is how a delivery ended.
type Outcome string

// The outcomes of Deliver.
const (
	OutcomeApproved    Outcome = "approved"    // Checks passed and the review approved.
	OutcomeBlocked     Outcome = "blocked"     // Checks or findings remain after the fix rounds.
	OutcomeLimit       Outcome = "limit"       // Time, calls, dollars or a plan's quota ran out.
	OutcomeInterrupted Outcome = "interrupted" // The caller's context ended.
	OutcomeFailed      Outcome = "failed"      // Anything else.
)

// DeliverOptions configure Deliver.
type DeliverOptions struct {
	Dir          string  // Where to create the worktree; see CreateWorktree.
	Checks       []Check // Required; see RunChecks.
	CheckOptions CheckOptions
	Author       Identity // Of the commits.

	// Timeout is of the whole run; zero means 2 hours. The run can end later
	// than this: creating the worktree ignores the deadline and has its own
	// one-minute limit, and short cleanup steps (stopping a check, reading HEAD
	// after it) still run.
	Timeout  time.Duration
	MaxCalls int // Model calls, coder's and reviewer's. Zero means 6.
	// MaxUSD caps what metered calls (those not billed to a plan) may cost
	// together; zero means no cap. With a cap, a metered call of unknown cost
	// ends the run. No call is started once the cap is reached, but the call that
	// reaches it may pass it.
	MaxUSD float64
}

// Call is one model call that was made.
type Call struct {
	Role    string // "coder" or "reviewer".
	Billing string // llm.BillingPlan, or anything else for metered or unconfirmed.
	CostUSD *float64
}

// Round is what one round of a delivery did. Fields of steps it did not reach
// are empty.
type Round struct {
	Summary string // The coder's.
	Commit  string
	Checks  []CheckResult
	Verdict *Verdict
}

// Report is what Deliver did, whether or not it succeeded.
type Report struct {
	Outcome    Outcome
	Reason     string // Empty when approved.
	Worktree   Worktree
	PlanDigest string
	// Commit is set only when approved: the commit that passed the checks and was
	// reviewed, and HEAD of the worktree when Deliver returned.
	Commit string
	Rounds []Round
	Calls  []Call
	// MeteredUSD is the total reported cost of the metered calls. Nil means it is
	// unknown, because one of them reported none; it is not zero.
	MeteredUSD *float64
}

var (
	errLimit   = errors.New("run limit reached")
	errBlocked = errors.New("blocked")
)

// Deliver takes an approved plan to a reviewed commit on a new branch in a new
// worktree of checkout. It never pushes, merges or deletes anything.
//
// A partial clone is refused before anything is written.
//
// It does what Start does, then, for at most 1 + 2 rounds: the coder changes
// the worktree; agency commits every change on top of the previous head; the
// checks run on that commit; and, only if all passed, the reviewer reviews it.
// A failed check or a blocking finding goes back to the coder in the next
// round. A round that changes nothing ends the run.
//
// No hook, content filter, fsmonitor, signing or editor that the repository
// configures runs when committing, and a nested repository is never committed.
// Checks see the worktree, ignored files included, which the commit does not
// hold; a coder call that leaves a new ignored file therefore fails the run.
// A change to an ignored file that already existed is NOT detected. A reviewer,
// or any one check, that moves HEAD or changes tracked or unignored files fails
// the run; the worktree is looked at after each check. Not detected is a check
// that changes files and restores them itself. New ignored files that checks
// make are allowed, as builds make them, so a later check or round may see what
// an earlier one left there.
//
// Every file that differs from the base must be in the worktree byte for byte
// as committed, with the same type and executable bit, so a conversion such as
// eol=crlf on a changed file fails the run. Files unchanged from the base must
// be as checkout left them, which may itself be a conversion; one that a round
// changed and a later one put back may also be exactly as committed.
//
// Checks that could not be run (see ErrCheckNotRun, and an executable missing on
// the host) end the run without using a fix round. In a container, exit status
// 126 or 127 counts as a failed check, as a check can return it too.
//
// The error is nil only if the report's outcome is approved. An approval is a
// reviewer's advice about one commit, not permission to merge it.
func Deliver(ctx context.Context, checkout string, plan Plan, approval Approval, coder Coder, reviewer Reviewer, opts DeliverOptions) (Report, error) {
	d := &delivery{plan: plan, coder: coder, reviewer: reviewer, opts: opts}
	if d.opts.Timeout == 0 {
		d.opts.Timeout = defaultRunTime
	}
	if d.opts.MaxCalls == 0 {
		d.opts.MaxCalls = defaultMaxCalls
	}
	rctx := ctx
	err := d.validate()
	if err == nil {
		var cancel context.CancelFunc
		rctx, cancel = context.WithTimeout(ctx, d.opts.Timeout)
		defer cancel()
		err = d.run(rctx, checkout, approval)
	}
	r := &d.report
	r.MeteredUSD = metered(r.Calls)
	switch {
	case err == nil:
		r.Outcome = OutcomeApproved
		return *r, nil
	case ctx.Err() != nil:
		r.Outcome, err = OutcomeInterrupted, errors.Join(ctx.Err(), err)
	case errors.Is(rctx.Err(), context.DeadlineExceeded):
		r.Outcome, err = OutcomeLimit, fmt.Errorf("%w: the run took longer than %s: %w", errLimit, d.opts.Timeout, err)
	case errors.Is(err, errLimit) || errors.Is(err, llm.ErrQuota) && !errors.Is(err, llm.ErrRefused):
		r.Outcome = OutcomeLimit
	case errors.Is(err, errBlocked):
		r.Outcome = OutcomeBlocked
	default:
		r.Outcome = OutcomeFailed
	}
	err = fmt.Errorf("deliver issue %d: %w", plan.Issue, err)
	if r.Worktree.Path != "" {
		err = fmt.Errorf("%w (worktree %s on branch %s was left in place)", err, r.Worktree.Path, r.Worktree.Branch)
	}
	r.Reason = err.Error()
	return *r, err
}

// metered is the total cost of the metered calls, or nil if one is unknown.
func metered(calls []Call) *float64 {
	total := 0.0
	for _, c := range calls {
		if c.Billing == llm.BillingPlan {
			continue
		}
		if c.CostUSD == nil {
			return nil
		}
		total += *c.CostUSD
	}
	return &total
}

type delivery struct {
	plan     Plan
	coder    Coder
	reviewer Reviewer
	opts     DeliverOptions
	tree     *tree
	spent    float64 // Known metered dollars.
	report   Report
}

// validate checks what can be checked before anything is written.
func (d *delivery) validate() error {
	o := d.opts
	switch {
	case d.coder == nil || d.reviewer == nil:
		return errors.New("a coder and a reviewer are required")
	case len(o.Checks) == 0:
		return errors.New("checks are required")
	case !o.CheckOptions.Host && o.CheckOptions.Image == "":
		return errors.New("a check image is required unless host execution is asked for")
	case o.Timeout < 0 || o.MaxCalls < 0 || o.MaxUSD < 0 || math.IsNaN(o.MaxUSD):
		return errors.New("a limit is negative or not a number")
	}
	return nil
}

// beforeApproval runs between the last step of a delivery and the last look at
// the context. It is a seam for tests.
var beforeApproval = func() {}

func (d *delivery) run(ctx context.Context, checkout string, approval Approval) error {
	// Before setup: there, reading a missing object could fetch it.
	if checkout != "" {
		if err := repo.RefusePartialClone(ctx, checkout); err != nil {
			return err
		}
	}
	run, err := setup(ctx, checkout, d.plan, approval, Options{Dir: d.opts.Dir})
	d.report.Worktree, d.report.PlanDigest = run.Worktree, run.PlanDigest
	if err != nil {
		return err
	}
	if d.tree, err = openTree(ctx, run.Worktree, d.opts.Author); err != nil {
		return err
	}
	head := d.plan.Base
	var feedback *Feedback
	var previous []Finding
	for round := 0; ; round++ {
		d.report.Rounds = append(d.report.Rounds, Round{})
		r := &d.report.Rounds[round]
		if head, err = d.code(ctx, round, head, feedback, r); err != nil {
			return err
		}
		failed, err := d.check(ctx, head, r)
		if err != nil {
			return err
		}
		var remains string
		if failed != nil {
			feedback = &Feedback{Checks: []CheckResult{*failed}}
			remains = fmt.Sprintf("check %q fails on commit %s: %s", failed.Argv, head, failed.Err)
		} else {
			blocking, err := d.review(ctx, head, previous, r)
			if err != nil {
				return err
			}
			if len(blocking) == 0 {
				beforeApproval()
				if err := ctx.Err(); err != nil {
					return err
				}
				d.report.Commit = head
				return nil
			}
			previous = r.Verdict.Findings
			feedback = &Feedback{Findings: blocking}
			remains = fmt.Sprintf("%d blocking finding(s) on commit %s", len(blocking), head)
		}
		if round == maxFixRounds {
			return fmt.Errorf("%w after %d fix rounds: %s", errBlocked, maxFixRounds, remains)
		}
	}
}

// allow fails if another model call may not be made.
func (d *delivery) allow(ctx context.Context) error {
	switch {
	case ctx.Err() != nil:
		return ctx.Err()
	case len(d.report.Calls) >= d.opts.MaxCalls:
		return fmt.Errorf("%w: %d model calls were made", errLimit, len(d.report.Calls))
	case d.opts.MaxUSD > 0 && d.spent >= d.opts.MaxUSD:
		return fmt.Errorf("%w: metered calls cost $%.4f of a $%.4f cap", errLimit, d.spent, d.opts.MaxUSD)
	}
	return nil
}

// account records a call that was made. callErr is the call's own error, which
// matters more than what the call cost.
func (d *delivery) account(role, billing string, cost *float64, callErr error) error {
	if cost != nil && (*cost < 0 || math.IsNaN(*cost) || math.IsInf(*cost, 0)) {
		cost = nil
	}
	if cost != nil {
		c := *cost
		cost = &c
	}
	d.report.Calls = append(d.report.Calls, Call{Role: role, Billing: billing, CostUSD: cost})
	if billing != llm.BillingPlan && cost != nil {
		d.spent += *cost
	}
	if callErr != nil {
		return fmt.Errorf("%s: %w", role, callErr)
	}
	if d.opts.MaxUSD > 0 && billing != llm.BillingPlan && cost == nil {
		return fmt.Errorf("%w: the %s's call is metered and of unknown cost, so the dollar cap cannot be kept", errLimit, role)
	}
	return nil
}

// code has the coder work on top of head and commits what it did.
func (d *delivery) code(ctx context.Context, round int, head string, feedback *Feedback, r *Round) (string, error) {
	if err := d.allow(ctx); err != nil {
		return "", err
	}
	t := d.tree
	ignored, err := t.ignored(ctx)
	if err != nil {
		return "", err
	}
	nested, err := t.nested(ctx)
	if err != nil {
		return "", err
	}
	res, cerr := d.coder.Code(ctx, t.wt.Path, Task{Plan: d.plan, Feedback: feedback})
	r.Summary = res.Summary
	if err := d.account("coder", res.Billing, res.CostUSD, cerr); err != nil {
		return "", err
	}
	if err := t.onBranch(ctx, head); err != nil {
		return "", fmt.Errorf("after the coder: %w", err)
	}
	// Before any git command that could look into one.
	after, err := t.nested(ctx)
	if err != nil {
		return "", err
	}
	if n := added(nested, after); len(n) > 0 {
		return "", fmt.Errorf("the coder made a nested repository: %s", names(n))
	}
	if err := t.reset(ctx, head); err != nil {
		return "", err
	}
	now, err := t.ignored(ctx)
	if err != nil {
		return "", err
	}
	if n := added(ignored, now); len(n) > 0 {
		return "", fmt.Errorf("the coder left new ignored files, which checks would see but the commit would not hold: %s", names(n))
	}
	message := fmt.Sprintf("agency: issue #%d, round %d\n\nPlan digest: %s", d.plan.Issue, round+1, d.report.PlanDigest)
	sha, err := t.commit(ctx, head, message, ignored)
	r.Commit = sha
	if err != nil {
		return "", fmt.Errorf("commit: %w", err)
	}
	return sha, nil
}

// check runs the checks on head. It returns the check that failed, which the
// coder can be told about, or an error that ends the run.
func (d *delivery) check(ctx context.Context, head string, r *Round) (*CheckResult, error) {
	t := d.tree
	// Looked at after each check: a later one could pass on what an earlier one
	// changed, and put it back.
	var changed error
	opts := d.opts.CheckOptions
	opts.afterEach = func(c Check) error {
		if err := t.intact(ctx, head); err != nil {
			changed = fmt.Errorf("after check %q: %w", c.Argv, err)
		}
		return changed
	}
	results, cerr := RunChecks(ctx, t.wt.Path, d.opts.Checks, opts)
	r.Checks = results
	if ctx.Err() != nil {
		return nil, errors.Join(ctx.Err(), cerr)
	}
	if changed != nil {
		return nil, cerr // It wraps changed.
	}
	if cerr == nil {
		return nil, nil
	}
	if errors.Is(cerr, ErrCheckNotRun) || errors.Is(cerr, errCheckNotStarted) ||
		len(results) == 0 || results[len(results)-1].Err == "" {
		return nil, fmt.Errorf("the checks could not be run: %w", cerr)
	}
	return &results[len(results)-1], nil
}

// review has head reviewed and returns the blocking findings.
func (d *delivery) review(ctx context.Context, head string, previous []Finding, r *Round) ([]Finding, error) {
	t := d.tree
	diff, err := t.diff(ctx, head)
	if err != nil {
		return nil, err
	}
	if err := d.allow(ctx); err != nil {
		return nil, err
	}
	res, rerr := d.reviewer.Review(ctx, ReviewInput{Plan: d.plan, Base: d.plan.Base, Commit: head, Diff: diff,
		Checks: r.Checks, Previous: previous})
	if err := d.account("reviewer", res.Billing, res.CostUSD, rerr); err != nil {
		return nil, err
	}
	v, err := parseVerdict(res.Answer, head)
	if err != nil {
		return nil, fmt.Errorf("the review is unusable: %w", err)
	}
	r.Verdict = &v
	// Also the last look before an approval is returned.
	if err := t.intact(ctx, head); err != nil {
		return nil, fmt.Errorf("after the review: %w", err)
	}
	var blocking []Finding
	for _, f := range v.Findings {
		if f.Blocking {
			blocking = append(blocking, f)
		}
	}
	return blocking, nil
}
