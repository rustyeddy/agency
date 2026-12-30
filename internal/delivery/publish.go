package delivery

import (
	"context"
	"encoding/json"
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
	Findings []develop.Finding // Of the approving review; no part of the proposal.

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
	now, err := baseStill(wctx, local, t.GitHub, proposal.Base)
	if err != nil {
		return Published{}, err
	}
	if now != proposal.BaseBranch {
		return Published{}, fmt.Errorf("the default branch is now %q, not %q: look at the preview again", now, proposal.BaseBranch)
	}
	// Only the number that GitHub gave for the pull request it opened says which
	// one is the run's. One found instead may copy all of its text, so it is
	// never recorded.
	record := func(number int) error {
		if err := s.recordPublication(runID, proposal, number); err != nil {
			return fmt.Errorf("record the publication as pull request %d: %w", number, err)
		}
		return nil
	}
	pushed, err := s.publishTopic(wctx, local, t.GitHub, proposal)
	if err != nil {
		return Published{}, err
	}
	pr, how, err := s.openPull(wctx, local, t.GitHub, proposal, remote, record)
	if err != nil {
		return Published{}, &UnfinishedPublishError{Branch: proposal.Branch, Err: err}
	}
	return Published{Proposal: proposal, Pull: pr, Pushed: pushed, How: how}, nil
}

// recordPublication keeps which pull request the run was published as; the first
// record of a run stands.
func (s Service) recordPublication(runID string, p publish.Proposal, number int) error {
	dir, err := s.JournalPath()
	if err != nil {
		return err
	}
	j, _, err := s.openJournal(dir)
	if err != nil {
		return err
	}
	return appendOnce(j, publicationKind, runID, publicationRecord{Repo: p.Repo, Pull: number, Branch: p.Branch, Commit: p.Commit})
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
	baseBranch, err := baseStill(rctx, local, t.GitHub, run.Plan.Base)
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
	// Evidence has seen that the last round has an approving verdict.
	findings := run.Rounds[len(run.Rounds)-1].Verdict.Findings
	return Publication{Target: t, Proposal: proposal, Remote: remote, Findings: findings}, local, nil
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

// baseStill returns the name of the default branch of the repository, and fails
// unless it is still at base.
func baseStill(ctx context.Context, local *repo.Repo, name, base string) (string, error) {
	branch, tip, err := local.DefaultTip(ctx, name)
	// A moved default branch is said as such, whether or not it was fetched.
	var stale *repo.OriginError
	if errors.As(err, &stale) && stale.GitHubTip != base {
		branch, tip, err = stale.Branch, stale.GitHubTip, nil
	}
	if err != nil {
		return "", err
	}
	if tip != base {
		return "", fmt.Errorf("the default branch %q has moved from %s to %q: the change was checked and reviewed on an older base and must be developed again on the new one",
			branch, base, tip)
	}
	return branch, nil
}

// How send came by the pull request.
const (
	pullOpened = "opened"
	pullReused = "reused"
	// Another invocation may have made it.
	pullFound = "found after the request to open it failed"
)

// openPull opens the draft pull request of the proposal's branch, which GitHub
// must have, unless there is one. It returns the pull request as read back, and
// how it came by it. remote is what GitHub had before the branch was published.
// opened is given the number of a pull request that it opens, as soon as GitHub
// has answered with it.
func (s Service) openPull(ctx context.Context, local *repo.Repo, name string, p publish.Proposal, remote repo.OnRemote,
	opened func(number int) error) (*repo.PullRequest, string, error) {
	there, err := local.ReadBranch(ctx, name, p.Branch, p.Commit)
	if err == nil && !there {
		err = fmt.Errorf("GitHub does not show branch %s at %s", p.Branch, p.Commit)
	}
	if err != nil {
		return nil, "", unverifiedTopic(p.Branch, p.Commit, err)
	}

	// Looked at again: one may have been opened since remote was read.
	seen, err := local.ReadPull(ctx, name, p.Branch)
	if err != nil {
		return nil, "", err
	}
	if seen == nil {
		seen = remote.Pull
	}
	number, how := 0, pullOpened
	if seen != nil {
		number, how = seen.Number, pullReused
	} else {
		var made repo.PullRequest
		out, err := local.CreateDraft(ctx, name, p.BaseBranch, p.Branch, p.Title, p.Body)
		if err == nil {
			err = json.Unmarshal([]byte(out), &made)
		}
		if err == nil && made.Number <= 0 {
			err = errors.New("GitHub returned an unexpected reply")
		}
		number = made.Number
		if err != nil {
			// A failed answer can follow a successful write: look, never retry.
			found, findErr := local.ReadPull(ctx, name, p.Branch)
			switch {
			case findErr != nil:
				return nil, "", fmt.Errorf("open the pull request: %w; then look for it: %w", err, findErr)
			case found == nil:
				return nil, "", fmt.Errorf("open the pull request: %w", err)
			}
			number, how = found.Number, pullFound
		} else if err := opened(number); err != nil {
			// Before the reading back, which may fail.
			return nil, "", err
		}
	}

	url := fmt.Sprintf("https://github.com/%s/pull/%d", name, number)
	var pr *repo.PullRequest
	if err := local.ReadGitHub(ctx, fmt.Sprintf("repos/%s/pulls/%d", name, number), &pr); err != nil {
		return nil, "", fmt.Errorf("check pull request %s: %w", url, err)
	}
	if pr == nil || pr.Number != number || !repo.IsPullURL(pr.URL, name, number) {
		return nil, "", fmt.Errorf("check pull request %s: GitHub returned an unexpected reply", url)
	}
	if err := usable(pr, p); err != nil {
		return nil, "", err
	}
	switch {
	case how != pullReused && !pr.Draft:
		return nil, "", fmt.Errorf("pull request %s was %s, but is not a draft", url, how)
	case how != pullReused && pr.Title != p.Title:
		return nil, "", fmt.Errorf("pull request %s was %s, but its title is %q, not %q", url, how, pr.Title, p.Title)
	}
	return pr, how, nil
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
