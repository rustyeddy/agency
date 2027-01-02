package delivery

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/rustyeddy/agency/internal/develop"
	"github.com/rustyeddy/agency/internal/publish"
	"github.com/rustyeddy/agency/internal/repo"
	"github.com/rustyeddy/agency/internal/target"
)

// publishTimeout bounds the writes of publish and the reads between them.
const publishTimeout = 3 * time.Minute

// Publication is what would be published of an approved run.
type Publication struct {
	Target   target.Target // The run's issue.
	Proposal publish.Proposal
	Remote   repo.OnRemote     // What GitHub has already.
	Findings []develop.Finding // Of the last review; no part of the proposal.
	// Override is set if the review blocked the commit and an operator waived that.
	Override *develop.Override
	// Moved is the tip of the default branch if it is no longer the run's base; a
	// recheck is then needed before the merge. It is no part of the proposal.
	Moved string

	// Update is set if the run has a revision: it is what would be published
	// then, and of the fields above only Findings and Proposal.Branch are set.
	Update  *publish.Update
	Applied bool // GitHub has the update's new commit already.
}

// Published is what ApplyPublish did.
type Published struct {
	Proposal publish.Proposal
	Pull     *repo.PullRequest // As read back.
	Pushed   bool              // False if GitHub had the branch already.
	How      string            // How the pull request was come by, in words.
	// Update is set if a revision was published: then Pull and How are not.
	Update *publish.Update
}

// UnfinishedPublishError is that of a publish that failed once its writes could
// have begun.
type UnfinishedPublishError struct {
	Branch string
	Err    error
}

func (e *UnfinishedPublishError) Error() string {
	return fmt.Sprintf("%v\nGitHub may now have branch %s, and perhaps a pull request for it", e.Err, e.Branch)
}

func (e *UnfinishedPublishError) Unwrap() error { return e.Err }

// PlanPublish returns what a publish of the run would do. It only reads.
func (s Service) PlanPublish(ctx context.Context, runID string) (Publication, error) {
	update, revised, err := s.revisedRun(runID)
	if err != nil {
		return Publication{}, err
	}
	if revised {
		planned, err := s.planUpdate(ctx, update)
		return planned.publication, err
	}
	plan, _, err := s.planPublish(ctx, runID)
	return plan, err
}

// revisedRun reads the run and whether it has revisions, which a publish is then
// of. A run without any is left to the first publication.
func (s Service) revisedRun(runID string) (loadedRun, bool, error) {
	dir, j, err := s.ExistingJournal()
	if err != nil {
		return loadedRun{}, false, err
	}
	run, err := develop.Load(j, runID)
	if err != nil {
		return loadedRun{}, false, err
	}
	attempts, err := revisions(dir, j, run)
	if err != nil {
		return loadedRun{}, false, err
	}
	return loadedRun{dir: dir, journal: j, run: run, attempts: attempts}, len(attempts) > 0, nil
}

// ApplyPublish plans the publish again and, if digest is that of the proposal,
// publishes it. Everything up to the comparison of the digests is read-only. An
// error from the writes on is an *UnfinishedPublishError.
func (s Service) ApplyPublish(ctx context.Context, runID, digest string) (Published, error) {
	update, revised, err := s.revisedRun(runID)
	if err != nil {
		return Published{}, err
	}
	if revised {
		planned, err := s.planUpdate(ctx, update)
		if err != nil {
			return Published{}, err
		}
		return s.applyUpdate(ctx, planned, digest)
	}
	plan, local, err := s.planPublish(ctx, runID)
	if err != nil {
		return Published{}, err
	}
	t, proposal, remote := plan.Target, plan.Proposal, plan.Remote

	// The digest as given, never only the proposal's: that is what was reviewed.
	if digest != proposal.Digest() {
		return Published{}, ErrNotApproved
	}
	if pr := remote.Pull; pr != nil {
		if err := usable(pr, proposal); err != nil {
			return Published{}, err
		}
		if !remote.Branch {
			return Published{}, fmt.Errorf("pull request %s cannot be used: GitHub does not have its branch %s", pr.URL, proposal.Branch)
		}
	}

	// A context of its own, so that the reads' time cannot cut a write short.
	wctx, wcancel := context.WithTimeout(ctx, publishTimeout)
	defer wcancel()
	if err := sameDefault(wctx, local, t.GitHub, proposal.BaseBranch); err != nil {
		return Published{}, err
	}
	pushed, err := s.publishTopic(wctx, local, t.GitHub, proposal)
	if err != nil {
		return Published{}, err
	}
	pr, how, err := s.publishPull(wctx, local, t.GitHub, proposal, remote)
	if err != nil {
		return Published{}, &UnfinishedPublishError{Branch: proposal.Branch, Err: err}
	}
	return Published{Proposal: proposal, Pull: pr, Pushed: pushed, How: how}, nil
}

// planPublish is PlanPublish, which also returns the opened checkout.
func (s Service) planPublish(ctx context.Context, runID string) (Publication, *repo.Repo, error) {
	var none Publication
	_, j, err := s.ExistingJournal()
	if err != nil {
		return none, nil, err
	}
	run, err := develop.Load(j, runID)
	if err != nil {
		return none, nil, err
	}
	if run.Outcome != develop.OutcomeApproved {
		return none, nil, fmt.Errorf("run %s is not approved (outcome %q): only an approved run can be published", runID, run.Outcome)
	}
	m, err := target.LoadMap()
	if err != nil {
		return none, nil, err
	}
	r, err := m.LookupGitHub(run.Plan.Repo)
	if err != nil {
		return none, nil, err
	}
	rctx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	t, err := target.Resolve(rctx, target.Ref{Repo: r, Number: run.Plan.Issue, Kind: target.Issue})
	if err != nil {
		return none, nil, err
	}
	local, err := repo.Open(rctx, t.Checkout)
	if err != nil {
		return none, nil, err
	}
	baseBranch, tip, err := defaultNow(rctx, local, t.GitHub)
	if err != nil {
		return none, nil, err
	}
	branch := run.Worktree.Branch
	commits, files, err := publicationEvidence(rctx, local, run, publicationRange{
		subject: "run " + runID, planBase: run.Plan.Base, baseBranch: baseBranch,
		from: run.Plan.Base, to: run.Commit, branch: branch,
	})
	if err != nil {
		return none, nil, err
	}
	remote, err := local.ReadRemote(rctx, t.GitHub, branch, run.Commit)
	if err != nil {
		return none, nil, err
	}
	proposal := publish.New(run, baseBranch, commits, files)
	// Evidence has seen that the last round has a verdict that can be published.
	findings := run.Rounds[len(run.Rounds)-1].Verdict.Findings
	out := Publication{Target: t, Proposal: proposal, Remote: remote, Findings: findings, Override: run.Override}
	if tip != run.Plan.Base {
		out.Moved = tip
	}
	return out, local, nil
}

// publicationRange is what one publication would publish.
type publicationRange struct {
	subject    string // Of a refusal.
	planBase   string // The original plan's, whose checks are required.
	baseBranch string
	from, to   string // The commits after from, to to.
	branch     string // The local branch that must be at to; empty if it need not.
}

// publicationEvidence fails unless report passed the required checks and its
// review, and the commits of r pass the scan. It returns those commits and the
// files they change.
func publicationEvidence(ctx context.Context, local *repo.Repo, report develop.Report, r publicationRange) ([]publish.Commit, []publish.File, error) {
	required, _, err := local.ChecksAt(ctx, r.planBase, r.baseBranch)
	if err != nil {
		return nil, nil, err
	}
	if err := publish.Evidence(report, required); err != nil {
		return nil, nil, fmt.Errorf("%s cannot be published: %w", r.subject, err)
	}
	if r.branch != "" {
		if err := local.BranchIs(ctx, r.branch, r.to); err != nil {
			return nil, nil, err
		}
	}
	// It fails unless to descends from from in one line.
	line, err := local.Commits(ctx, r.from, r.to)
	if err != nil {
		return nil, nil, err
	}
	changed, err := local.ChangedFiles(ctx, r.from, r.to)
	if err != nil {
		return nil, nil, err
	}
	if err := scanCommits(ctx, local, r.from, line); err != nil {
		return nil, nil, fmt.Errorf("%s cannot be published: %w", r.subject, err)
	}
	commits := make([]publish.Commit, len(line))
	for i, c := range line {
		commits[i] = publish.Commit(c)
	}
	files := make([]publish.File, len(changed))
	for i, c := range changed {
		files[i] = publish.File(c)
	}
	return commits, files, nil
}

// defaultNow returns the name of the default branch of the repository and its
// commit, as GitHub has them now, whether or not they were fetched. A
// publication merges nothing, so the branch may have moved from the run's base.
func defaultNow(ctx context.Context, local *repo.Repo, name string) (branch, tip string, err error) {
	branch, tip, err = local.DefaultTip(ctx, name)
	var stale *repo.OriginError
	if errors.As(err, &stale) {
		return stale.Branch, stale.GitHubTip, nil
	}
	return branch, tip, err
}

// sameDefault fails unless the default branch still has the name branch.
func sameDefault(ctx context.Context, local *repo.Repo, name, branch string) error {
	now, _, err := defaultNow(ctx, local, name)
	if err != nil {
		return err
	}
	if now != branch {
		return fmt.Errorf("the default branch is now %q, not %q: look at the preview again", now, branch)
	}
	return nil
}

// usable fails, naming the pull request's URL, unless pr can stand for the
// proposal p.
func usable(pr *repo.PullRequest, p publish.Proposal) error {
	first, _, _ := strings.Cut(pr.Body, "\n")
	issueLine := fmt.Sprintf("Closes #%d", p.Issue)
	var why string
	switch {
	case pr.State != "open":
		why = fmt.Sprintf("its state is %q, not open", pr.State)
	case pr.Base.Ref != p.BaseBranch:
		why = fmt.Sprintf("its base is %q, not %q", pr.Base.Ref, p.BaseBranch)
	case pr.Head.Ref != p.Branch:
		why = fmt.Sprintf("its head is %q, not %q", pr.Head.Ref, p.Branch)
	case pr.Head.SHA != p.Commit:
		why = fmt.Sprintf("its head is at %q, not at %s", pr.Head.SHA, p.Commit)
	case !pr.Head.In(p.Repo) || !pr.Base.In(p.Repo):
		why = "its head or base is not in " + p.Repo
	case strings.TrimSuffix(first, "\r") != issueLine:
		why = fmt.Sprintf("the first line of its body is not %q", issueLine)
	default:
		return nil
	}
	return fmt.Errorf("pull request %s cannot be used: %s", pr.URL, why)
}

// maxShownProblems is how many problems of a scan the error lists.
const maxShownProblems = 10

// scanCommits searches what a push would send: each commit of line, oldest
// first, against the one before it, the first against base. It fails if there is
// a problem, or if a commit cannot be read.
func scanCommits(ctx context.Context, local *repo.Repo, base string, line []repo.Commit) error {
	scanned := make([]publish.Scanned, len(line))
	parent := base
	for i, c := range line {
		changes, err := local.Changes(ctx, parent, c.SHA)
		if err != nil {
			return fmt.Errorf("scan the commits: %w", err)
		}
		message, err := local.Message(ctx, c.SHA)
		if err != nil {
			return fmt.Errorf("scan the commits: %w", err)
		}
		scanned[i] = publish.Scanned{SHA: c.SHA, Message: message}
		for _, ch := range changes {
			out := publish.Change{Status: ch.Status, Mode: ch.Mode, Path: ch.Path, Size: ch.Size, Binary: ch.Binary}
			for _, l := range ch.Lines {
				out.Lines = append(out.Lines, publish.Line(l))
			}
			scanned[i].Changes = append(scanned[i].Changes, out)
		}
		parent = c.SHA
	}
	problems := publish.Scan(scanned)
	if len(problems) == 0 {
		return nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "the scan of its commits found %d problem(s)", len(problems))
	if len(problems) > maxShownProblems {
		fmt.Fprintf(&b, ", the first %d of them", maxShownProblems)
	}
	b.WriteString(":")
	for _, p := range problems[:min(len(problems), maxShownProblems)] {
		fmt.Fprintf(&b, "\n  %.12s %q line %d: %s", p.Commit, p.Path, p.Line, p.What)
	}
	return errors.New(b.String())
}
