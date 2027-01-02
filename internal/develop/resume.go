package develop

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/rustyeddy/agency/internal/journal"
	"github.com/rustyeddy/agency/internal/repo"
	"github.com/rustyeddy/agency/internal/rounds"
)

// ResumeOptions configure Resume.
type ResumeOptions struct {
	Dir     string          // Where to create the new worktree; see CreateWorktree.
	Journal journal.Journal // Required: the one that holds the run.

	// Limits of the whole run, the sessions before this one included. Zero
	// means as recorded. They may be raised, never lowered. A run without a
	// dollar cap may be given one if every recorded call is known to have been
	// billed to a plan.
	MaxCalls int
	MaxUSD   float64
	Timeout  time.Duration

	// MaxRounds is as in DeliverOptions, and as the other limits here. A blocked
	// run is taken up only if it is above the number of its rounds.
	MaxRounds int

	// PaidCoder and PaidReviewer are as in DeliverOptions. They are not
	// recorded: without them here, a resumed run makes no paid call.
	PaidCoder    PaidCoder
	PaidReviewer PaidReviewer

	// Admit is as in DeliverOptions. Only DeliverAdmitted uses it, and requires
	// it.
	Admit func(context.Context, Admission) error

	// Validate is as in DeliverOptions.
	Validate func(context.Context, Validation) (ValidationState, error)

	// Rounds is required, as in DeliverOptions.
	Rounds RoundRunner

	// Progress is as in DeliverOptions.
	Progress func(Event)
}

// takesRounds fails if d, a restored run, cannot go on with the rounds of opts.
func (d *delivery) takesRounds(opts ResumeOptions) error {
	if d.roundWorkflow == "" {
		return fmt.Errorf("the run was recorded before the round workflow %s and cannot be resumed: "+
			"give it up with `agency develop abandon`", rounds.Version)
	}
	if opts.Rounds == nil {
		return fmt.Errorf("the run is driven by the round workflow %s, which was not given", d.roundWorkflow)
	}
	return nil
}

// Resume goes on with a run of Deliver that did not finish: one with no
// recorded outcome, whose process died, or one that ended "interrupted",
// "limit" or "stopped". It also takes a run that ended "blocked", with a failed
// check or a blocking review in its last round, if opts.MaxRounds is above the
// number of its rounds and two model calls are left for the next one. Every
// other outcome is final. The plan, approval, checks, format
// commands, author and limits are the recorded ones; the coder and reviewer are not recorded and are
// given again.
//
// The new session works in a new worktree at opts.Dir, on the branch of the run
// with -r2, -r3 and so on added, at the commit of the last round that was
// committed, or the plan's base. Files that differ from the plan's base are
// given their committed bytes there, so that checkout's conversions do not
// change what is checked. A symlink that differs and that checkout did not make
// as committed (with core.symlinks=false, say) stops the run. Edits that were
// not committed stay in the old worktree and are not used. A round done again
// starts with the plan's coder and reviewer, whether or not a paid route had
// taken over before, and is not an extra fix round. A run that has not yet run
// checks again for a coder that changed nothing (see Deliver) may do so.
//
// Once the run and checkout are verified, the unfinished step of the rounds is
// reconciled. A commit that is proven to be the intended one is taken up, and
// one proven never to have been made is made, in the old worktree. No model call
// or run of the checks that was started and has no recorded result is repeated,
// and neither is a commit of which nothing proves what became: Resume is then
// refused and the worktree left. A recorded approval stands. While another
// process works on the rounds, Resume is refused too.
//
// Nothing is written, and the report is empty, if the run is refused: its
// record is unusable or final, it was recorded before the round workflow, a
// limit is used up (the time may run out while the run is being checked), or the
// plan, approval, origin, commits or opts.Dir do not pass. Otherwise it is as
// Deliver.
//
// Resuming a run whose first process is still alive is safe for the result:
// only one of them can record the next revision, and the other stops without an
// approval. It may cost an extra model call. So may a call that outlives a
// killed process: it goes on by itself, in the old worktree, until it ends.
func Resume(ctx context.Context, checkout, runID string, coder Coder, reviewer Reviewer, opts ResumeOptions) (Report, error) {
	began := time.Now()
	d, err := resume(ctx, began, checkout, runID, coder, reviewer, opts)
	if err != nil {
		return Report{}, fmt.Errorf("resume run %s: %w", runID, err)
	}
	return d.drive(ctx, "resume", checkout, nil)
}

// resume checks everything about going on with a run, in a session that began
// at began, and writes nothing.
func resume(ctx context.Context, began time.Time, checkout, runID string, coder Coder, reviewer Reviewer, opts ResumeOptions) (_ *delivery, err error) {
	switch {
	case coder == nil || reviewer == nil:
		return nil, errors.New("a coder and a reviewer are required")
	case opts.MaxCalls < 0 || opts.Timeout < 0 || opts.MaxRounds < 0 || opts.MaxUSD < 0 || math.IsNaN(opts.MaxUSD) || math.IsInf(opts.MaxUSD, 0):
		return nil, errors.New("a limit is negative or not a number")
	case opts.MaxRounds > MaxRoundsLimit:
		return nil, fmt.Errorf("MaxRounds %d is above %d", opts.MaxRounds, MaxRoundsLimit)
	}
	s, rec, err := loadState(opts.Journal, runID)
	if err != nil {
		return nil, err
	}
	// A blocked run may be given another round; see anotherRound.
	if s.Outcome != OutcomeBlocked {
		if err := resumable(s.Outcome); err != nil {
			return nil, err
		}
	}
	d := s.restore()
	d.coder, d.reviewer, d.began = coder, reviewer, began
	if err := d.takesRounds(opts); err != nil {
		return nil, err
	}
	if s.Outcome == OutcomeBlocked {
		if err := d.anotherRound(opts); err != nil {
			return nil, err
		}
	}
	if err := d.raise(opts); err != nil {
		return nil, err
	}
	// The limits are known: the rest of the session has one deadline.
	parent := ctx
	ctx, cancel := context.WithDeadline(ctx, d.deadline())
	defer cancel()
	defer func() {
		if parent.Err() == nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
			err = errors.Join(fmt.Errorf("%w: the run's time ran out while it was being checked; raise Timeout", errLimit), err)
		}
	}()
	if (opts.PaidCoder != nil || opts.PaidReviewer != nil) && d.opts.MaxUSD == 0 {
		return nil, errors.New("a paid fallback needs a dollar cap")
	}
	d.opts.PaidCoder, d.opts.PaidReviewer = opts.PaidCoder, opts.PaidReviewer
	d.opts.Dir, d.opts.Journal, d.opts.Validate = opts.Dir, opts.Journal, opts.Validate
	d.opts.Rounds, d.opts.Progress = opts.Rounds, opts.Progress
	if err := recordable(d.plan, d.approval, d.opts); err != nil {
		return nil, err
	}

	// First: below it, reading a missing object could fetch it.
	if checkout != "" {
		if err := repo.RefusePartialClone(ctx, checkout); err != nil {
			return nil, err
		}
	}
	branch := sessionBranch(d.plan, len(d.sessions)+1)
	// verify checks the checkout, the approval and the recorded commits, and
	// returns the commit to go on from and the checkout's root.
	verify := func() (string, string, error) {
		head, commits := d.plan.Base, []string{}
		for i, r := range d.report.Rounds {
			if d.stages[i] != stageOpen {
				head = r.Commit
				commits = append(commits, r.Commit)
			}
		}
		root, err := precheck(ctx, checkout, d.plan, d.approval, head, branch, opts.Dir)
		if err != nil {
			return "", "", err
		}
		prev := d.plan.Base
		for _, sha := range commits {
			if err := onlyParent(ctx, root, sha, prev); err != nil {
				return "", "", fmt.Errorf("the recorded commits are not the run's chain: %w", err)
			}
			prev = sha
		}
		return head, root, ctx.Err()
	}
	head, root, err := verify()
	if err != nil {
		return nil, err
	}

	token := random(16)
	d.log = runLog{journal: opts.Journal, id: runID, writer: token, created: rec.CreatedAt, revision: rec.Revision, last: rec.RevisionID}
	// Only now, verified, may recovery change Git. It records a commit that it
	// makes.
	d.root = root
	if err := d.recoverRounds(ctx); err != nil {
		return nil, err
	}
	// It may have taken up a commit.
	if head, _, err = verify(); err != nil {
		return nil, err
	}
	d.sessions = append(d.sessions, storedSession{Path: opts.Dir, Branch: branch, Start: head, Token: token})
	d.report.RunID = runID
	return d, nil
}

// unstarted reports whether the run can be resumed and has done nothing but,
// perhaps, make its first worktree.
func (s runState) unstarted() bool {
	return s.Outcome.Resumable() && len(s.Sessions) == 1 && len(s.Calls) == 0 &&
		!slices.ContainsFunc(s.Rounds, func(r storedRound) bool { return r.Stage != stageOpen })
}

// Unstarted returns the run and whether it is one that DeliverAdmitted can take
// up: it can be resumed, has one session, made no call and has no commit. It
// writes nothing.
func Unstarted(j journal.Journal, runID string) (Report, bool, error) {
	s, _, err := loadState(j, runID)
	if err != nil {
		return Report{}, false, err
	}
	return loaded(runID, s), s.unstarted(), nil
}

// Commands returns the check and format commands that the run recorded. It
// writes nothing.
func Commands(j journal.Journal, runID string) (checks, format [][]string, err error) {
	s, _, err := loadState(j, runID)
	if err != nil {
		return nil, nil, err
	}
	for _, c := range s.Checks {
		checks = append(checks, c.Argv)
	}
	for _, c := range s.Format {
		format = append(format, c.Argv)
	}
	return checks, format, nil
}

// Limits returns the limits that the run would have if it were taken up with
// those of opts, or why it could not be. It writes nothing.
func Limits(j journal.Journal, runID string, opts ResumeOptions) (maxCalls, maxRounds int, timeout time.Duration, maxUSD float64, err error) {
	s, _, err := loadState(j, runID)
	if err != nil {
		return 0, 0, 0, 0, err
	}
	d := s.restore()
	if err := d.raise(opts); err != nil {
		return 0, 0, 0, 0, err
	}
	return d.opts.MaxCalls, d.opts.MaxRounds, d.opts.Timeout, d.opts.MaxUSD, nil
}

// DeliverAdmitted takes up a run of Deliver with an Admit that did not get past
// its first worktree (see Unstarted). Unlike Resume it keeps the recorded
// session: the same path, branch and marker, which opts.Admit creates or finds
// created. opts.Dir is not used. Limits and paid agents are as for Resume, and
// so is a run whose first process is still alive.
func DeliverAdmitted(ctx context.Context, checkout, runID string, coder Coder, reviewer Reviewer, opts ResumeOptions) (Report, error) {
	d, err := admitted(ctx, time.Now(), checkout, runID, coder, reviewer, opts)
	if err != nil {
		return Report{}, fmt.Errorf("deliver run %s: %w", runID, err)
	}
	return d.drive(ctx, "deliver", checkout, nil)
}

// admitted checks everything about taking up an unstarted run, in a session that
// began at began, and writes nothing. It does not ask that the branch and the
// directory are free, as they may have been made.
func admitted(ctx context.Context, began time.Time, checkout, runID string, coder Coder, reviewer Reviewer, opts ResumeOptions) (_ *delivery, err error) {
	switch {
	case coder == nil || reviewer == nil:
		return nil, errors.New("a coder and a reviewer are required")
	case opts.Admit == nil:
		return nil, errors.New("an admission is required")
	case opts.MaxCalls < 0 || opts.Timeout < 0 || opts.MaxRounds < 0 || opts.MaxUSD < 0 || math.IsNaN(opts.MaxUSD) || math.IsInf(opts.MaxUSD, 0):
		return nil, errors.New("a limit is negative or not a number")
	case opts.MaxRounds > MaxRoundsLimit:
		return nil, fmt.Errorf("MaxRounds %d is above %d", opts.MaxRounds, MaxRoundsLimit)
	}
	s, rec, err := loadState(opts.Journal, runID)
	if err != nil {
		return nil, err
	}
	if !s.unstarted() {
		return nil, errors.New("the run has started or ended, so its first worktree is not taken up")
	}
	d := s.restore()
	d.coder, d.reviewer, d.began = coder, reviewer, began
	if err := d.takesRounds(opts); err != nil {
		return nil, err
	}
	if err := d.raise(opts); err != nil {
		return nil, err
	}
	parent := ctx
	ctx, cancel := context.WithDeadline(ctx, d.deadline())
	defer cancel()
	defer func() {
		if parent.Err() == nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
			err = errors.Join(fmt.Errorf("%w: the run's time ran out while it was being checked; raise Timeout", errLimit), err)
		}
	}()
	if (opts.PaidCoder != nil || opts.PaidReviewer != nil) && d.opts.MaxUSD == 0 {
		return nil, errors.New("a paid fallback needs a dollar cap")
	}
	d.opts.PaidCoder, d.opts.PaidReviewer = opts.PaidCoder, opts.PaidReviewer
	d.opts.Dir, d.opts.Journal, d.opts.Admit = d.sessions[0].Path, opts.Journal, opts.Admit
	d.opts.Validate, d.opts.Rounds, d.opts.Progress = opts.Validate, opts.Rounds, opts.Progress
	if err := Verify(d.plan, d.approval); err != nil {
		return nil, err
	}
	if err := recordable(d.plan, d.approval, d.opts); err != nil {
		return nil, err
	}
	if checkout == "" {
		return nil, errors.New("a checkout path is required")
	}
	if err := repo.RefusePartialClone(ctx, checkout); err != nil {
		return nil, err
	}
	// The admission is pinned to the root, whatever directory of it was given.
	top, err := git(ctx, checkout, "rev-parse", "--show-toplevel")
	if err != nil {
		return nil, fmt.Errorf("checkout %s: not a git checkout: %w", checkout, err)
	}
	if d.root, err = filepath.EvalSymlinks(top); err != nil {
		return nil, fmt.Errorf("checkout %s: %w", checkout, err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	d.log = runLog{journal: opts.Journal, id: runID, writer: random(16), created: rec.CreatedAt, revision: rec.Revision, last: rec.RevisionID}
	d.report.RunID = runID
	return d, nil
}

// onlyParent fails unless sha is a commit of the repository at dir whose only
// parent is prev.
func onlyParent(ctx context.Context, dir, sha, prev string) error {
	out, err := git(ctx, dir, "cat-file", "commit", sha)
	if err != nil {
		return err
	}
	return parentIs(out, sha, prev)
}

// anotherRound fails unless d, a restored blocked run, can be given another
// round with opts.
func (d *delivery) anotherRound(opts ResumeOptions) error {
	n := len(d.stages)
	if !d.endedBlocked() {
		return resumable(OutcomeBlocked)
	}
	if n >= MaxRoundsLimit {
		return fmt.Errorf("the run is blocked after %d rounds, the most that --max-rounds allows, which is final", n)
	}
	if max(d.opts.MaxRounds, opts.MaxRounds) <= n {
		return fmt.Errorf("the run is blocked after %d rounds; to give it another, raise MaxRounds with --max-rounds %d or more", n, n+1)
	}
	// The coder's and the reviewer's.
	if used := d.tally.Totals().Calls; max(d.opts.MaxCalls, opts.MaxCalls)-used < 2 {
		return fmt.Errorf("%w: %d model calls were made and a round needs two; raise MaxCalls with --max-calls %d or more", errLimit, used, used+2)
	}
	return nil
}

// endedBlocked reports whether the last round of d ended with a failed check or
// a blocking review.
func (d *delivery) endedBlocked() bool {
	n := len(d.stages)
	return n > 0 && (d.stages[n-1] == stageCheckFailed || d.stages[n-1] == stageBlocked)
}

// BlockedRun is what can be done about a blocked run.
type BlockedRun struct {
	// MaxRounds takes it up for one more round; zero if it can have none.
	MaxRounds int
	// MaxCalls is the limit to raise to as well; zero if the recorded one leaves
	// enough for a round.
	MaxCalls int
	// Overridable is whether the blocking findings can be waived instead.
	Overridable bool
}

// Blocked says what can be done about the run, which is nothing unless it is
// blocked. It writes nothing.
func Blocked(j journal.Journal, runID string) (BlockedRun, error) {
	var b BlockedRun
	s, _, err := loadState(j, runID)
	if err != nil || s.Outcome != OutcomeBlocked {
		return b, err
	}
	d := s.restore()
	if n := len(d.stages); d.endedBlocked() && n < MaxRoundsLimit && d.roundWorkflow != "" {
		b.MaxRounds = n + 1
		// Room for the round and for one more after it.
		if used := d.tally.Totals().Calls; d.opts.MaxCalls-used < 2 {
			b.MaxCalls = used + 4
		}
	}
	b.Overridable = s.overridable() == nil
	return b, nil
}

// raise applies the limits of opts and fails if one is lower than recorded or a
// limit is used up.
func (d *delivery) raise(opts ResumeOptions) error {
	o := &d.opts
	switch {
	case opts.MaxRounds > MaxRoundsLimit:
		// Also here, as Limits takes options that nothing else has checked.
		return fmt.Errorf("MaxRounds %d is above %d", opts.MaxRounds, MaxRoundsLimit)
	case opts.MaxCalls != 0 && opts.MaxCalls < o.MaxCalls:
		return fmt.Errorf("MaxCalls %d is lower than the run's %d", opts.MaxCalls, o.MaxCalls)
	case opts.MaxRounds != 0 && opts.MaxRounds < o.MaxRounds:
		return fmt.Errorf("MaxRounds %d is lower than the run's %d", opts.MaxRounds, o.MaxRounds)
	case opts.Timeout != 0 && opts.Timeout < o.Timeout:
		return fmt.Errorf("Timeout %s is lower than the run's %s", opts.Timeout, o.Timeout)
	case opts.MaxUSD != 0 && o.MaxUSD != 0 && opts.MaxUSD < o.MaxUSD:
		return fmt.Errorf("MaxUSD %g is lower than the run's cap %g", opts.MaxUSD, o.MaxUSD)
	case opts.MaxUSD != 0 && o.MaxUSD == 0 && d.tally.Totals().OffPlan:
		return errors.New("MaxUSD cannot be given to a run with a call not known to be billed to a plan")
	}
	o.MaxCalls, o.Timeout, o.MaxUSD = max(o.MaxCalls, opts.MaxCalls), max(o.Timeout, opts.Timeout), max(o.MaxUSD, opts.MaxUSD)
	o.MaxRounds = max(o.MaxRounds, opts.MaxRounds)
	used := d.tally.Totals()
	switch {
	case used.Calls >= o.MaxCalls:
		return fmt.Errorf("%w: %d model calls were made; raise MaxCalls", errLimit, used.Calls)
	case d.prior >= o.Timeout:
		return fmt.Errorf("%w: the run has taken %s of %s; raise Timeout", errLimit, d.prior, o.Timeout)
	case o.MaxUSD > 0 && used.UnknownCost:
		return fmt.Errorf("%w: a metered call, perhaps one that was cut off, is of unknown cost, so the dollar cap cannot be kept", errLimit)
	case d.capBlocks():
		return fmt.Errorf("%w: metered calls cost $%.4f of a $%.4f cap; raise MaxUSD", errLimit, used.SpentUSD, o.MaxUSD)
	}
	return nil
}

// resumable fails for a final outcome.
func resumable(o Outcome) error {
	if o.Resumable() {
		return nil
	}
	return fmt.Errorf("the run is %s, which is final", o)
}

// Abandon marks a run that Resume would take as abandoned, for good. It deletes
// nothing: the report's Sessions say what was left. A process still working on
// the run stops at its next record.
func Abandon(j journal.Journal, runID string) (Report, error) {
	s, rec, err := loadState(j, runID)
	if err == nil {
		err = resumable(s.Outcome)
	}
	if err != nil {
		return Report{}, fmt.Errorf("abandon run %s: %w", runID, err)
	}
	s.Outcome, s.Reason, s.Step = OutcomeAbandoned, "abandoned; no worktree or branch was deleted", stepNone
	log := runLog{journal: j, id: runID, writer: random(16), created: rec.CreatedAt, revision: rec.Revision, last: rec.RevisionID}
	if err := log.append(s); err != nil {
		return Report{}, fmt.Errorf("abandon run %s: %w", runID, err)
	}
	return loaded(runID, s), nil
}

// Load reads a run and writes nothing. A run with no recorded outcome has an
// empty Outcome. Worktrees may hold uncommitted edits.
func Load(j journal.Journal, runID string) (Report, error) {
	s, _, err := loadState(j, runID)
	if err != nil {
		return Report{}, err
	}
	return loaded(runID, s), nil
}

// Runs lists the IDs of the runs recorded in j, whether or not Load can read
// them.
func Runs(j journal.Journal) ([]string, error) { return j.List(recordKind) }

// loaded is the report of a recorded state.
func loaded(runID string, s runState) Report {
	d := s.restore()
	d.describe()
	r := d.report
	r.RunID, r.Outcome, r.Reason = runID, s.Outcome, s.Reason
	if s.Outcome == "" {
		r.Reason = "the run has not finished, or its process died"
	}
	if s.Outcome == OutcomeApproved {
		r.Commit = r.Rounds[len(r.Rounds)-1].Commit
	}
	r.Override = s.Override
	r.MeteredUSD = d.tally.Totals().MeteredUSD()
	last := s.Sessions[len(s.Sessions)-1]
	r.Worktree = Worktree{Path: last.Path, Branch: last.Branch, Base: last.Start}
	for _, ses := range s.Sessions {
		r.Sessions = append(r.Sessions, ses.report())
	}
	return r
}

// report is s for a Report, with whether its worktree is there now.
func (s storedSession) report() Session {
	_, err := os.Lstat(s.Path)
	return Session{Path: s.Path, Branch: s.Branch, Start: s.Start, Exists: err == nil, token: s.Token}
}
