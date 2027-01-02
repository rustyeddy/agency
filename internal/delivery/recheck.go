package delivery

// The check of an approved commit together with a default branch that has moved
// from the run's base, and the record of it.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/rustyeddy/agency/internal/develop"
	"github.com/rustyeddy/agency/internal/journal"
	"github.com/rustyeddy/agency/internal/repo"
)

// recheckKind is the journal kind of rechecks, by RUN/COMMIT/TIP.
const recheckKind = "recheck"

// RecheckRecord is what the journal keeps of a recheck whose checks all passed.
type RecheckRecord struct {
	RunID      string                `json:"run_id"`
	Repo       string                `json:"repo"`
	Commit     string                `json:"commit"`
	Branch     string                `json:"branch"` // The default branch.
	Tip        string                `json:"tip"`    // Its commit.
	Tree       string                `json:"tree"`   // Of the two merged.
	Checks     []develop.CheckResult `json:"checks"`
	HostChecks bool                  `json:"host_checks"`
	CheckImage string                `json:"check_image"`
	FinishedAt time.Time             `json:"finished_at"`
}

// Recheck is what a recheck of a run came to.
type Recheck struct {
	RecheckRecord
	Base    string        // The run's base.
	Commits []repo.Commit // Of the default branch since Base, newest first.
	// Already says that the record is an earlier one, and that nothing was run.
	Already bool
}

// MovedError is that of a merge or recheck where the default branch has moved
// from the run's base, and no recheck of the commit with it can be used.
type MovedError struct {
	Branch, Base, Tip string
	// Why says what is wrong with the recorded recheck; empty if there is none.
	Why string
}

func (e *MovedError) Error() string {
	text := fmt.Sprintf("the default branch %q has moved from %s to %q", e.Branch, e.Base, e.Tip)
	if e.Why != "" {
		return text + ", and the recorded recheck cannot be used: " + e.Why
	}
	return text + ", and the commit has no recorded recheck with it"
}

// NotMovedError is that of a recheck where the default branch is still at the
// run's base.
type NotMovedError struct {
	Branch, Base string
}

func (e *NotMovedError) Error() string {
	return fmt.Sprintf("the default branch %q has not moved from the run's base %s, so there is nothing to recheck", e.Branch, e.Base)
}

// RecheckFailedError is that of a recheck in which a check failed.
type RecheckFailedError struct {
	Branch, Commit, Tip string
	Results             []develop.CheckResult // The failed one last.
	Err                 error
}

func (e *RecheckFailedError) Error() string {
	return fmt.Sprintf("the checks failed on commit %s merged with %q at %s: %v", e.Commit, e.Branch, e.Tip, e.Err)
}

func (e *RecheckFailedError) Unwrap() error { return e.Err }

func recheckID(runID, commit, tip string) string { return runID + "/" + commit + "/" + tip }

// recordedRecheck reads the recheck of the commit of run with tip, if there is
// one.
func recordedRecheck(j journal.Journal, run develop.Report, commit, tip string) (RecheckRecord, bool, error) {
	var r RecheckRecord
	rec, err := j.Latest(recheckKind, recheckID(run.RunID, commit, tip))
	if errors.Is(err, journal.ErrNotFound) {
		return r, false, nil
	}
	if err == nil {
		err = json.Unmarshal(rec.Payload, &r)
	}
	if err == nil && (r.RunID != run.RunID || !strings.EqualFold(r.Repo, run.Plan.Repo) || r.Commit != commit || r.Tip != tip) {
		err = errors.New("the record is not of this run, commit and tip")
	}
	if err != nil {
		return RecheckRecord{}, false, fmt.Errorf("read the recheck of run %s: %w", run.RunID, err)
	}
	return r, true, nil
}

// passedRecheck says why r does not show that the checks required passed on the
// default branch called branch, or is empty.
func passedRecheck(r RecheckRecord, branch string, required [][]string) string {
	if r.Branch != branch {
		return fmt.Sprintf("it is of default branch %q, not %q", r.Branch, branch)
	}
	if len(required) == 0 || len(r.Checks) != len(required) {
		return fmt.Sprintf("%d check(s) ran, but the tip names %d", len(r.Checks), len(required))
	}
	for i, c := range r.Checks {
		if !slices.Equal(c.Argv, required[i]) {
			return fmt.Sprintf("check %d ran %q, but the tip names %q", i+1, c.Argv, required[i])
		}
		if c.ExitCode != 0 || c.Err != "" {
			return fmt.Sprintf("check %q did not pass", c.Argv)
		}
	}
	return ""
}

// Recheck merges the commit that a merge of the run would take with the default
// branch as it is now, locally, runs the checks that the branch's tip names on
// the result, and records that they passed. It pushes nothing and calls no
// model. A recorded recheck of the two is returned without running anything.
// Without a passed check, nothing is recorded.
func (s Service) Recheck(ctx context.Context, runID string, progress func(develop.Event)) (Recheck, error) {
	var none Recheck
	dir, ro, err := s.ExistingJournal()
	if err != nil {
		return none, err
	}
	run, err := develop.Load(ro, runID)
	if err != nil {
		return none, err
	}
	if run.Outcome != develop.OutcomeApproved {
		return none, fmt.Errorf("run %s is not approved (outcome %q): only an approved run can be rechecked", runID, run.Outcome)
	}
	release, err := lockRevised(ctx, run)
	if err != nil {
		return none, err
	}
	defer release()
	l := loadedRun{dir: dir, journal: ro, run: run}
	if l.attempts, err = revisions(dir, ro, run); err != nil {
		return none, err
	}

	rctx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	r, local, err := runCheckout(rctx, run)
	if err != nil {
		return none, err
	}
	if run.HostChecks && !r.TrustHostChecks {
		return none, fmt.Errorf("run %s runs its checks on the host, and the map no longer says trust_host_checks for %s", runID, r.GitHub)
	}
	if err := local.CheckJournal(dir); err != nil {
		return none, err
	}
	c, err := candidateOf(l)
	if err != nil {
		return none, err
	}
	if !fullCommit.MatchString(c.commit) {
		return none, fmt.Errorf("the run's commit %q is not a full SHA", c.commit)
	}
	branch, tip, err := local.DefaultTip(rctx, r.GitHub)
	if err != nil {
		return none, err
	}
	base := run.Plan.Base
	if tip == base {
		return none, &NotMovedError{Branch: branch, Base: base}
	}
	commits, err := local.Since(rctx, base, tip)
	if err != nil {
		return none, fmt.Errorf("the default branch %q cannot be rechecked: %w", branch, err)
	}
	out := Recheck{Base: base, Commits: commits}
	record, found, err := recordedRecheck(ro, run, c.commit, tip)
	if err != nil {
		return none, err
	}
	checks, _, err := local.ChecksAt(rctx, tip, branch)
	if err != nil {
		return none, err
	}
	if found {
		// A record that merge would refuse is no success, and it is written once.
		if why := passedRecheck(record, branch, checks); why != "" {
			return none, &MovedError{Branch: branch, Base: base, Tip: tip, Why: why}
		}
		out.RecheckRecord, out.Already = record, true
		return out, nil
	}
	worktree, err := newWorktreeDir("", r.Shortcut, run.Plan.Issue)
	if err != nil {
		return none, err
	}
	tree, results, err := develop.RunTrial(ctx, develop.Trial{Checkout: local.Root, Tip: tip, Commit: c.commit, Dir: worktree},
		asChecks(checks), develop.CheckOptions{Host: run.HostChecks, Image: run.CheckImage}, progress)
	if err != nil {
		n := len(results)
		if ctx.Err() == nil && n > 0 && results[n-1].Err != "" && !errors.Is(err, develop.ErrCheckNotRun) {
			return none, &RecheckFailedError{Branch: branch, Commit: c.commit, Tip: tip, Results: results, Err: err}
		}
		return none, err
	}
	if err := ctx.Err(); err != nil {
		return none, err
	}
	out.RecheckRecord = RecheckRecord{RunID: run.RunID, Repo: run.Plan.Repo, Commit: c.commit, Branch: branch, Tip: tip,
		Tree: tree, Checks: results, HostChecks: run.HostChecks, CheckImage: run.CheckImage, FinishedAt: time.Now().UTC()}
	j, _, err := s.openJournal(dir)
	if err != nil {
		return none, err
	}
	if err := appendOnce(j, recheckKind, recheckID(run.RunID, c.commit, tip), out.RecheckRecord); err != nil {
		return none, fmt.Errorf("record the recheck of run %s: %w", run.RunID, err)
	}
	return out, nil
}
