package delivery

// Revisions of a published run: the reads of the feedback, the approval, and
// what the SDLC workflow asks its host to do.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/gob"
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
	"github.com/rustyeddy/agency/internal/reviewverdict"
	"github.com/rustyeddy/agency/internal/target"
	"github.com/rustyeddy/agency/workflows/sdlc"
)

// maxComments is the most comments one revision takes.
const maxComments = 20

// revisionStore is where revisions are kept, below the journal.
const revisionStore = "sdlc"

// abandonedReason is the failure of a revision the operator gave up.
const abandonedReason = "abandoned by the operator; no worktree, branch or commit was deleted"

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

// reviewName is the instance of the review of the candidate of a revision.
func reviewName(revision, candidate string) string {
	return revision + "-" + candidate[:min(len(candidate), 16)]
}

func hashed(fields ...string) string {
	h := sha256.New()
	for _, f := range fields {
		fmt.Fprintf(h, "%d:", len(f))
		io.WriteString(h, f)
	}
	return hex.EncodeToString(h.Sum(nil))[:32]
}

// revisions reads the saved revisions of the run of the journal j in dir, the
// first one first. It writes nothing.
func revisions(dir string, j journal.Journal, run develop.Report) ([]sdlc.RevisionStatus, error) {
	var out []sdlc.RevisionStatus
	for n := 1; ; n++ {
		name := revisionName(run, n)
		status, found, err := sdlc.PeekRevision(filepath.Join(dir, revisionStore), name)
		if err != nil || !found {
			return out, err
		}
		_, err = j.Latest(abandonedKind, name)
		switch {
		case err == nil:
			status.State, status.Failure = sdlc.RevisionRejected, abandonedReason
			status.Unfinished, status.Started = false, false
		case !errors.Is(err, journal.ErrNotFound):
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

// onlyRecorded reports whether an unfinished revision may have had effects, so
// that it is only reconciled.
func onlyRecorded(s sdlc.RevisionStatus) bool {
	return s.State == sdlc.RevisionRevising && !(s.Unfinished && !s.Started)
}

// abandonRevision gives up the last revision of the run, if it is unfinished,
// and reports whether it was.
func abandonRevision(ctx context.Context, dir string, j journal.Journal, run develop.Report) (develop.Report, bool, error) {
	var none develop.Report
	attempts, err := revisions(dir, j, run)
	if err != nil || len(attempts) == 0 || !unfinished(attempts[len(attempts)-1]) {
		return none, false, err
	}
	release, err := lockRevised(ctx, run)
	if err != nil {
		return none, false, err
	}
	defer release()
	// Again, now that no other can change it.
	if attempts, err = revisions(dir, j, run); err != nil || !unfinished(attempts[len(attempts)-1]) {
		return none, false, err
	}
	name := revisionName(run, len(attempts))
	if err := appendOnce(j, abandonedKind, name, struct {
		Reason string `json:"reason"`
	}{abandonedReason}); err != nil {
		return none, false, err
	}
	report, found, err := develop.LoadRevision(j, name)
	if err != nil {
		return none, false, err
	}
	if !found {
		report = run
		report.RunID, report.Rounds, report.Calls, report.MeteredUSD, report.Commit = name, nil, nil, nil, ""
	}
	report.Outcome, report.Reason = develop.OutcomeAbandoned, abandonedReason
	return report, true, nil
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

// openBranch returns where GitHub has branch, and fails unless pr is still the
// same open pull request of it.
func openBranch(ctx context.Context, local *repo.Repo, pr github.Pull, name, branch string) (string, error) {
	if err := samePull(pr, name, branch); err != nil {
		return "", err
	}
	return local.BranchSHA(ctx, name, branch)
}

// readRemote reads the pull request id and then its branch, as openBranch does.
// The two may differ: the caller judges that.
func readRemote(ctx context.Context, local *repo.Repo, reader *github.Reader, id github.PullRequestID, name, branch string) (github.Pull, string, error) {
	pr, err := reader.PullRequest(ctx, id)
	if err != nil {
		return github.Pull{}, "", err
	}
	ref, err := openBranch(ctx, local, pr, name, branch)
	if err != nil {
		return github.Pull{}, "", err
	}
	return pr, ref, nil
}

// remoteAt fails unless the pull request id is still the same open one of branch
// and both it and the branch are at head. It returns its URL.
func remoteAt(ctx context.Context, local *repo.Repo, reader *github.Reader, id github.PullRequestID, name, branch, head string) (string, error) {
	pr, ref, err := readRemote(ctx, local, reader, id, name, branch)
	if err != nil {
		return "", err
	}
	if pr.Head.SHA != head || ref != head {
		return "", fmt.Errorf("pull request %s cannot be revised: its branch is at %q and its head at %q, not at the last published %s",
			pr.Head.URL, ref, pr.Head.SHA, head)
	}
	return pr.Head.URL, nil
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
	if run.Override != nil {
		return none, fmt.Errorf("run %s was approved by an operator override, which does not extend to revisions", runID)
	}
	attempts, err := revisions(dir, j, run)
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
	plan, _, _, err := s.planRevise(ctx, req, l, len(l.attempts)+1, false)
	return plan, err
}

// noActiveRun fails if another run of the issue of the run, or of its worktree,
// is recorded as unfinished, or may be and cannot be read.
func noActiveRun(j journal.Journal, run develop.Report) error {
	ids, err := develop.Runs(j)
	if err != nil {
		return err
	}
	ofIssue := fmt.Sprintf("develop-issue-%d-", run.Plan.Issue)
	for _, id := range ids {
		if id == run.RunID {
			continue
		}
		other, err := develop.Load(j, id)
		if err != nil {
			// The ID of a run names its issue.
			if strings.HasPrefix(id, ofIssue) || !strings.HasPrefix(id, "develop-issue-") {
				return fmt.Errorf("run %q cannot be read, so it cannot be told that it is not active: %w", id, err)
			}
			continue
		}
		sameIssue := other.Plan.Issue == run.Plan.Issue && strings.EqualFold(other.Plan.Repo, run.Plan.Repo)
		if other.Outcome == "" && (sameIssue || other.Worktree.Path == run.Worktree.Path) {
			return fmt.Errorf("run %s of the same issue or worktree has not finished: resume or abandon it first", id)
		}
	}
	return nil
}

// planRevise plans the n-th revision of the run. locked says that the caller
// holds the lock of the run's issue.
func (s Service) planRevise(ctx context.Context, req ReviseRequest, l loadedRun, n int, locked bool) (Revision, target.Repo, *repo.Repo, error) {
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
	rctx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	r, local, err := runCheckout(rctx, run)
	if err != nil {
		return fail(err)
	}
	// Before the revisions are judged: an active one is said to be that.
	if !locked {
		busy, err := develop.TargetBusy(rctx, local.Root, run.Plan.Repo, run.Plan.Issue)
		if err != nil {
			return fail(err)
		}
		if busy {
			return fail(fmt.Errorf("%w: issue %d of %s", develop.ErrTargetBusy, run.Plan.Issue, run.Plan.Repo))
		}
	}
	if len(earlier) > 0 {
		switch last := earlier[len(earlier)-1]; {
		case last.State == sdlc.RevisionReady || last.State == sdlc.RevisionPublishing:
			return fail(&PendingRevisionError{RunID: run.RunID, Number: last.Request.Number})
		case unfinished(last):
			return fail(fmt.Errorf("revision %d of run %s did not finish; its worktree %s is retained. Approve its digest again to take it up (%s), "+
				"or give it up with `agency develop abandon %s`", last.Request.Number, run.RunID, last.Request.Worktree, last.Request.Digest, run.RunID))
		}
	}
	head := publishedHead(run, earlier)
	branch, worktree := run.Worktree.Branch, run.Worktree.Path

	if run.HostChecks && !r.TrustHostChecks {
		return fail(fmt.Errorf("run %s runs its checks on the host, and the map no longer says trust_host_checks for %s", run.RunID, r.GitHub))
	}
	if err := local.CheckJournal(l.dir); err != nil {
		return fail(err)
	}
	if err := noActiveRun(l.journal, run); err != nil {
		return fail(err)
	}
	published, err := publicationOf(l.journal, run.RunID, run.Plan.Repo, branch)
	if err != nil {
		return fail(err)
	}
	reader, err := prReader(local)
	if err != nil {
		return fail(err)
	}
	id := github.PullRequestID{Repo: run.Plan.Repo, Number: published.Pull}
	url, err := remoteAt(rctx, local, reader, id, r.GitHub, branch, head)
	if err != nil {
		return fail(err)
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
	// Again: the feedback is bound to this head.
	if _, err := remoteAt(rctx, local, reader, id, r.GitHub, branch, head); err != nil {
		return fail(err)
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
	approval, err := develop.ApprovalOf(l.journal, run.RunID)
	if err != nil {
		return fail(err)
	}
	request := sdlc.RevisionRequest{Number: n, RunID: run.RunID, PR: id, PlanDigest: run.PlanDigest,
		Approver: approval.Approver, ApprovedAt: approval.ApprovedAt, Parent: head, Branch: branch, Worktree: worktree,
		Comments: comments, Amendments: amendments, Required: required}
	// Everything the request holds, and what else is shown.
	encoded, err := json.Marshal(struct {
		Request        sdlc.RevisionRequest
		URL, Amendment string
		Host           bool
		Image          string
	}{request, url, amendment, run.HostChecks, run.CheckImage})
	if err != nil {
		return fail(err)
	}
	sum := sha256.Sum256(append([]byte("agency/develop/revise/v1\n"), encoded...))
	request.Digest = hex.EncodeToString(sum[:])
	return Revision{Request: request, PullURL: url, Base: run.Plan.Base, Amendment: amendment}, r, local, nil
}

// lockRevised takes the lock of the run's issue for a revision or its publishing.
func lockRevised(ctx context.Context, run develop.Report) (func(), error) {
	rctx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	_, local, err := runCheckout(rctx, run)
	if err != nil {
		return nil, err
	}
	return develop.LockTarget(rctx, local.Root, run.Plan.Repo, run.Plan.Issue, true)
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
	n, recorded := len(l.attempts)+1, false
	if n > 1 {
		if last := l.attempts[n-2]; unfinished(last) && digest == last.Request.Digest {
			n, recorded = n-1, onlyRecorded(last)
		}
	}
	// Read-only until the digests are compared.
	if !recorded {
		plan, _, _, err := s.planRevise(ctx, req, l, n, false)
		if err != nil {
			return none, err
		}
		if digest != plan.Request.Digest {
			return none, ErrNotApproved
		}
	}
	release, err := lockRevised(ctx, l.run)
	if err != nil {
		return none, err
	}
	defer release()
	// Again, now that no other can change it.
	if l, err = s.loadRevised(req.RunID); err != nil {
		return none, err
	}
	host := &revisionHost{service: s, run: l.run, dir: filepath.Join(l.dir, revisionStore), rounds: roundRunner{l.dir}}
	var request sdlc.RevisionRequest
	if recorded {
		if len(l.attempts) != n || !unfinished(l.attempts[n-1]) {
			return none, ErrNotApproved
		}
		request = l.attempts[n-1].Request
		rctx, cancel := context.WithTimeout(ctx, readTimeout)
		defer cancel()
		r, local, err := runCheckout(rctx, l.run)
		if err != nil {
			return none, err
		}
		host.local, host.name = local, r.GitHub
	} else {
		plan, r, local, err := s.planRevise(ctx, req, l, n, true)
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
	if host.store, err = durable.OpenStore(host.dir); err != nil {
		return none, err
	}
	if host.journal, _, err = s.openJournal(l.dir); err != nil {
		return none, err
	}
	w, err := sdlc.OpenRevision(sdlc.RevisionConfig{Store: host.store, Instance: revisionName(l.run, n), Request: request, Host: host})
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
		return out, fmt.Errorf("revision %d did not finish and what it did is unknown; %s. Look at it; to start over, give it up with "+
			"`agency develop abandon %s`, restore it to %s yourself and preview again: %w", n, kept, request.RunID, request.Parent, runErr)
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
	dir      string // Of the store.
	store    *durable.Store
	journal  journal.Journal
	local    *repo.Repo
	name     string           // The repository as the map has it.
	coder    develop.Coder    // Nil unless the revision may be run.
	reviewer develop.Reviewer // As coder.
	rounds   roundRunner      // Of the revision's rounds, saved under its ID.
	report   *develop.Report
}

var _ sdlc.RevisionHost = (*revisionHost)(nil)

// Revise implements sdlc.RevisionHost.
func (h *revisionHost) Revise(ctx context.Context, r sdlc.RevisionRequest) (sdlc.RevisionResult, error) {
	var none sdlc.RevisionResult
	if h.coder == nil {
		return none, errors.New("this session can only reconcile the revision")
	}
	if r.PlanDigest != h.run.PlanDigest {
		return sdlc.RevisionResult{Outcome: "refused", Reason: "the run's plan is not the one the revision was approved with"}, nil
	}
	comments := make([]develop.RevisionComment, len(r.Comments))
	for i, c := range r.Comments {
		comments[i] = develop.RevisionComment{Kind: string(c.Kind), ID: c.ID, Author: c.Author, Path: c.Path, Line: c.Line, Body: c.Body}
	}
	name := revisionName(h.run, r.Number)
	reviewer := &durableReviewer{host: h, request: r, name: name, inner: h.reviewer}
	report, err := develop.Revise(ctx, h.local.Root, develop.ReviseRequest{ID: name, RunID: r.RunID,
		Parent: r.Parent, Revision: develop.Revision{Amendments: r.Amendments, Comments: comments}}, h.coder, reviewer, h.journal, h.rounds)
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
	result, err := h.result(ctx, r, report)
	if err != nil {
		result.Outcome, result.Reason = "unverified", err.Error()
	}
	return result, nil
}

// result is what a report says, of its last round, with the evidence that its
// commit descends from the parent, and the verdict of its durable review.
func (h *revisionHost) result(ctx context.Context, r sdlc.RevisionRequest, report develop.Report) (sdlc.RevisionResult, error) {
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
	if report.Outcome != develop.OutcomeApproved {
		return out, nil
	}
	out.Verdict = nil
	review, found, err := sdlc.PeekReview(h.dir, reviewName(revisionName(h.run, r.Number), out.Candidate))
	if err != nil {
		return out, fmt.Errorf("read the review of %s: %w", out.Candidate, err)
	}
	if found && review.State == sdlc.Reviewed && review.Candidate == out.Candidate {
		out.Verdict = review.Verdict
	}
	line, err := h.local.Commits(ctx, r.Parent, out.Candidate)
	if err != nil {
		return out, fmt.Errorf("see that %s descends from %s: %w", out.Candidate, r.Parent, err)
	}
	// Commits fails unless they are one line from the first to the second.
	prev := r.Parent
	for _, c := range line {
		out.Line = append(out.Line, sdlc.RevisionLink{SHA: c.SHA, Parent: prev})
		prev = c.SHA
	}
	return out, nil
}

// Recorded implements sdlc.RevisionHost.
func (h *revisionHost) Recorded(ctx context.Context, r sdlc.RevisionRequest) (sdlc.RevisionResult, bool, error) {
	report, found, err := develop.LoadRevision(h.journal, revisionName(h.run, r.Number))
	if err != nil || !found || report.Outcome == "" {
		return sdlc.RevisionResult{}, false, err
	}
	result, err := h.result(ctx, r, report)
	return result, err == nil, err
}

// pullHead reads the pull request of the revision for its review and its
// publishing: its head, closed if it is, and else only if the branch agrees.
type pullHead struct {
	host    *revisionHost
	request sdlc.RevisionRequest
}

var _ sdlc.Reader = pullHead{}

// Head implements sdlc.Reader.
func (p pullHead) Head(ctx context.Context, id github.PullRequestID) (github.Head, error) {
	var none github.Head
	reader, err := prReader(p.host.local)
	if err != nil {
		return none, err
	}
	pr, err := reader.PullRequest(ctx, id)
	if err != nil {
		return none, err
	}
	if pr.Head.State != github.StateOpen {
		return pr.Head, nil
	}
	ref, err := openBranch(ctx, p.host.local, pr, p.host.name, p.request.Branch)
	if err != nil {
		return none, err
	}
	if ref != pr.Head.SHA {
		return none, fmt.Errorf("the branch is at %q and the pull request at %q", ref, pr.Head.SHA)
	}
	return pr.Head, nil
}

// Evidence implements sdlc.Reader. A candidate is judged by the input pinned
// with it, so only the head is read.
func (p pullHead) Evidence(ctx context.Context, id github.PullRequestID) (github.Evidence, error) {
	head, err := p.Head(ctx, id)
	return github.Evidence{Head: head}, err
}

// durableReviewer has each commit of a revision reviewed by a durable SDLC
// review of its own, whose input is saved before the model is called.
type durableReviewer struct {
	host    *revisionHost
	request sdlc.RevisionRequest
	name    string // Of the revision.
	inner   develop.Reviewer
}

// pinnedReviewer calls the model on what the durable review pinned, and keeps
// what it answered for the run's accounting.
type pinnedReviewer struct {
	inner    develop.Reviewer
	called   bool
	result   develop.ReviewResult
	err      error
	unusable bool // The answer is no verdict about the candidate.
}

// Review implements sdlc.Reviewer.
func (p *pinnedReviewer) Review(ctx context.Context, in sdlc.Input) (sdlc.Verdict, error) {
	var input develop.ReviewInput
	if err := gob.NewDecoder(bytes.NewReader(in.Payload)).Decode(&input); err != nil {
		return sdlc.Verdict{}, fmt.Errorf("decode the pinned review input: %w", err)
	}
	if input.Commit != in.Candidate {
		return sdlc.Verdict{}, errors.New("the pinned review input is of another commit")
	}
	p.called = true
	p.result, p.err = p.inner.Review(ctx, input)
	if p.err != nil {
		return sdlc.Verdict{}, p.err
	}
	verdict, err := reviewverdict.Parse(p.result.Answer, in.Candidate)
	p.unusable = err != nil
	return verdict, err
}

// Review implements develop.Reviewer.
func (d *durableReviewer) Review(ctx context.Context, in develop.ReviewInput) (develop.ReviewResult, error) {
	var none develop.ReviewResult
	// gob, as it keeps bytes of a diff that are not UTF-8.
	var payload bytes.Buffer
	if err := gob.NewEncoder(&payload).Encode(in); err != nil {
		return none, fmt.Errorf("encode the review input: %w", err)
	}
	pinned := &pinnedReviewer{inner: d.inner}
	w, err := sdlc.Open(sdlc.Config{Store: d.host.store, Instance: reviewName(d.name, in.Commit), PR: d.request.PR,
		Reader: pullHead{host: d.host, request: d.request}, Reviewer: pinned})
	if err != nil {
		return none, err
	}
	defer w.Close()
	err = w.RequestCandidateReview(ctx, "candidate", d.request.Parent, in.Commit, payload.Bytes())
	for progressed := true; progressed && err == nil; {
		progressed, err = w.Step(ctx)
	}
	status := w.Status()
	switch {
	case err != nil:
		return pinned.result, errors.Join(pinned.err, fmt.Errorf("durable review: %w", err))
	case !pinned.called:
		return none, fmt.Errorf("the review did not run: the pull request moved or closed, or could not be read: %s", status.Failure)
	case status.State == sdlc.Reviewed:
		return pinned.result, nil
	case status.Failure == "":
		return pinned.result, errors.Join(errors.New("the pull request moved or closed during the review"), pinned.err)
	case pinned.err != nil:
		return pinned.result, pinned.err
	case pinned.unusable:
		return pinned.result, nil // The run says what is wrong with it.
	}
	return pinned.result, fmt.Errorf("durable review: %s", status.Failure)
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
	pr, ref, err := readRemote(ctx, h.local, reader, r.PR, h.name, r.Branch)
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
	return h.local.PushFastForward(ctx, url, p.Update.Old, p.Update.New, r.Branch)
}
