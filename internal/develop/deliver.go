package develop

import (
	"context"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/rustyeddy/agency/internal/journal"
	"github.com/rustyeddy/agency/internal/llm"
	"github.com/rustyeddy/agency/internal/repo"
	"github.com/rustyeddy/agency/internal/rounds"
)

const (
	// maxFixRounds is how many times failed checks or blocking findings, taken
	// together, go back to the coder.
	maxFixRounds = 2
	// DefaultMaxCalls and DefaultTimeout are the limits of a run that names none.
	DefaultMaxCalls = 6             // Coder and reviewer calls of every round.
	DefaultTimeout  = 2 * time.Hour // Of the whole run.
)

// Outcome is how a delivery ended.
type Outcome string

// The outcomes of a delivery.
const (
	OutcomeApproved    Outcome = "approved"    // Checks passed and the review approved.
	OutcomeBlocked     Outcome = "blocked"     // Checks or findings remain after the fix rounds.
	OutcomeLimit       Outcome = "limit"       // Time, calls, dollars or a plan's quota ran out.
	OutcomeInterrupted Outcome = "interrupted" // The caller's context ended.
	OutcomeStopped     Outcome = "stopped"     // An error that may be temporary.
	// OutcomeFailed is an error that is final: the result or its billing cannot
	// be trusted, or trying again must end the same way.
	OutcomeFailed    Outcome = "failed"
	OutcomeAbandoned Outcome = "abandoned" // By Abandon.
)

// Resumable reports whether a run with this outcome can be taken up by Resume
// or given up by Abandon. The empty outcome is that of a run that recorded none.
func (o Outcome) Resumable() bool {
	switch o {
	case "", OutcomeInterrupted, OutcomeLimit, OutcomeStopped:
		return true
	}
	return false
}

// DeliverOptions configure Deliver.
type DeliverOptions struct {
	Dir          string  // Where to create the worktree; see CreateWorktree.
	Checks       []Check // Required; see RunChecks.
	CheckOptions CheckOptions
	// Format is optional: commands that format what the coder left, before it is
	// committed. They run as checks do, with CheckOptions; see Deliver.
	Format []Check
	Author Identity // Of the commits.
	// Journal is required; the run is recorded in it, for Resume, Abandon and
	// Load.
	Journal journal.Journal

	// Timeout is of the whole run, all its sessions together; zero means 2
	// hours. Time between sessions does not count, nor, after a crash, the time
	// since the last record. The checks made before anything is written count;
	// if they use the time up, nothing is written. The run can end later than
	// this: creating the worktree ignores the deadline and has its own
	// one-minute limit, and short cleanup steps (stopping a check, reading HEAD
	// after it) still run.
	Timeout  time.Duration
	MaxCalls int // Model calls, coder's and reviewer's. Zero means 6.
	// MaxUSD caps what metered calls (those not billed to a plan) may cost
	// together; zero means no cap. With a cap, a metered call of unknown cost
	// ends the run. Once the cap is reached no paid call is started, and no other
	// call either if one of those was metered; the plans' calls go on. A paid call
	// is started only if it is expected to fit under what is left, and is held to
	// a hard maximum that keeps the total within 110% of the cap. A call of the
	// plan's route that turns out to have been metered has no such maximum.
	MaxUSD float64

	// PaidCoder and PaidReviewer are the paid fallback; nil means none, and then
	// a plan's quota ends the run. Either needs a MaxUSD. When a call of Coder or
	// Reviewer fails with llm.ErrQuota, and not llm.ErrRefused, the paid route
	// serves the same step once, as a second call, and has that role for the rest
	// of the session. llm.ErrRefused never reaches it.
	PaidCoder    PaidCoder
	PaidReviewer PaidReviewer

	// Admit, if not nil, creates the worktree of a new run in place of Deliver
	// doing it itself; what it made is then read back (see Admission.Look). It
	// is not recorded.
	Admit func(context.Context, Admission) error

	// Validate, if not nil, has each committed candidate checked and reviewed
	// through the callbacks of the Validation, in place of Deliver calling them
	// itself. What it returns must be what they recorded. It is not recorded.
	Validate func(context.Context, Validation) (ValidationState, error)

	// Rounds, if not nil, has the rounds of a new run driven by the durable round
	// workflow, which the run records before its first effect; see Resume. It is
	// not recorded itself. Without it Deliver does the rounds itself.
	Rounds RoundRunner
}

// Call is one model call that was made.
type Call struct {
	Role string `json:"role"` // "coder" or "reviewer".
	// Billing is llm.BillingPlan, llm.BillingMetered for a paid call that
	// finished, or anything else for unconfirmed.
	Billing string   `json:"billing"`
	CostUSD *float64 `json:"cost_usd"`
	// Model is the model asked for and Served the one the provider says
	// answered. Either is empty if not known, as for a call that was cut off.
	Model  string `json:"model,omitempty"`
	Served string `json:"served,omitempty"`
}

var modelName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]{0,99}$`)

// recordedName is name if it can be recorded as a model's, or else empty.
func recordedName(name string) string {
	if modelName.MatchString(name) {
		return name
	}
	return ""
}

// Round is what one round of a delivery did. Fields of steps it did not reach
// are empty.
type Round struct {
	Summary string        `json:"summary"` // The coder's.
	Format  []CheckResult `json:"format,omitempty"`
	Commit  string        `json:"commit"`
	Checks  []CheckResult `json:"checks"`
	Verdict *Verdict      `json:"verdict"`
	// Rerun is set if the checks of Commit were run again. Checks holds the
	// results of the second run.
	Rerun *Rerun `json:"rerun,omitempty"`
}

// Rerun is why the checks of a commit were run a second time: one failed, and
// the coder that was told found nothing to change.
type Rerun struct {
	Checks []CheckResult `json:"checks"` // Of the first run, the failed one last.
	Reason string        `json:"reason"` // The summary of the coder.
}

// Session is one worktree of a run: Deliver makes the first, each Resume one
// more.
type Session struct {
	Path   string `json:"path"`
	Branch string `json:"branch"`
	Start  string `json:"start"` // The commit it was checked out at.
	// Exists is whether something was at Path when the report was made. A
	// session's worktree may never have been made.
	Exists bool `json:"exists"`

	token string // What the ownership marker of its worktree holds.
}

// Report is what a delivery did, whether or not it succeeded.
type Report struct {
	// RunID names the run that was attempted; empty if it was refused before it
	// was named. If the first record could not be written, the journal may not
	// have it.
	RunID string `json:"run_id"`
	// Plan is what was approved.
	Plan Plan `json:"plan"`
	// HostChecks is whether the checks run on the host; otherwise they run in
	// CheckImage.
	HostChecks bool      `json:"host_checks"`
	CheckImage string    `json:"check_image"`
	Sessions   []Session `json:"sessions"`
	Outcome    Outcome   `json:"outcome"`
	Reason     string    `json:"reason"` // Empty when approved.
	Worktree   Worktree  `json:"worktree"`
	PlanDigest string    `json:"plan_digest"`
	// Commit is set only when approved: the commit that passed the checks and was
	// reviewed, and HEAD of the worktree when Deliver returned.
	Commit string  `json:"commit"`
	Rounds []Round `json:"rounds"`
	Calls  []Call  `json:"calls"`
	// MaxUSD is the run's dollar cap; zero means none.
	MaxUSD float64 `json:"max_usd"`
	// MeteredUSD is the total reported cost of the metered calls. Nil means it is
	// unknown, because one of them reported none; it is not zero.
	MeteredUSD *float64 `json:"metered_usd"`
}

// describe fills in what the run was asked to do.
func (d *delivery) describe() {
	o := d.opts.CheckOptions
	d.report.MaxUSD = d.opts.MaxUSD
	d.report.Plan, d.report.HostChecks, d.report.CheckImage = d.plan, o.Host, o.Image
	if o.Host {
		d.report.CheckImage = "" // Not used.
	}
}

var (
	errLimit   = errors.New("run limit reached")
	errBlocked = errors.New("blocked")
)

// Deliver takes an approved plan to a reviewed commit on a new branch in a new
// worktree of checkout. It never pushes, merges or deletes anything.
//
// The run is recorded in opts.Journal, before and after the worktree is made,
// each model call and the checks. A step whose record cannot be written is not
// started, the run ends and nothing more is written, so that it stays
// resumable. An approval is returned only after it was recorded. A run that
// was interrupted, hit a limit, stopped on an error that may be temporary or
// lost its process can be taken up by Resume, or given up by Abandon (see
// Outcome.Resumable). A report with no RunID is of a run that never was,
// whatever its outcome.
//
// A partial clone is refused before anything is written.
//
// It does what Start does, then, for at most 1 + 2 rounds: the coder changes
// the worktree; the format commands, if any, run on what it changed; agency
// commits every change on top of the previous head; the checks run on that
// commit; and, only if all passed, the reviewer reviews it. A failed check or a
// blocking finding goes back to the coder in the next round. A round that
// changes nothing ends the run, with one exception, once in a whole run: if it
// followed a failed check and the coder left the worktree exactly at the commit,
// the checks of that commit are run again. The round that changed nothing is
// dropped, so it takes no fix round, though its call counts. If they pass, the
// commit is reviewed, and the reviewer is told of the failed run; if one fails
// again, the coder is told as after any failed check.
//
// The format commands of opts.Format run where checks do, in order, stopping at
// the first that fails, and only if the coder changed something. They may only
// change the content or executable bit of files that differ between the base and
// what the coder left; anything else they change, add or delete fails the run,
// as does moving HEAD or the branch, changing .git, or making a nested
// repository or a new ignored file. A command that fails, times out or cannot be
// run does not end the run: what it changed within that rule is committed. Their
// results are in the round; they use no model call and no fix round.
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
// eol=crlf on a changed file fails the run. In a resumed run, the committed
// bytes are put in place of what checkout made of such files. Files unchanged
// from the base must be as checkout left them, which may itself be a
// conversion; one that a round changed and a later one put back may also be
// exactly as committed.
//
// Checks that could not be run (see ErrCheckNotRun, and an executable missing on
// the host) stop the run without using a fix round. In a container, exit status
// 126 or 127 counts as a failed check, as a check can return it too.
//
// The error is nil only if the report's outcome is approved. An approval is a
// reviewer's advice about one commit, not permission to merge it.
func Deliver(ctx context.Context, checkout string, plan Plan, approval Approval, coder Coder, reviewer Reviewer, opts DeliverOptions) (Report, error) {
	d := &delivery{plan: plan, approval: approval, coder: coder, reviewer: reviewer, opts: opts, began: time.Now()}
	if d.opts.Timeout == 0 {
		d.opts.Timeout = DefaultTimeout
	}
	if d.opts.MaxCalls == 0 {
		d.opts.MaxCalls = DefaultMaxCalls
	}
	return d.drive(ctx, "deliver", checkout, func(ctx context.Context) error {
		return d.begin(ctx, checkout)
	})
}

// drive runs a delivery to its end, records how it ended and reports it. With
// begin, d is new: it is validated and begin prepares its first session.
// Without, d was restored and checked by Resume.
func (d *delivery) drive(ctx context.Context, verb, checkout string, begin func(context.Context) error) (Report, error) {
	rctx := ctx
	var err error
	if begin != nil {
		err = d.validate()
		validated()
	}
	if err == nil {
		var cancel context.CancelFunc
		rctx, cancel = context.WithDeadline(ctx, d.deadline())
		defer cancel()
		if begin != nil {
			err = begin(rctx)
		}
		if err == nil {
			err = d.run(rctx, checkout)
		}
	}
	r := &d.report
	// A run that was refused before it was named has nothing to describe.
	if r.RunID != "" {
		d.describe()
	}
	r.MeteredUSD = metered(r.Calls)
	for _, s := range d.sessions {
		r.Sessions = append(r.Sessions, s.report())
	}
	switch {
	case err == nil:
		r.Outcome = OutcomeApproved
	// First: an interruption or a limit at the same time must not hide it.
	case isFinal(err):
		r.Outcome = OutcomeFailed
	case ctx.Err() != nil:
		r.Outcome, err = OutcomeInterrupted, errors.Join(ctx.Err(), err)
	case errors.Is(rctx.Err(), context.DeadlineExceeded):
		r.Outcome, err = OutcomeLimit, fmt.Errorf("%w: the run took longer than %s: %w", errLimit, d.opts.Timeout, err)
	case errors.Is(err, errLimit) || errors.Is(err, llm.ErrQuota) && !errors.Is(err, llm.ErrRefused):
		r.Outcome = OutcomeLimit
	case errors.Is(err, errBlocked):
		r.Outcome = OutcomeBlocked
	default:
		r.Outcome = OutcomeStopped
	}
	if err != nil {
		err = d.explain(verb, err)
		r.Reason = err.Error()
	}
	// The final record. Nothing is written for a run that never was, or after
	// an append failed.
	if d.log.revision > 0 && d.log.broken == nil {
		if werr := d.save(stepNone); werr != nil {
			// An approval that was not recorded is none.
			if r.Outcome == OutcomeApproved {
				r.Outcome, r.Commit = OutcomeStopped, ""
			}
			err = d.explain(verb, errors.Join(werr, err))
			r.Reason = err.Error()
		}
	}
	return *r, err
}

// validated runs after a new delivery was validated, before its deadline is
// set. It is a seam for tests.
var validated = func() {}

// deadline is when this session must end.
func (d *delivery) deadline() time.Time { return d.began.Add(d.opts.Timeout - d.prior) }

// explain says which delivery err ended and what was left.
func (d *delivery) explain(verb string, err error) error {
	err = fmt.Errorf("%s issue %d: %w", verb, d.plan.Issue, err)
	if w := d.report.Worktree; w.Path != "" {
		err = fmt.Errorf("%w (worktree %s on branch %s was left in place)", err, w.Path, w.Branch)
	}
	return err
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
	approval Approval
	coder    Coder
	reviewer Reviewer
	opts     DeliverOptions
	tree     *tree
	spent    float64 // Known metered dollars.
	report   Report
	stages   []string        // Of report.Rounds.
	sessions []storedSession // The last one is this process's.
	began    time.Time       // When this session began.
	prior    time.Duration   // Running time of the sessions before it.
	log      runLog
	root     string // The checkout's canonical root, of a new run.
	// planOut holds, for each role whose plan reached its quota in this session,
	// the error that said so. The paid route has the role from then on.
	planOut map[string]error
	// revision is set for a revision of a published run; see Revise.
	revision *Revision
	// validations counts those of this session.
	validations int
	// roundWorkflow is the version of the round workflow that drives the run, or
	// empty for the loop of rounds.
	roundWorkflow string
	// moving and checkStarts are recorded for such a run; see runState.
	moving      string
	checkStarts int
}

// validate checks what can be checked before anything is written.
func (d *delivery) validate() error {
	o := d.opts
	switch {
	case d.coder == nil || d.reviewer == nil:
		return errors.New("a coder and a reviewer are required")
	case o.Journal == nil:
		return errors.New("a journal is required")
	case len(o.Checks) == 0:
		return errors.New("checks are required")
	case !o.CheckOptions.Host && o.CheckOptions.Image == "":
		return errors.New("a check image is required unless host execution is asked for")
	case o.Timeout < 0 || o.MaxCalls < 0 || o.MaxUSD < 0 || math.IsNaN(o.MaxUSD) || math.IsInf(o.MaxUSD, 0):
		return errors.New("a limit is negative or not a number")
	case (o.PaidCoder != nil || o.PaidReviewer != nil) && o.MaxUSD == 0:
		return errors.New("a paid fallback needs a dollar cap")
	}
	return recordable(d.plan, d.approval, o)
}

// recordable fails for text that the journal, which is JSON, would change.
func recordable(p Plan, a Approval, o DeliverOptions) error {
	c := o.CheckOptions
	texts := []string{p.Body, a.Approver, o.Dir, o.Author.Name, o.Author.Email, c.Image, c.PodmanPath, c.GoCache}
	for _, check := range slices.Concat(o.Checks, o.Format) {
		texts = append(texts, check.Argv...)
	}
	if slices.ContainsFunc(texts, func(s string) bool { return !utf8.ValidString(s) }) {
		return errors.New("the plan, approver, directory, author, checks or format commands hold text that is not UTF-8, which cannot be recorded")
	}
	return nil
}

// beforeApproval runs between the last step of a delivery and the last look at
// the context. It is a seam for tests.
var beforeApproval = func() {}

// begin checks a new delivery, writing nothing, and names it and its first
// session.
func (d *delivery) begin(ctx context.Context, checkout string) error {
	// Before precheck: there, reading a missing object could fetch it.
	if checkout != "" {
		if err := repo.RefusePartialClone(ctx, checkout); err != nil {
			return err
		}
	}
	branch := sessionBranch(d.plan, 1)
	root, err := precheck(ctx, checkout, d.plan, d.approval, d.plan.Base, branch, d.opts.Dir)
	if err != nil {
		return err
	}
	d.root = root
	// The last look before there is anything to record.
	if err := ctx.Err(); err != nil {
		return err
	}
	digest, token := d.plan.Digest(), random(16)
	id := fmt.Sprintf("develop-issue-%d-%s-%s", d.plan.Issue, digest[:12], random(8))
	d.sessions = []storedSession{{Path: d.opts.Dir, Branch: branch, Start: d.plan.Base, Token: token}}
	d.log = runLog{journal: d.opts.Journal, id: id, writer: token, created: d.began.UTC()}
	d.report.RunID, d.report.PlanDigest = id, digest
	if d.opts.Rounds != nil {
		d.roundWorkflow = rounds.Version
	}
	return nil
}

// run makes the session's worktree and does the rounds that are left.
func (d *delivery) run(ctx context.Context, checkout string) error {
	if d.revision != nil {
		return d.runExisting(ctx)
	}
	s := d.sessions[len(d.sessions)-1]
	if err := d.save(stepWorktree); err != nil {
		return err
	}
	var wt Worktree
	var err error
	if d.opts.Admit != nil {
		wt, err = d.admit(ctx, s)
	} else {
		wt, err = addWorktree(ctx, checkout, d.plan.Repo, s.Start, s.Branch, s.Path)
		d.report.Worktree = wt
		// A non-empty Worktree is one this call made, whatever the error.
		if wt.Path != "" {
			if merr := own(wt.Path, s.Token); merr != nil {
				err = errors.Join(err, fmt.Errorf("mark worktree %s as the run's: %w", wt.Path, merr))
			}
		}
	}
	if serr := d.save(stepNone); serr != nil {
		return errors.Join(serr, err)
	}
	if err != nil {
		return err
	}
	if d.tree, err = openTree(ctx, wt, d.plan.Base, d.opts.Author); err != nil {
		return err
	}
	if d.roundWorkflow != "" {
		return d.durableRounds(ctx)
	}
	return d.rounds(ctx)
}

// admit has the worktree of session s created by opts.Admit and reads it back.
// The report names it, whatever the error, if it has the session's marker.
func (d *delivery) admit(ctx context.Context, s storedSession) (Worktree, error) {
	a := Admission{RunID: d.log.id, Plan: d.plan, Approval: d.approval, Checkout: d.root,
		Branch: s.Branch, Path: s.Path, Token: s.Token}
	wt := Worktree{Path: s.Path, Branch: s.Branch, Base: s.Start}
	err := d.opts.Admit(ctx, a)
	if err == nil {
		var created bool
		if created, err = a.Look(ctx); err == nil && !created {
			err = fmt.Errorf("worktree %s on branch %s is not there, and it is not made again", s.Path, s.Branch)
		}
	}
	// An error here means only that the marker cannot be shown to be there.
	if marked, merr := a.marked(); merr == nil && marked {
		d.report.Worktree = wt
	}
	return wt, err
}

// rounds takes up the last round where it stands and goes on until a commit is
// approved or the run ends.
func (d *delivery) rounds(ctx context.Context) error {
	for {
		n := len(d.report.Rounds)
		if n == 0 || d.stages[n-1] == stageCheckFailed || d.stages[n-1] == stageBlocked {
			if n > maxFixRounds {
				return fmt.Errorf("%w after %d fix rounds: %s", errBlocked, maxFixRounds, d.remains(n-1))
			}
			d.report.Rounds, d.stages = append(d.report.Rounds, Round{}), append(d.stages, stageOpen)
			n++
		}
		i := n - 1
		r := &d.report.Rounds[i]
		feedback, previous := d.history(i)
		if d.stages[i] == stageOpen {
			// The plan's base, except in a revision, which starts at what was
			// published.
			head := d.tree.wt.Base
			if i > 0 {
				head = d.report.Rounds[i-1].Commit
			}
			*r = Round{}
			if err := d.code(ctx, i, head, feedback, r); err != nil {
				if !d.mayRerun(ctx, i, head, err) {
					return err
				}
				d.rerun(i)
				continue
			}
			d.stages[i] = stageCommitted
		}
		// Results of an earlier session do not count.
		r.Checks, r.Verdict = nil, nil
		head := r.Commit
		state, err := d.validateRound(ctx, i, head, previous, r)
		if err != nil {
			return err
		}
		if state == ValidationApproved {
			beforeApproval()
			if err := ctx.Err(); err != nil {
				return err
			}
			d.report.Commit = head
			return nil
		}
	}
}

// mayRerun reports whether err, of the coder of round i, lets the checks of
// head, the commit of the round before, run again.
func (d *delivery) mayRerun(ctx context.Context, i int, head string, err error) bool {
	if !errors.Is(err, errNoChange) || i == 0 || d.stages[i-1] != stageCheckFailed ||
		slices.ContainsFunc(d.report.Rounds, func(r Round) bool { return r.Rerun != nil }) {
		return false
	}
	// Format commands run only on what a coder changed, so results of theirs mean
	// that it did, though they undid it. The index can also hide a change, such
	// as of line endings.
	return d.report.Rounds[i].Format == nil && d.tree.intact(ctx, head) == nil
}

// rerun drops round i, whose coder changed nothing, and makes the round before
// it committed again, with its failed results kept in its Rerun.
func (d *delivery) rerun(i int) {
	last := &d.report.Rounds[i-1]
	last.Rerun = &Rerun{Checks: last.Checks, Reason: d.report.Rounds[i].Summary}
	last.Checks = nil
	d.stages[i-1] = stageCommitted
	d.report.Rounds, d.stages = d.report.Rounds[:i], d.stages[:i]
}

// history is what the coder of round i is told and what its reviewer is.
func (d *delivery) history(i int) (feedback *Feedback, previous []Finding) {
	for j := range i {
		if d.stages[j] == stageBlocked {
			previous = d.report.Rounds[j].Verdict.Findings
		}
	}
	if i == 0 {
		return nil, previous
	}
	last := d.report.Rounds[i-1]
	if d.stages[i-1] == stageCheckFailed {
		return &Feedback{Checks: []CheckResult{last.Checks[len(last.Checks)-1]}}, previous
	}
	return &Feedback{Findings: blocking(last.Verdict.Findings)}, previous
}

// remains says what was wrong with round i.
func (d *delivery) remains(i int) string {
	r := d.report.Rounds[i]
	if d.stages[i] == stageCheckFailed {
		f := r.Checks[len(r.Checks)-1]
		return fmt.Sprintf("check %q fails on commit %s: %s", f.Argv, r.Commit, f.Err)
	}
	return fmt.Sprintf("%d blocking finding(s) on commit %s", len(blocking(r.Verdict.Findings)), r.Commit)
}

func blocking(findings []Finding) []Finding {
	var out []Finding
	for _, f := range findings {
		if f.Blocking {
			out = append(out, f)
		}
	}
	return out
}

// allow fails if another model call may not be made.
func (d *delivery) allow(ctx context.Context) error {
	switch {
	case ctx.Err() != nil:
		return ctx.Err()
	case len(d.report.Calls) >= d.opts.MaxCalls:
		return fmt.Errorf("%w: %d model calls were made", errLimit, len(d.report.Calls))
	case d.capBlocks():
		return fmt.Errorf("%w: metered calls cost $%.4f of a $%.4f cap", errLimit, d.spent, d.opts.MaxUSD)
	}
	return nil
}

// capBlocks reports whether the dollar cap is reached and keeps even the plans'
// routes from another call. What paid calls cost does not: a plan call adds
// nothing to it, and it may be what makes the paid work of use. But if a call
// not made as a paid one was not billed to its plan, the next may not be either.
func (d *delivery) capBlocks() bool {
	return d.opts.MaxUSD > 0 && d.spent >= d.opts.MaxUSD && slices.ContainsFunc(d.report.Calls, func(c Call) bool {
		return c.Billing != llm.BillingPlan && c.Billing != llm.BillingMetered
	})
}

// saveResult records a step that ended with err, and returns err. If err is
// final the record already says so, so that a process that dies next does not
// leave a run that can be resumed.
func (d *delivery) saveResult(err error) error {
	if isFinal(err) {
		d.report.Outcome, d.report.Reason = OutcomeFailed, err.Error()
	}
	return errors.Join(d.save(stepNone), err)
}

// startCall records that a call is about to be made. Until account replaces it,
// it is a call of unknown billing and cost.
func (d *delivery) startCall(step, role string) error {
	d.report.Calls = append(d.report.Calls, Call{Role: role})
	return d.save(step)
}

// account records what the call that was started did. model and served are as in
// Result. callErr is the call's own error, which matters more than what the call
// cost.
func (d *delivery) account(role, billing string, cost *float64, model, served string, callErr error) error {
	if cost != nil && (*cost < 0 || math.IsNaN(*cost) || math.IsInf(*cost, 0)) {
		cost = nil
	}
	if cost != nil {
		c := *cost
		cost = &c
	}
	d.report.Calls[len(d.report.Calls)-1] = Call{Role: role, Billing: billing, CostUSD: cost,
		Model: recordedName(model), Served: recordedName(served)}
	if billing != llm.BillingPlan && cost != nil {
		d.spent += *cost
	}
	if callErr != nil {
		note := ""
		if d.opts.MaxUSD > 0 && billing != llm.BillingPlan && billing != llm.BillingMetered && errors.Is(callErr, llm.ErrQuota) {
			note = " (that the plan was billed is not confirmed, so no paid call follows)"
		}
		return fmt.Errorf("%s: %w%s", role, callErr, note)
	}
	if d.opts.MaxUSD > 0 && billing != llm.BillingPlan && cost == nil {
		return fmt.Errorf("%w: the %s's call is metered and of unknown cost, so the dollar cap cannot be kept", errLimit, role)
	}
	return nil
}

// fallsBack reports whether err, of the last call, one of role's plan, moves the
// role to its paid route: only a quota, never a refusal, whatever else it
// matches, and only of a call confirmed to be the plan's.
func (d *delivery) fallsBack(role string, err error) bool {
	has := role == "coder" && d.opts.PaidCoder != nil || role == "reviewer" && d.opts.PaidReviewer != nil
	if !has || d.report.Calls[len(d.report.Calls)-1].Billing != llm.BillingPlan || !errors.Is(err, llm.ErrQuota) || errors.Is(err, llm.ErrRefused) || isFinal(err) || d.log.broken != nil {
		return false
	}
	if d.planOut == nil {
		d.planOut = map[string]error{}
	}
	d.planOut[role] = err
	return true
}

// paidStop is err, which kept a paid call from starting after planErr. A limit
// still says that a quota led to it.
func paidStop(planErr, err error) error {
	if errors.Is(err, errLimit) {
		return fmt.Errorf("%w (after %w)", err, planErr)
	}
	// Not wrapped: what stopped the paid route is the error, not the quota.
	return fmt.Errorf("the paid route cannot be used: %w (after %v)", err, planErr)
}

// code has the coder work on top of head, formats what it did and commits it.
func (d *delivery) code(ctx context.Context, round int, head string, feedback *Feedback, r *Round) error {
	tree, message, err := d.implement(ctx, round, head, feedback, r)
	if err != nil {
		return err
	}
	sha, err := d.tree.commitTree(ctx, head, tree, message)
	if err == nil {
		err = d.tree.intact(ctx, sha)
	}
	r.Commit = sha
	if err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

// implement has the coder work on top of head, formats what it did and stages
// it. It returns the staged tree and the message to commit it with.
func (d *delivery) implement(ctx context.Context, round int, head string, feedback *Feedback, r *Round) (string, string, error) {
	planErr := d.planOut["coder"]
	if planErr == nil {
		if err := d.allow(ctx); err != nil {
			return "", "", err
		}
	}
	t := d.tree
	ignored, err := t.ignored(ctx)
	if err != nil {
		return "", "", err
	}
	nested, err := t.nested(ctx)
	if err != nil {
		return "", "", err
	}
	task := Task{Plan: d.plan, Feedback: feedback, Revision: d.revision}
	if planErr == nil {
		if err := d.startCall(stepCoder, "coder"); err != nil {
			return "", "", err
		}
		res, cerr := d.coder.Code(ctx, t.wt.Path, task)
		r.Summary = res.Summary
		if err := d.saveResult(d.account("coder", res.Billing, res.CostUSD, res.Model, res.Served, cerr)); err != nil {
			if !d.fallsBack("coder", err) {
				return "", "", err
			}
			planErr, task.Partial = err, true
			// Before another coder goes on with what this one left.
			if err := d.inspect(ctx, "the coder", head, nested, ignored); err != nil {
				return "", "", err
			}
		}
	}
	if planErr != nil {
		if err := d.paidCode(ctx, task, planErr, r); err != nil {
			return "", "", err
		}
	}
	// Before anything of it is committed. The worktree is left as it is.
	if d.revision != nil && strings.HasPrefix(strings.TrimSpace(r.Summary), PlanChangeMarker) {
		return "", "", fmt.Errorf("%w: the coder says the feedback needs a change of the plan, which is for the operator: %.2000q", errBlocked, r.Summary)
	}
	if err := d.inspect(ctx, "the coder", head, nested, ignored); err != nil {
		return "", "", err
	}
	if err := d.format(ctx, head, nested, ignored, r); err != nil {
		return "", "", err
	}
	what := "round"
	if d.revision != nil {
		what = "revision round"
	}
	message := fmt.Sprintf("agency: issue #%d, %s %d\n\nPlan digest: %s", d.plan.Issue, what, round+1, d.report.PlanDigest)
	tree, err := t.prepare(ctx, head, ignored)
	if err != nil {
		return "", "", fmt.Errorf("commit: %w", err)
	}
	return tree, message, nil
}

// paidCode is the paid route's call of the coder.
func (d *delivery) paidCode(ctx context.Context, task Task, planErr error, r *Round) error {
	if err := d.allow(ctx); err != nil {
		return paidStop(planErr, err)
	}
	quote, err := d.opts.PaidCoder.QuoteCode(ctx, task)
	if err != nil {
		return paidStop(planErr, err)
	}
	room, err := d.afford("coder", quote)
	if err != nil {
		return paidStop(planErr, err)
	}
	if err := d.startCall(stepCoder, "coder"); err != nil {
		return err
	}
	res, cerr := d.opts.PaidCoder.CodePaid(ctx, d.tree.wt.Path, task, room)
	r.Summary = res.Summary
	return d.saveResult(d.account("coder", llm.BillingMetered, res.CostUSD, res.Model, res.Served, cerr))
}

// format runs the format commands, if there are any and the coder changed
// something since head, and records what they did in r. It does not fail because
// a command failed. It fails if they did what inspect refuses, or changed more
// than the content of files that this run has changed. nested and ignored are as
// for inspect, which must have passed.
func (d *delivery) format(ctx context.Context, head string, nested, ignored map[string]bool, r *Round) error {
	if len(d.opts.Format) == 0 {
		return nil
	}
	t := d.tree
	coded, err := t.writeTree(ctx)
	if err != nil {
		return err
	}
	changed, err := t.changes(ctx, head, coded)
	if err != nil || len(changed) == 0 {
		return err
	}
	results, ferr := RunChecks(ctx, t.wt.Path, d.opts.Format, d.opts.CheckOptions)
	if len(results) == 0 && ferr != nil {
		results = []CheckResult{{Argv: slices.Clone(d.opts.Format[0].Argv), ExitCode: -1, Commit: head, Err: ferr.Error()}}
	}
	r.Format = results
	// A command that ran because HEAD had moved is not recorded, as in runChecks.
	for i, res := range results {
		if res.Commit != head {
			r.Format = results[:i]
			return errors.Join(final(fmt.Errorf("format command %q ran on commit %s, not %s", res.Argv, res.Commit, head)), ferr)
		}
	}
	if ctx.Err() != nil {
		return errors.Join(ctx.Err(), ferr)
	}
	if err := d.inspect(ctx, "a format command", head, nested, ignored); err != nil {
		return err
	}
	formatted, err := t.writeTree(ctx)
	if err != nil {
		return err
	}
	diff, err := t.changes(ctx, coded, formatted)
	if err != nil {
		return err
	}
	run, err := t.changes(ctx, t.base, coded)
	if err != nil {
		return err
	}
	ours := map[string]bool{}
	for _, c := range run {
		ours[c.path] = true
	}
	var other []string
	for _, c := range diff {
		if c.status != "M" || !ours[c.path] {
			other = append(other, c.path)
		}
	}
	if len(other) > 0 {
		return final(fmt.Errorf("the format commands may only change files this run has changed, but they changed, added or deleted: %s", names(other)))
	}
	return nil
}

// inspect looks at what a coder call or the format commands left, which who
// names: it fails if HEAD, the branch or .git changed, a nested repository or a
// new ignored file was made. It resets the index to head.
func (d *delivery) inspect(ctx context.Context, who, head string, nested, ignored map[string]bool) error {
	t := d.tree
	if err := t.onBranch(ctx, head); err != nil {
		return fmt.Errorf("after %s: %w", who, err)
	}
	// Before any git command that could look into one.
	after, err := t.nested(ctx)
	if err != nil {
		return err
	}
	if n := added(nested, after); len(n) > 0 {
		return final(fmt.Errorf("%s made a nested repository: %s", who, names(n)))
	}
	if err := t.reset(ctx, head); err != nil {
		return err
	}
	now, err := t.ignored(ctx)
	if err != nil {
		return err
	}
	if n := added(ignored, now); len(n) > 0 {
		return final(fmt.Errorf("%s left new ignored files, which checks would see but the commit would not hold: %s", who, names(n)))
	}
	return nil
}

// check records and runs the checks on head, the commit of round i. It reports
// whether one failed, which the coder can be told about, or an error that ends
// the run.
func (d *delivery) check(ctx context.Context, i int, head string, r *Round) (bool, error) {
	if d.roundWorkflow != "" {
		d.checkStarts++
	}
	if err := d.save(stepChecks); err != nil {
		return false, err
	}
	failed, err := d.runChecks(ctx, head, r)
	if failed {
		d.stages[i] = stageCheckFailed
	}
	if err := d.saveResult(err); err != nil {
		return false, err
	}
	return failed, nil
}

func (d *delivery) runChecks(ctx context.Context, head string, r *Round) (bool, error) {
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

// review has head, the commit of round i, reviewed and reports whether the
// review has blocking findings.
func (d *delivery) review(ctx context.Context, i int, head string, previous []Finding, r *Round) (bool, error) {
	t := d.tree
	diff, err := t.diff(ctx, head)
	if err != nil {
		return false, err
	}
	in := ReviewInput{Plan: d.plan, Base: d.plan.Base, Commit: head, Diff: diff, Checks: r.Checks, Previous: previous, Rerun: r.Rerun}
	if d.revision != nil {
		in.Amendments = d.revision.Amendments
	}
	var res ReviewResult
	planErr := d.planOut["reviewer"]
	if planErr == nil {
		if err := d.allow(ctx); err != nil {
			return false, err
		}
		if err := d.startCall(stepReview, "reviewer"); err != nil {
			return false, err
		}
		var rerr error
		res, rerr = d.reviewer.Review(ctx, in)
		err = d.account("reviewer", res.Billing, res.CostUSD, res.Model, res.Served, rerr)
		if d.fallsBack("reviewer", err) {
			planErr = err
			if serr := d.saveResult(nil); serr != nil {
				return false, errors.Join(serr, err)
			}
		}
	}
	if planErr != nil {
		res, err = d.paidReview(ctx, in, planErr)
	}
	if err == nil {
		err = d.verdict(ctx, head, res.Answer, r)
	}
	blocked := err == nil && len(blocking(r.Verdict.Findings)) > 0
	if blocked {
		d.stages[i] = stageBlocked
	}
	// A run of the round workflow takes a recorded verdict as the review's result,
	// so none is kept of a review that something failed after.
	if err != nil && d.roundWorkflow != "" && !isFinal(err) {
		r.Verdict = nil
	}
	if err := d.saveResult(err); err != nil {
		return false, err
	}
	return blocked, nil
}

// paidReview is the paid route's call of the reviewer. Its result is not yet
// recorded.
func (d *delivery) paidReview(ctx context.Context, in ReviewInput, planErr error) (ReviewResult, error) {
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
	res, rerr := d.opts.PaidReviewer.ReviewPaid(ctx, in, room)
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
