package delivery

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/rustyeddy/agency/internal/develop"
	"github.com/rustyeddy/agency/internal/repo"
	"github.com/rustyeddy/agency/internal/target"
	"github.com/rustyeddy/agency/workflows/sdlc"
)

// Paid asks for the paid fallback of a run.
type Paid struct {
	MaxUSD float64 // The dollar cap; zero means the one a resumed run has.
	KeyEnv string  // The name of the variable holding the OpenRouter key.
}

// RunOptions are those of a start and of a resume.
type RunOptions struct {
	MaxCalls    int           // Zero means the default, or as recorded.
	Timeout     time.Duration // As MaxCalls.
	MaxRounds   int           // As MaxCalls.
	CoderImage  string
	TokenEnv    string // The name of the variable holding a Claude token.
	WorktreeDir string // Empty means a new name in the state directory.
	Paid        *Paid  // Nil means no paid fallback.
	// Begun, if not nil, is called once, when all checks have passed and
	// just before the work starts.
	Begun func(Begun)
	// Progress is as in develop.DeliverOptions.
	Progress func(develop.Event)
}

// Begun is where a run that starts keeps its work.
type Begun struct {
	Worktree, Journal string
	MaxUSD            float64 // The cap of the paid fallback; zero without one.
}

// StartRequest is a start as the operator asks for it.
type StartRequest struct {
	Target     string // As target.Map.Parse takes it.
	PlanFile   string // Empty means the plan in a comment of the issue.
	CheckImage string // Empty means the map's container.
	HostChecks bool
	// HostChecksSet is whether HostChecks was given, false included. A run that
	// a start goes on with is refused if it recorded otherwise.
	HostChecksSet bool
	RunOptions
}

// Start is what would be started.
type Start struct {
	Target       target.Target
	Plan         develop.Plan
	BaseBranch   string
	Checks       [][]string
	ChecksFrom   string // The file that names the checks; empty with Recover.
	Format       [][]string
	CheckOptions develop.CheckOptions
	MaxCalls     int // The defaults filled in, as Timeout.
	Timeout      time.Duration
	MaxRounds    int
	MaxUSD       float64      // The cap of the paid fallback; zero without one.
	Comment      *PlanComment // Where the plan is; nil for a file.
	// Recover is set if starting goes on with an unfinished run of the plan
	// instead of making a new one. Checks, Format, CheckOptions and the limits
	// are then those that it will have; MaxUSD is its cap, which it keeps even
	// without the paid fallback.
	Recover *Recovery
}

// Recovery is an unfinished run that a start goes on with: one that was admitted
// and got no further than its worktree.
type Recovery struct {
	RunID, Branch, Worktree string
	Paid                    bool // Whether the paid fallback was asked for.
}

// PlanComment is the comment of the issue that holds the plan.
type PlanComment struct {
	URL, Author string
	Updated     time.Time
}

// NoPlanError is that of a start without a plan file, where no comment of the
// issue at URL holds a plan that counts.
type NoPlanError struct {
	URL string
}

func (e *NoPlanError) Error() string {
	return fmt.Sprintf("%s has no plan: no comment by an owner, member or collaborator of the repository has the first line %q", e.URL, develop.PlanHeading)
}

// HasRunError is that of a start whose plan, on the same base, already has
// runs in the journal and still has its branch.
type HasRunError struct {
	Runs []Run // At least one, in the journal's order.
}

func (e *HasRunError) Error() string {
	texts := make([]string, len(e.Runs))
	for i, r := range e.Runs {
		outcome := string(r.Report.Outcome)
		if outcome == "" {
			outcome = "not finished"
		}
		texts[i] = fmt.Sprintf("%s (%s)", r.ID, outcome)
	}
	return "the plan already has a run on this base: " + strings.Join(texts, ", ")
}

// ErrNoCap is that of a paid fallback without a dollar cap.
var ErrNoCap = errors.New("the paid fallback has no dollar cap")

// ErrNoKey is that of a paid fallback whose key variable gives nothing.
var ErrNoKey = errors.New("the variable named for the key is empty or not set")

// KeyError is that of a key that develop.CheckKey refused.
type KeyError struct {
	Err error
}

func (e *KeyError) Error() string { return fmt.Sprintf("paid fallback: %v", e.Err) }

func (e *KeyError) Unwrap() error { return e.Err }

// NoTrustError is that of checks on the host that were asked for, where the map
// does not trust them for the repository.
type NoTrustError struct {
	Repo string
}

func (e *NoTrustError) Error() string {
	return fmt.Sprintf("checks on the host were asked for, and the repository map does not trust them for %s", e.Repo)
}

// NoCheckPlaceError is that of a start where nothing says where the checks run.
type NoCheckPlaceError struct {
	Repo string
}

func (e *NoCheckPlaceError) Error() string {
	return fmt.Sprintf("nothing says where the checks of %s run", e.Repo)
}

// ApprovalError is that of an approval that develop.Verify refused. It is an
// ErrNotApproved.
type ApprovalError struct {
	Err error
}

func (e *ApprovalError) Error() string { return e.Err.Error() }

func (e *ApprovalError) Unwrap() error { return e.Err }

// Is reports whether target is ErrNotApproved.
func (e *ApprovalError) Is(target error) bool { return target == ErrNotApproved }

// PlanStart returns what a start would do. It only reads.
func (s Service) PlanStart(ctx context.Context, req StartRequest) (Start, error) {
	start, local, err := s.planStart(ctx, req)
	if err != nil {
		return start, err
	}
	if start.Recover == nil {
		if err := s.hasRun(ctx, local, start.Plan); err != nil {
			return Start{}, err
		}
	}
	return start, nil
}

// recoverable returns the run of plan, in the checkout local, that a start goes
// on with, or nil if there is none. It only reads. With more than one, the error
// is a *HasRunError. A journal that cannot be read gives none, as for hasRun.
func (s Service) recoverable(local *repo.Repo, plan develop.Plan) (*Run, error) {
	runs, err := s.Runs()
	if err != nil {
		return nil, nil
	}
	digest := plan.Digest()
	var found []Run
	for _, r := range runs {
		if r.Err != nil || r.Report.PlanDigest != digest {
			continue
		}
		dir, j, err := s.ExistingJournal()
		if err != nil {
			return nil, err
		}
		report, unstarted, err := develop.Unstarted(j, r.ID)
		if err != nil {
			return nil, err
		}
		if !unstarted {
			continue
		}
		saved, ok, err := sdlc.PeekAdmission(filepath.Join(dir, admitStore), admitName(report.Plan.Repo, r.ID))
		if err != nil {
			return nil, fmt.Errorf("read the saved admission of run %s: %w", r.ID, err)
		}
		if ok && saved.State != sdlc.AdmissionFailed && string(saved.Pins.Checkout) == local.Root {
			found = append(found, Run{ID: r.ID, Report: report})
		}
	}
	switch len(found) {
	case 0:
		return nil, nil
	case 1:
		return &found[0], nil
	}
	return nil, &HasRunError{Runs: found}
}

// recovery makes start that of going on with run, and refuses what of req does
// not agree with what the run recorded. It only reads.
func (s Service) recovery(start *Start, req StartRequest, trusted bool, run Run) error {
	r := run.Report
	first := r.Sessions[0]
	refuse := func(what string) error {
		return fmt.Errorf("the plan has the unfinished run %s, on branch %s in worktree %s, which a start goes on with: %s",
			run.ID, first.Branch, first.Path, what)
	}
	if req.WorktreeDir != "" {
		dir, err := filepath.Abs(req.WorktreeDir)
		if err != nil {
			return err
		}
		if dir != first.Path {
			return refuse("--worktree names another directory")
		}
	}
	switch {
	case req.CheckImage != "" && r.HostChecks:
		return refuse("its checks run on the host, not in the image of --check-image")
	case req.CheckImage != "" && req.CheckImage != r.CheckImage:
		return refuse(fmt.Sprintf("its checks run in image %q, not that of --check-image", r.CheckImage))
	case req.HostChecks && !r.HostChecks:
		return refuse(fmt.Sprintf("its checks run in image %q, not on the host as --host-checks asks", r.CheckImage))
	case req.HostChecksSet && !req.HostChecks && r.HostChecks:
		return refuse("its checks run on the host, not in an image as --host-checks=false asks")
	}
	if r.HostChecks && !trusted {
		return &NoTrustError{Repo: start.Target.GitHub}
	}
	// Only the request is checked here; the cap shown is the run's, below.
	if _, err := paidCap(req.Paid, r.MaxUSD); err != nil {
		return err
	}
	_, j, err := s.ExistingJournal()
	if err != nil {
		return err
	}
	opts := develop.ResumeOptions{MaxCalls: req.MaxCalls, MaxRounds: req.MaxRounds, Timeout: req.Timeout}
	if req.Paid != nil {
		opts.MaxUSD = req.Paid.MaxUSD
	}
	calls, maxRounds, timeout, usd, err := develop.Limits(j, run.ID, opts)
	if err != nil {
		return refuse(err.Error())
	}
	checks, format, err := develop.Commands(j, run.ID)
	if err != nil {
		return err
	}
	start.Checks, start.ChecksFrom, start.Format = checks, "", format
	start.CheckOptions = develop.CheckOptions{Host: r.HostChecks, Image: r.CheckImage}
	start.MaxCalls, start.MaxRounds, start.Timeout, start.MaxUSD = calls, maxRounds, timeout, usd
	start.Recover = &Recovery{RunID: run.ID, Branch: first.Branch, Worktree: first.Path, Paid: req.Paid != nil}
	return nil
}

// hasRun returns a *HasRunError if the checkout has the branch of plan and the
// journal has runs of it, and else nil. A journal that cannot be read gives nil
// too: this only gives a better message, and develop.Deliver still refuses the
// branch.
func (s Service) hasRun(ctx context.Context, local *repo.Repo, plan develop.Plan) error {
	if !local.HasBranch(ctx, plan.Branch()) {
		return nil
	}
	runs, err := s.Runs()
	if err != nil {
		return nil
	}
	digest := plan.Digest()
	var found []Run
	for _, r := range runs {
		if r.Err == nil && r.Report.PlanDigest == digest {
			found = append(found, r)
		}
	}
	if found == nil {
		return nil
	}
	return &HasRunError{Runs: found}
}

// ApplyStart plans the start again and, if digest is that of the plan, delivers
// it. An error before the delivery comes with an empty report.
func (s Service) ApplyStart(ctx context.Context, req StartRequest, digest, approver string) (develop.Report, error) {
	var none develop.Report
	start, local, err := s.planStart(ctx, req)
	if err != nil {
		return none, err
	}
	t, plan := start.Target, start.Plan

	// The digest as given, never the plan's own: that is what was reviewed.
	approval := develop.Approval{PlanDigest: digest, Approver: approver, ApprovedAt: time.Now().UTC()}
	if err := develop.Verify(plan, approval); err != nil {
		return none, &ApprovalError{Err: err}
	}
	dir, err := s.JournalPath()
	if err != nil {
		return none, err
	}
	if err := local.CheckJournal(dir); err != nil {
		return none, err
	}
	// Before anything is written.
	if start.Recover == nil {
		if err := s.hasRun(ctx, local, plan); err != nil {
			return none, err
		}
	}
	// Shared with other runs; it keeps a revision of the issue out.
	release, err := develop.LockTarget(ctx, local.Root, plan.Repo, plan.Issue, false)
	if err != nil {
		return none, err
	}
	defer release()
	var worktree string
	if start.Recover != nil {
		worktree = start.Recover.Worktree
	} else if worktree, err = newWorktreeDir(req.WorktreeDir, t.Shortcut, t.Number); err != nil {
		return none, err
	}
	j, dir, err := s.openJournal(dir)
	if err != nil {
		return none, err
	}
	coder, reviewer := s.agents(req.CoderImage, req.TokenEnv)
	var paidCoder develop.PaidCoder
	var paidReviewer develop.PaidReviewer
	if req.Paid != nil {
		paidCoder, paidReviewer = s.paidAgents(req.CoderImage, req.Paid.KeyEnv)
	}
	admit := func(ctx context.Context, a develop.Admission) error { return Admit(ctx, dir, a) }
	validate := func(ctx context.Context, v develop.Validation) (develop.ValidationState, error) {
		return Validate(ctx, dir, v)
	}
	if req.Begun != nil {
		limit := start.MaxUSD
		if req.Paid == nil {
			limit = 0 // A recovered run's cap, without the paid fallback.
		}
		req.Begun(Begun{Worktree: worktree, Journal: dir, MaxUSD: limit})
	}
	if start.Recover != nil {
		opts := develop.ResumeOptions{Journal: j, MaxCalls: req.MaxCalls, MaxRounds: req.MaxRounds, Timeout: req.Timeout,
			PaidCoder: paidCoder, PaidReviewer: paidReviewer, Admit: admit, Validate: validate, Rounds: roundRunner{dir},
			Progress: req.Progress}
		if req.Paid != nil {
			opts.MaxUSD = req.Paid.MaxUSD // Zero, if not given, keeps the recorded cap.
		}
		return develop.DeliverAdmitted(ctx, t.Checkout, start.Recover.RunID, coder, reviewer, opts)
	}
	return develop.Deliver(ctx, t.Checkout, plan, approval, coder, reviewer, develop.DeliverOptions{
		Dir: worktree, Checks: asChecks(start.Checks), Format: asChecks(start.Format), CheckOptions: start.CheckOptions, Journal: j,
		MaxCalls: req.MaxCalls, MaxRounds: req.MaxRounds, Timeout: req.Timeout, MaxUSD: start.MaxUSD,
		PaidCoder: paidCoder, PaidReviewer: paidReviewer, Admit: admit, Validate: validate, Rounds: roundRunner{dir},
		Progress: req.Progress,
	})
}

// Resume goes on with a run. An error before develop.Resume comes with an empty
// report.
func (s Service) Resume(ctx context.Context, runID string, opts RunOptions) (develop.Report, error) {
	var none develop.Report
	dir, ro, err := s.ExistingJournal()
	if err != nil {
		return none, err
	}
	run, err := develop.Load(ro, runID)
	if err != nil {
		return none, err
	}
	limit, err := paidCap(opts.Paid, run.MaxUSD)
	if err != nil {
		return none, err
	}
	m, err := target.LoadMap()
	if err != nil {
		return none, err
	}
	r, err := m.LookupGitHub(run.Plan.Repo)
	if err != nil {
		return none, err
	}
	rctx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	t, err := target.Resolve(rctx, target.Ref{Repo: r, Number: run.Plan.Issue, Kind: target.Issue})
	if err != nil {
		return none, err
	}
	if run.HostChecks && !r.TrustHostChecks {
		return none, fmt.Errorf("run %s runs its checks on the host, and the map no longer says trust_host_checks for %s", runID, r.GitHub)
	}
	local, err := repo.Open(rctx, t.Checkout)
	if err != nil {
		return none, err
	}
	if err := local.CheckJournal(dir); err != nil {
		return none, err
	}
	release, err := develop.LockTarget(ctx, local.Root, run.Plan.Repo, run.Plan.Issue, false)
	if err != nil {
		return none, err
	}
	defer release()
	worktree, err := newWorktreeDir(opts.WorktreeDir, r.Shortcut, t.Number)
	if err != nil {
		return none, err
	}
	j, dir, err := s.openJournal(dir)
	if err != nil {
		return none, err
	}
	coder, reviewer := s.agents(opts.CoderImage, opts.TokenEnv)
	resume := develop.ResumeOptions{Dir: worktree, Journal: j, MaxCalls: opts.MaxCalls, MaxRounds: opts.MaxRounds, Timeout: opts.Timeout,
		Validate: func(ctx context.Context, v develop.Validation) (develop.ValidationState, error) {
			return Validate(ctx, dir, v)
		}, Rounds: roundRunner{dir}, Progress: opts.Progress}
	if opts.Paid != nil {
		resume.MaxUSD = opts.Paid.MaxUSD // Zero, if not given, keeps the recorded cap.
		resume.PaidCoder, resume.PaidReviewer = s.paidAgents(opts.CoderImage, opts.Paid.KeyEnv)
	}
	if opts.Begun != nil {
		opts.Begun(Begun{Worktree: worktree, Journal: dir, MaxUSD: limit})
	}
	return develop.Resume(ctx, t.Checkout, runID, coder, reviewer, resume)
}

// planStart is PlanStart without hasRun, which also returns the opened checkout.
func (s Service) planStart(ctx context.Context, req StartRequest) (Start, *repo.Repo, error) {
	var none Start
	// Else the preview and its digest would be of a limit that is refused later.
	if req.MaxRounds < 0 || req.MaxRounds > develop.MaxRoundsLimit {
		return none, nil, fmt.Errorf("MaxRounds %d is not from 0 to %d", req.MaxRounds, develop.MaxRoundsLimit)
	}
	// A missing cap or place for the checks is not yet an error: a run that is
	// recovered has recorded its own.
	limit, capErr := paidCap(req.Paid, 0)
	if capErr != nil && !errors.Is(capErr, ErrNoCap) {
		return none, nil, capErr
	}
	m, err := target.LoadMap()
	if err != nil {
		return none, nil, err
	}
	ref, err := m.Parse(req.Target)
	if err != nil {
		return none, nil, err
	}
	options, placeErr := checkOptions(ref.Repo, req.CheckImage, req.HostChecks)
	var noPlace *NoCheckPlaceError
	if placeErr != nil && !errors.As(placeErr, &noPlace) {
		return none, nil, placeErr
	}
	var body string
	if req.PlanFile != "" {
		if body, err = develop.ReadPlan(req.PlanFile); err != nil {
			return none, nil, err
		}
	}

	rctx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	t, err := target.Resolve(rctx, ref)
	if err != nil {
		return none, nil, err
	}
	if t.Kind != target.Issue {
		return none, nil, fmt.Errorf("%s is a pull request: develop takes an open issue", t.URL)
	}
	local, err := repo.Open(rctx, t.Checkout)
	if err != nil {
		return none, nil, err
	}
	var comment *PlanComment
	if req.PlanFile == "" {
		if body, comment, err = commentPlan(rctx, local, t); err != nil {
			return none, nil, err
		}
	}
	branch, base, err := local.DefaultTip(rctx, t.GitHub)
	if err != nil {
		return none, nil, err
	}
	commands, source, err := local.ChecksAt(rctx, base, branch)
	if err != nil {
		return none, nil, err
	}
	formats, err := local.FormatAt(rctx, base, branch)
	if err != nil {
		return none, nil, err
	}
	plan := develop.Plan{Repo: t.GitHub, Issue: t.Number, Base: base, Body: body}
	calls, timeout := req.MaxCalls, req.Timeout
	if calls == 0 {
		calls = develop.DefaultMaxCalls
	}
	if timeout == 0 {
		timeout = develop.DefaultTimeout
	}
	maxRounds := req.MaxRounds
	if maxRounds == 0 {
		maxRounds = develop.DefaultMaxRounds
	}
	start := Start{Target: t, Plan: plan, BaseBranch: branch, Checks: commands, ChecksFrom: source, Format: formats,
		CheckOptions: options, MaxCalls: calls, MaxRounds: maxRounds, Timeout: timeout, MaxUSD: limit, Comment: comment}
	run, err := s.recoverable(local, plan)
	if err != nil {
		return none, nil, err
	}
	if run != nil {
		if err := s.recovery(&start, req, ref.Repo.TrustHostChecks, *run); err != nil {
			return none, nil, err
		}
	} else if capErr != nil {
		return none, nil, capErr
	} else if placeErr != nil {
		return none, nil, placeErr
	}
	return start, local, nil
}

// commentPlan is the plan of the newest comment on t that holds one and is by
// someone trusted with the repository. If that plan cannot be used, it is an
// error: an older one is never taken instead.
func commentPlan(ctx context.Context, local *repo.Repo, t target.Target) (string, *PlanComment, error) {
	comments, err := local.IssueComments(ctx, t.GitHub, t.Number)
	if err != nil {
		return "", nil, err
	}
	for _, c := range slices.Backward(comments) {
		if !c.Trusted() {
			continue
		}
		// Made here, not taken from the reply.
		url := fmt.Sprintf("%s#issuecomment-%d", t.URL, c.ID)
		plan, ok, err := develop.CommentPlan(url, c.Body)
		if !ok {
			continue
		}
		if err != nil {
			return "", nil, err
		}
		return plan, &PlanComment{URL: url, Author: c.User.Login, Updated: c.Updated}, nil
	}
	return "", nil, &NoPlanError{URL: t.URL}
}

// paidCap checks the paid fallback; recorded is the cap a resumed run already
// has. It returns the run's cap, or zero without the fallback, in which case no
// key is read.
func paidCap(p *Paid, recorded float64) (float64, error) {
	if p == nil {
		return 0, nil
	}
	limit := p.MaxUSD
	if limit == 0 {
		limit = recorded
	}
	if !(limit > 0) {
		return 0, ErrNoCap
	}
	// The name is not echoed: a key given in its place must not be printed.
	if p.KeyEnv == "" || os.Getenv(p.KeyEnv) == "" {
		return 0, ErrNoKey
	}
	if err := develop.CheckKey(os.Getenv(p.KeyEnv)); err != nil {
		return 0, &KeyError{Err: err}
	}
	return limit, nil
}

// newWorktreeDir is dir, or, if that is empty, a new name in the state
// directory, whose parent is made.
func newWorktreeDir(dir, shortcut string, issue int) (string, error) {
	if dir != "" {
		return filepath.Abs(dir)
	}
	parent, err := develop.StateDir("worktrees")
	if err != nil {
		return "", err
	}
	b := make([]byte, 4)
	_, _ = rand.Read(b) // It never fails.
	return filepath.Join(parent, fmt.Sprintf("%s-%d-%s", shortcut, issue, hex.EncodeToString(b))), nil
}

// checkOptions says where the checks of r run. Trust alone never selects the
// host.
func checkOptions(r target.Repo, image string, host bool) (develop.CheckOptions, error) {
	if host {
		if !r.TrustHostChecks {
			return develop.CheckOptions{}, &NoTrustError{Repo: r.GitHub}
		}
		return develop.CheckOptions{Host: true}, nil
	}
	if image == "" {
		image = r.Container
	}
	if image == "" {
		return develop.CheckOptions{}, &NoCheckPlaceError{Repo: r.GitHub}
	}
	return develop.CheckOptions{Image: image}, nil
}

// asChecks is the commands as develop runs them; nil if there are none.
func asChecks(commands [][]string) []develop.Check {
	var out []develop.Check
	for _, argv := range commands {
		out = append(out, develop.Check{Argv: argv})
	}
	return out
}
