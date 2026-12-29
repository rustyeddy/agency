package delivery

// Revisions of a published run: the reads of the feedback, the approval, and
// what the SDLC workflow asks its host to do.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/rustyeddy/agency/engine/durable"
	"github.com/rustyeddy/agency/github"
	"github.com/rustyeddy/agency/internal/develop"
	"github.com/rustyeddy/agency/internal/journal"
	"github.com/rustyeddy/agency/internal/repo"
	"github.com/rustyeddy/agency/internal/target"
	"github.com/rustyeddy/agency/workflows/sdlc"
)

// maxComments is the most comments one revision takes.
const maxComments = 20

// revisionStore is where revisions are kept, below the journal.
const revisionStore = "sdlc"

// ReviseRequest is a revision as the operator asks for it.
type ReviseRequest struct {
	RunID          string
	ReviewComments []int64 // Inline review comments.
	PRComments     []int64 // Top-level comments of the pull request.
	AmendmentFile  string  // Empty means none.
	CoderImage     string
	TokenEnv       string // As in RunOptions.
}

// Revision is what would be revised.
type Revision struct {
	// Request is what the approval saves; its Digest is what to approve.
	Request   sdlc.RevisionRequest
	PullURL   string
	Base      string // The plan's base.
	Plan      string // The plan's digest.
	Approver  string // Of the original plan.
	Amendment string // The new one; empty if none.
}

// Revised is what a revision came to.
type Revised struct {
	Status sdlc.RevisionStatus
	// Report is that of the coder's and reviewer's work, if there is one.
	Report *develop.Report
}

// PendingRevisionError is that of a run whose last revision awaits publishing.
type PendingRevisionError struct {
	RunID  string
	Number int
}

func (e *PendingRevisionError) Error() string {
	return fmt.Sprintf("revision %d of run %s is waiting to be published: publish it first", e.Number, e.RunID)
}

// revisionName is the ID of the n-th revision of the run, in the store and in
// the journal.
func revisionName(run develop.Report, n int) string {
	return "rev-" + hashed(strings.ToLower(run.Plan.Repo), run.RunID) + "-" + strconv.Itoa(n)
}

func hashed(fields ...string) string {
	h := sha256.New()
	for _, f := range fields {
		fmt.Fprintf(h, "%d:", len(f))
		io.WriteString(h, f)
	}
	return hex.EncodeToString(h.Sum(nil))[:32]
}

// revisions reads the saved revisions of the run of the journal in dir, the
// first one first. It writes nothing.
func revisions(dir string, run develop.Report) ([]sdlc.RevisionStatus, error) {
	var out []sdlc.RevisionStatus
	for n := 1; ; n++ {
		status, found, err := sdlc.PeekRevision(filepath.Join(dir, revisionStore), revisionName(run, n))
		if err != nil || !found {
			return out, err
		}
		out = append(out, status)
	}
}

// publishedHead is the head of the run's pull request as last published.
func publishedHead(run develop.Report, attempts []sdlc.RevisionStatus) string {
	head := run.Commit
	for _, a := range attempts {
		if a.State == sdlc.RevisionPublished && a.Result != nil {
			head = a.Result.Candidate
		}
	}
	return head
}

// unfinished reports whether a revision neither gave a commit nor was rejected.
func unfinished(s sdlc.RevisionStatus) bool {
	return s.State == sdlc.RevisionApproved || s.State == sdlc.RevisionRevising
}

// prReader reads pull requests of the checkout's GitHub.
func prReader(local *repo.Repo) (*github.Reader, error) { return github.NewReader(local.ReadGitHub) }

// samePull fails unless pr is still an open pull request of branch within the
// repository name.
func samePull(pr github.Pull, name, branch string) error {
	var why string
	switch {
	case pr.Merged:
		why = "it is merged"
	case pr.Head.State != github.StateOpen:
		why = "it is closed"
	case !strings.EqualFold(pr.HeadRepo, name) || !strings.EqualFold(pr.BaseRepo, name):
		why = "it is from a fork, or its head or base is not in " + name
	case pr.Branch != branch:
		why = fmt.Sprintf("its head is branch %q, not the run's %q", pr.Branch, branch)
	default:
		return nil
	}
	return fmt.Errorf("pull request %s cannot be revised: %s", pr.Head.URL, why)
}

// loadedRun is the journal and the run of a revision.
type loadedRun struct {
	dir      string
	journal  journal.Journal
	run      develop.Report
	attempts []sdlc.RevisionStatus
}

func (s Service) loadRevised(runID string) (loadedRun, error) {
	var none loadedRun
	dir, j, err := s.ExistingJournal()
	if err != nil {
		return none, err
	}
	run, err := develop.Load(j, runID)
	if err != nil {
		return none, err
	}
	if run.Outcome != develop.OutcomeApproved {
		return none, fmt.Errorf("run %s is not approved (outcome %q): only a published run can be revised", runID, run.Outcome)
	}
	attempts, err := revisions(dir, run)
	if err != nil {
		return none, err
	}
	return loadedRun{dir: dir, journal: j, run: run, attempts: attempts}, nil
}

// PlanRevise returns what a revision of the run would do. It only reads.
func (s Service) PlanRevise(ctx context.Context, req ReviseRequest) (Revision, error) {
	l, err := s.loadRevised(req.RunID)
	if err != nil {
		return Revision{}, err
	}
	plan, _, _, err := s.planRevise(ctx, req, l, len(l.attempts)+1)
	if err != nil && len(l.attempts) > 0 {
		if last := l.attempts[len(l.attempts)-1]; unfinished(last) && last.Started {
			err = fmt.Errorf("%w\nrevision %d was started and did not finish; its worktree %s is retained. To reconcile it from its record, approve its digest again: %s",
				err, last.Request.Number, last.Request.Worktree, last.Request.Digest)
		}
	}
	return plan, err
}

// planRevise plans the n-th revision of the run.
func (s Service) planRevise(ctx context.Context, req ReviseRequest, l loadedRun, n int) (Revision, target.Repo, *repo.Repo, error) {
	var none Revision
	fail := func(err error) (Revision, target.Repo, *repo.Repo, error) { return none, target.Repo{}, nil, err }
	count := len(req.ReviewComments) + len(req.PRComments)
	if count == 0 {
		return fail(errors.New("select at least one comment"))
	}
	if count > maxComments {
		return fail(fmt.Errorf("at most %d comments can be selected", maxComments))
	}
	inline, top := slices.Sorted(slices.Values(req.ReviewComments)), slices.Sorted(slices.Values(req.PRComments))
	for _, ids := range [][]int64{inline, top} {
		if len(ids) > 0 && ids[0] <= 0 {
			return fail(errors.New("a comment ID is a positive number"))
		}
		if len(slices.Compact(slices.Clone(ids))) != len(ids) {
			return fail(errors.New("a comment is selected twice"))
		}
	}
	amendment := ""
	if req.AmendmentFile != "" {
		var err error
		if amendment, err = develop.ReadPlan(req.AmendmentFile); err != nil {
			return fail(fmt.Errorf("amendment: %w", err))
		}
	}
	run, earlier := l.run, l.attempts[:min(n-1, len(l.attempts))]
	if len(earlier) > 0 {
		last := earlier[len(earlier)-1]
		if last.State == sdlc.RevisionReady || last.State == sdlc.RevisionPublishing {
			return fail(&PendingRevisionError{RunID: run.RunID, Number: last.Request.Number})
		}
	}
	head := publishedHead(run, earlier)
	branch, worktree := run.Worktree.Branch, run.Worktree.Path

	rctx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	r, local, err := runCheckout(rctx, run)
	if err != nil {
		return fail(err)
	}
	if run.HostChecks && !r.TrustHostChecks {
		return fail(fmt.Errorf("run %s runs its checks on the host, and the map no longer says trust_host_checks for %s", run.RunID, r.GitHub))
	}
	if err := local.CheckJournal(l.dir); err != nil {
		return fail(err)
	}
	others, err := develop.Runs(l.journal)
	if err != nil {
		return fail(err)
	}
	for _, id := range others {
		other, err := develop.Load(l.journal, id)
		if err == nil && id != run.RunID && other.Outcome == "" && other.Worktree.Path == worktree {
			return fail(fmt.Errorf("run %s, which has not finished, uses worktree %s", id, worktree))
		}
	}
	found, err := local.ReadPull(rctx, r.GitHub, branch)
	if err != nil {
		return fail(err)
	}
	if found == nil {
		return fail(&NoPullError{Branch: branch})
	}
	reader, err := prReader(local)
	if err != nil {
		return fail(err)
	}
	id := github.PullRequestID{Repo: run.Plan.Repo, Number: found.Number}
	if len(earlier) > 0 && earlier[0].Request.PR.Number != id.Number {
		return fail(fmt.Errorf("branch %s now has pull request #%d, not #%d which was revised before", branch, id.Number, earlier[0].Request.PR.Number))
	}
	pr, err := reader.PullRequest(rctx, id)
	if err != nil {
		return fail(err)
	}
	if err := samePull(pr, r.GitHub, branch); err != nil {
		return fail(err)
	}
	ref, err := local.BranchSHA(rctx, r.GitHub, branch)
	if err != nil {
		return fail(err)
	}
	if pr.Head.SHA != head || ref != head {
		return fail(fmt.Errorf("pull request %s cannot be revised: its branch is at %q and its head at %q, not at the last published %s",
			pr.Head.URL, ref, pr.Head.SHA, head))
	}
	if err := develop.CheckRevisionWorktree(rctx, local.Root, run.Plan.Repo, worktree, branch, head, run.Plan.Base); err != nil {
		return fail(err)
	}

	var comments []github.Comment
	for _, c := range inline {
		comment, err := reader.InlineComment(rctx, id, github.ReviewCommentID(c), head)
		if err != nil {
			return fail(err)
		}
		comments = append(comments, comment)
	}
	for _, c := range top {
		comment, err := reader.TopComment(rctx, id, github.IssueCommentID(c))
		if err != nil {
			return fail(err)
		}
		comments = append(comments, comment)
	}

	var amendments []string
	for _, a := range earlier {
		for _, text := range a.Request.Amendments {
			if !slices.Contains(amendments, text) {
				amendments = append(amendments, text)
			}
		}
	}
	if amendment != "" && !slices.Contains(amendments, amendment) {
		amendments = append(amendments, amendment)
	}
	var required [][]string
	for _, c := range run.Rounds[len(run.Rounds)-1].Checks {
		required = append(required, c.Argv)
	}
	request := sdlc.RevisionRequest{Number: n, RunID: run.RunID, PR: id, Parent: head, Branch: branch, Worktree: worktree,
		Comments: comments, Amendments: amendments, Required: required}
	// Everything the request holds, and the plan it is of.
	encoded, err := json.Marshal(struct {
		Request              sdlc.RevisionRequest
		Plan, URL, Amendment string
		Host                 bool
		Image                string
	}{request, run.PlanDigest, pr.Head.URL, amendment, run.HostChecks, run.CheckImage})
	if err != nil {
		return fail(err)
	}
	sum := sha256.Sum256(append([]byte("agency/develop/revise/v1\n"), encoded...))
	request.Digest = hex.EncodeToString(sum[:])

	_, j, err := s.ExistingJournal()
	if err != nil {
		return fail(err)
	}
	approver, err := develop.Approver(j, run.RunID)
	if err != nil {
		return fail(err)
	}
	return Revision{Request: request, PullURL: pr.Head.URL, Base: run.Plan.Base, Plan: run.PlanDigest,
		Approver: approver, Amendment: amendment}, r, local, nil
}

// lockRevisions opens the store of the journal in dir and takes the lock of the
// run's worktree, which every revision and its publishing holds.
func lockRevisions(dir, worktree string) (*durable.Store, func() error, error) {
	store, err := durable.OpenStore(filepath.Join(dir, revisionStore))
	if err != nil {
		return nil, nil, err
	}
	release, err := sdlc.LockRevisions(store, "lock-"+hashed(worktree))
	if errors.Is(err, durable.ErrLocked) {
		return nil, nil, fmt.Errorf("another revision or publish is using worktree %s", worktree)
	}
	if err != nil {
		return nil, nil, err
	}
	return store, release, nil
}

// ApplyRevise plans the revision again and, if digest is that of the plan, runs
// it. It pushes nothing. If digest is that of a revision that was approved and
// did not finish, that one is taken up: run if it was not started, and else only
// reconciled from what was recorded. The error is nil only if the revision is
// ready to publish.
func (s Service) ApplyRevise(ctx context.Context, req ReviseRequest, digest string) (Revised, error) {
	var none Revised
	l, err := s.loadRevised(req.RunID)
	if err != nil {
		return none, err
	}
	n, started := len(l.attempts)+1, false
	if n > 1 {
		if last := l.attempts[n-2]; unfinished(last) && digest == last.Request.Digest {
			n, started = n-1, last.Started
		}
	}
	// Read-only until the digests are compared.
	if !started {
		plan, _, _, err := s.planRevise(ctx, req, l, n)
		if err != nil {
			return none, err
		}
		if digest != plan.Request.Digest {
			return none, ErrNotApproved
		}
	}
	store, release, err := lockRevisions(l.dir, l.run.Worktree.Path)
	if err != nil {
		return none, err
	}
	defer release()
	// Again, now that no other can change it.
	if l, err = s.loadRevised(req.RunID); err != nil {
		return none, err
	}
	host := &revisionHost{service: s, run: l.run}
	var request sdlc.RevisionRequest
	if started {
		if len(l.attempts) < n {
			return none, ErrNotApproved
		}
		request = l.attempts[n-1].Request
	} else {
		plan, r, local, err := s.planRevise(ctx, req, l, n)
		if err != nil {
			return none, err
		}
		if digest != plan.Request.Digest || len(l.attempts) > n {
			return none, ErrNotApproved
		}
		request, host.local, host.name = plan.Request, local, r.GitHub
		host.coder, host.reviewer = s.agents(req.CoderImage, req.TokenEnv)
	}
	if request.Digest != digest {
		return none, ErrNotApproved
	}
	if host.journal, _, err = s.openJournal(l.dir); err != nil {
		return none, err
	}
	w, err := sdlc.OpenRevision(sdlc.RevisionConfig{Store: store, Instance: revisionName(l.run, n), Request: request, Host: host})
	if err != nil {
		return none, err
	}
	defer w.Close()
	runErr := w.Run(ctx)
	out := Revised{Status: w.Status(), Report: host.report}
	if out.Report == nil {
		if report, found, err := develop.LoadRevision(host.journal, revisionName(l.run, n)); err == nil && found {
			out.Report = &report
		}
	}
	kept := fmt.Sprintf("worktree %s on branch %s is retained", request.Worktree, request.Branch)
	switch {
	case errors.Is(runErr, durable.ErrAmbiguousOutcome) || out.Status.State == sdlc.RevisionRevising:
		return out, fmt.Errorf("revision %d did not finish and what it did is unknown; %s. Look at it; to start over, restore it to %s yourself and preview again: %w",
			n, kept, request.Parent, runErr)
	case runErr != nil:
		return out, fmt.Errorf("revision %d: %w (%s)", n, runErr, kept)
	case out.Status.State != sdlc.RevisionReady:
		return out, fmt.Errorf("revision %d cannot be published: %s (%s)", n, out.Status.Failure, kept)
	}
	return out, nil
}

// revisionHost does for the SDLC workflow what needs models, git and GitHub.
type revisionHost struct {
	service  Service
	run      develop.Report
	journal  journal.Journal
	local    *repo.Repo // Nil if the revision is only reconciled.
	name     string     // The repository as the map has it.
	coder    develop.Coder
	reviewer develop.Reviewer
	report   *develop.Report
}

var _ sdlc.RevisionHost = (*revisionHost)(nil)

// Revise implements sdlc.RevisionHost.
func (h *revisionHost) Revise(ctx context.Context, r sdlc.RevisionRequest) (sdlc.RevisionResult, error) {
	var none sdlc.RevisionResult
	if h.local == nil || h.coder == nil {
		return none, errors.New("this session can only reconcile the revision")
	}
	comments := make([]develop.RevisionComment, len(r.Comments))
	for i, c := range r.Comments {
		comments[i] = develop.RevisionComment{Kind: string(c.Kind), ID: c.ID, Author: c.Author, Path: c.Path, Line: c.Line, Body: c.Body}
	}
	report, err := develop.Revise(ctx, h.local.Root, develop.ReviseRequest{ID: revisionName(h.run, r.Number), RunID: r.RunID,
		Parent: r.Parent, Revision: develop.Revision{Amendments: r.Amendments, Comments: comments}}, h.coder, h.reviewer, h.journal)
	if cerr := ctx.Err(); cerr != nil {
		return none, cerr
	}
	if report.RunID == "" {
		if err == nil {
			err = errors.New("the revision did not begin")
		}
		return sdlc.RevisionResult{Outcome: "refused", Reason: err.Error()}, nil
	}
	h.report = &report
	return revisionResult(report), nil
}

// revisionResult is what a report says, of its last round.
func revisionResult(report develop.Report) sdlc.RevisionResult {
	out := sdlc.RevisionResult{Outcome: string(report.Outcome), Reason: report.Reason, Candidate: report.Commit}
	if n := len(report.Rounds); n > 0 {
		last := report.Rounds[n-1]
		if out.Candidate == "" {
			out.Candidate = last.Commit
		}
		for _, c := range last.Checks {
			out.Checks = append(out.Checks, sdlc.RevisionCheck{Argv: c.Argv, Commit: c.Commit, Passed: c.ExitCode == 0 && c.Err == ""})
		}
		out.Verdict = last.Verdict
	}
	return out
}

// Recorded implements sdlc.RevisionHost.
func (h *revisionHost) Recorded(_ context.Context, r sdlc.RevisionRequest) (sdlc.RevisionResult, bool, error) {
	report, found, err := develop.LoadRevision(h.journal, revisionName(h.run, r.Number))
	if err != nil || !found || report.Outcome == "" {
		return sdlc.RevisionResult{}, false, err
	}
	return revisionResult(report), true, nil
}

// Head implements sdlc.RevisionHost.
func (h *revisionHost) Head(ctx context.Context, r sdlc.RevisionRequest) (sdlc.RemoteHead, error) {
	var none sdlc.RemoteHead
	if h.local == nil {
		return none, errors.New("no checkout is open")
	}
	reader, err := prReader(h.local)
	if err != nil {
		return none, err
	}
	pr, err := reader.PullRequest(ctx, r.PR)
	if err != nil {
		return none, err
	}
	if err := samePull(pr, h.name, r.Branch); err != nil {
		return none, err
	}
	ref, err := h.local.BranchSHA(ctx, h.name, r.Branch)
	if err != nil {
		return none, err
	}
	return sdlc.RemoteHead{Branch: ref, PullRequest: pr.Head.SHA}, nil
}

// Push implements sdlc.RevisionHost.
func (h *revisionHost) Push(ctx context.Context, r sdlc.RevisionRequest, p sdlc.Publication) error {
	if h.local == nil {
		return errors.New("no checkout is open")
	}
	url := "https://github.com/" + h.name + ".git"
	if h.service.PushURL != nil {
		url = h.service.PushURL(h.name)
	}
	return h.local.PushFastForward(ctx, url, p.Old, p.New, r.Branch)
}
