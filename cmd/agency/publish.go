package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/rustyeddy/agency/internal/develop"
	"github.com/rustyeddy/agency/internal/publish"
	"github.com/rustyeddy/agency/internal/repo"
	"github.com/rustyeddy/agency/internal/target"
)

// publishTimeout bounds the writes of publish and the reads between them.
const publishTimeout = 3 * time.Minute

// pushURL is where the branch of the repository name is pushed. A variable for
// tests.
var pushURL = func(name string) string { return "https://github.com/" + name + ".git" }

func (f *developFlags) publishCommand(stdout, stderr io.Writer) *cobra.Command {
	c := &cobra.Command{
		Use:   "publish {RUN_ID | SHORTCUT NUMBER}",
		Short: "Preview an approved run and, once approved, publish it as a draft pull request",
		Long: "Without --approve, print what would be published for an approved run (the branch,\n" +
			"commits, files, title, body and a digest) and what GitHub already has, and then, in a\n" +
			"terminal, ask. A yes there, or --approve DIGEST, which shows no preview and asks nothing,\n" +
			"publishes exactly that: it pushes the run's commit to its own new branch and opens one\n" +
			"draft pull request. Without a yes or --approve, it only reads. No ref is updated, forced\n" +
			"or deleted, and nothing is approved or merged. See docs/develop.md.",
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := f.runID(cmd.Context(), args, stdout, stderr)
			if err != nil || id == "" {
				return err
			}
			return f.approveOrAsk(cmd.Context(), cmd.Flags().Changed("approve"), stdout, "Publish this?", func(approved bool) error {
				return f.publish(cmd.Context(), id, approved, stdout)
			})
		},
	}
	c.Flags().StringVar(&f.approve, "approve", "", "publish what the preview with this digest showed")
	return c
}

// publish previews the publication of a run or, if approved, publishes it.
// Everything up to the comparison of the digests is read-only.
func (f *developFlags) publish(ctx context.Context, runID string, approved bool, stdout io.Writer) error {
	_, j, err := f.existingJournal()
	if err != nil {
		return err
	}
	run, err := develop.Load(j, runID)
	if err != nil {
		return err
	}
	if run.Outcome != develop.OutcomeApproved {
		return fmt.Errorf("run %s is not approved (outcome %q): only an approved run can be published", runID, run.Outcome)
	}
	m, err := target.LoadMap()
	if err != nil {
		return err
	}
	r, err := m.LookupGitHub(run.Plan.Repo)
	if err != nil {
		return err
	}
	rctx, cancel := context.WithTimeout(ctx, resolveTimeout)
	defer cancel()
	t, err := target.Resolve(rctx, target.Ref{Repo: r, Number: run.Plan.Issue, Kind: target.Issue})
	if err != nil {
		return err
	}
	local, err := repo.Open(rctx, t.Checkout)
	if err != nil {
		return err
	}
	baseBranch, err := baseStill(rctx, local, t.GitHub, run.Plan.Base)
	if err != nil {
		return err
	}
	required, _, err := local.ChecksAt(rctx, run.Plan.Base, baseBranch)
	if err != nil {
		return err
	}
	if err := publish.Evidence(run, required); err != nil {
		return fmt.Errorf("run %s cannot be published: %w", runID, err)
	}
	branch := run.Worktree.Branch
	if err := local.BranchIs(rctx, branch, run.Commit); err != nil {
		return err
	}
	line, err := local.Commits(rctx, run.Plan.Base, run.Commit)
	if err != nil {
		return err
	}
	changed, err := local.ChangedFiles(rctx, run.Plan.Base, run.Commit)
	if err != nil {
		return err
	}
	commits := make([]publish.Commit, len(line))
	for i, c := range line {
		commits[i] = publish.Commit(c)
	}
	files := make([]publish.File, len(changed))
	for i, c := range changed {
		files[i] = publish.File(c)
	}
	if err := scanCommits(rctx, local, run.Plan.Base, line); err != nil {
		return fmt.Errorf("run %s cannot be published: %w", runID, err)
	}
	remote, err := readRemote(rctx, local, t.GitHub, branch, run.Commit)
	if err != nil {
		return err
	}
	proposal := publish.New(run, baseBranch, commits, files)
	if !approved {
		// Evidence has seen that the last round has an approving verdict.
		findings := run.Rounds[len(run.Rounds)-1].Verdict.Findings
		return printProposal(stdout, t, proposal, remote, findings, f.shown)
	}

	// The digest as given, never only the proposal's: that is what was reviewed.
	if f.approve != proposal.Digest() {
		return errors.New("what would be published is not what was approved: the digest given is not that of the proposal; look at the preview again, without --approve")
	}
	if pr := remote.pull; pr != nil {
		if err := usable(pr, proposal); err != nil {
			return err
		}
		if !remote.branch {
			return fmt.Errorf("pull request %s cannot be used: GitHub does not have its branch %s", pr.URL, proposal.Branch)
		}
	}

	// Without this, writing to a closed pipe on stdout would kill the process,
	// and what may be on GitHub would never be said: the write fails instead.
	pipe := make(chan os.Signal, 1)
	signal.Notify(pipe, syscall.SIGPIPE)
	defer signal.Stop(pipe)

	// A context of its own, so that the reads' time cannot cut a write short.
	wctx, wcancel := context.WithTimeout(ctx, publishTimeout)
	defer wcancel()
	now, err := baseStill(wctx, local, t.GitHub, proposal.Base)
	if err != nil {
		return err
	}
	if now != proposal.BaseBranch {
		return fmt.Errorf("the default branch is now %q, not %q: look at the preview again", now, proposal.BaseBranch)
	}
	pr, how, err := send(wctx, local, t.GitHub, proposal, remote)
	if err == nil {
		err = printPublished(stdout, proposal, pr, !remote.branch, how)
	}
	if err != nil {
		return fmt.Errorf("%w\nGitHub may now have branch %s, and perhaps a pull request for it. Nothing was removed. The same command can be run again: it goes on from what is there",
			err, proposal.Branch)
	}
	return nil
}

// baseStill returns the name of the default branch of the repository, and fails
// unless it is still at base.
func baseStill(ctx context.Context, local *repo.Repo, name, base string) (string, error) {
	branch, tip, err := defaultTip(ctx, local, name)
	// A moved default branch is said as such, whether or not it was fetched.
	var stale *originError
	if errors.As(err, &stale) && stale.githubTip != base {
		branch, tip, err = stale.branch, stale.githubTip, nil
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

// send pushes the proposal's branch, unless remote has it, and opens its draft
// pull request, unless remote has one. It returns the pull request as read back,
// and how it came by it.
func send(ctx context.Context, local *repo.Repo, name string, p publish.Proposal, remote onRemote) (*pullRequest, string, error) {
	if !remote.branch {
		if err := local.Push(ctx, pushURL(name), p.Commit, p.Branch); err != nil {
			return nil, "", err
		}
	}
	there, err := readBranch(ctx, local, name, p.Branch, p.Commit)
	if err != nil {
		return nil, "", err
	}
	if !there {
		return nil, "", fmt.Errorf("GitHub does not show branch %s at %s", p.Branch, p.Commit)
	}

	number, how := 0, pullOpened
	if remote.pull != nil {
		number, how = remote.pull.Number, pullReused
	} else {
		var made pullRequest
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
			found, findErr := readPull(ctx, local, name, p.Branch)
			switch {
			case findErr != nil:
				return nil, "", fmt.Errorf("open the pull request: %w; then look for it: %w", err, findErr)
			case found == nil:
				return nil, "", fmt.Errorf("open the pull request: %w", err)
			}
			number, how = found.Number, pullFound
		}
	}

	url := fmt.Sprintf("https://github.com/%s/pull/%d", name, number)
	var pr *pullRequest
	if err := readGitHub(ctx, local, fmt.Sprintf("repos/%s/pulls/%d", name, number), &pr); err != nil {
		return nil, "", fmt.Errorf("check pull request %s: %w", url, err)
	}
	if pr == nil || pr.Number != number || !isPullURL(pr.URL, name, number) {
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
func usable(pr *pullRequest, p publish.Proposal) error {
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
	case !pr.Head.in(p.Repo) || !pr.Base.in(p.Repo):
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

// pullRequest is one as GitHub has it.
type pullRequest struct {
	Number int      `json:"number"`
	State  string   `json:"state"`
	URL    string   `json:"html_url"`
	Title  string   `json:"title"`
	Body   string   `json:"body"`
	Draft  bool     `json:"draft"`
	Head   pullSide `json:"head"`
	Base   pullSide `json:"base"`
}

// pullSide is the head or the base of a pull request.
type pullSide struct {
	Ref  string `json:"ref"`
	SHA  string `json:"sha"`
	Repo *struct {
		FullName string `json:"full_name"`
	} `json:"repo"` // Null if it was deleted.
}

// in reports whether the side is in the repository name.
func (s pullSide) in(name string) bool {
	return s.Repo != nil && strings.EqualFold(s.Repo.FullName, name)
}

// onRemote is what GitHub already has of a run's branch.
type onRemote struct {
	branch bool         // It is there, at the run's commit.
	pull   *pullRequest // Nil if there is none.
}

// readRemote asks GitHub what it has of branch of the repository name, which
// should be at sha if anywhere. It only reads. An answer that cannot be used is
// an error, never "nothing there".
func readRemote(ctx context.Context, local *repo.Repo, name, branch, sha string) (onRemote, error) {
	var found onRemote
	var err error
	if found.branch, err = readBranch(ctx, local, name, branch, sha); err != nil {
		return found, err
	}
	found.pull, err = readPull(ctx, local, name, branch)
	return found, err
}

// readGitHub reads path of GitHub's API into v.
func readGitHub(ctx context.Context, local *repo.Repo, path string, v any) error {
	out, err := local.GitHub(ctx, "api", "--hostname", "github.com", path)
	if err == nil {
		err = json.Unmarshal([]byte(out), v)
	}
	if err != nil {
		return fmt.Errorf("read %s from GitHub: %w", path, err)
	}
	return nil
}

var errUnexpectedReply = errors.New("GitHub returned an unexpected reply about the branches and pull requests")

// readBranch reports whether GitHub has branch; one at another commit than sha
// is an error.
func readBranch(ctx context.Context, local *repo.Repo, name, branch, sha string) (bool, error) {
	var refs []*struct {
		Ref    string `json:"ref"`
		Object struct {
			SHA string `json:"sha"`
		} `json:"object"`
	}
	path := "repos/" + name + "/git/matching-refs/heads/" + branch
	if err := readGitHub(ctx, local, path, &refs); err != nil {
		return false, err
	}
	if refs == nil { // "null".
		return false, errUnexpectedReply
	}
	there := false
	for _, ref := range refs {
		if ref == nil || ref.Ref == "" || ref.Object.SHA == "" {
			return false, errUnexpectedReply
		}
		if !strings.HasPrefix(ref.Ref, "refs/heads/"+branch) {
			return false, errUnexpectedReply // Not what was asked for.
		}
		if ref.Ref != "refs/heads/"+branch {
			continue // It only starts with the name.
		}
		if ref.Object.SHA != sha {
			return false, fmt.Errorf("GitHub already has branch %s at %q, not at %s", branch, ref.Object.SHA, sha)
		}
		there = true
	}
	return there, nil
}

// readPull returns the pull request of branch, in any state, or nil if there is
// none.
func readPull(ctx context.Context, local *repo.Repo, name, branch string) (*pullRequest, error) {
	var pulls []*pullRequest
	owner, _, _ := strings.Cut(name, "/")
	if err := readGitHub(ctx, local, "repos/"+name+"/pulls?state=all&head="+owner+":"+branch, &pulls); err != nil {
		return nil, err
	}
	switch {
	case pulls == nil:
		return nil, errUnexpectedReply
	case len(pulls) > 1:
		return nil, fmt.Errorf("GitHub has more than one pull request for branch %s", branch)
	case len(pulls) == 0:
		return nil, nil
	}
	p := pulls[0]
	if p == nil || p.Number <= 0 || p.State == "" {
		return nil, errUnexpectedReply
	}
	if !isPullURL(p.URL, name, p.Number) {
		return nil, fmt.Errorf("GitHub's pull request for branch %s has the URL %q, not that of #%d in %s", branch, p.URL, p.Number, name)
	}
	return p, nil
}

// isPullURL reports whether url is that of pull request number of the repository
// name. GitHub has its own capitalization of the owner and the repository, so
// their case is ignored; that of the rest is not.
func isPullURL(url, name string, number int) bool {
	rest, hasHost := strings.CutPrefix(url, "https://github.com/")
	got, hasNumber := strings.CutSuffix(rest, fmt.Sprintf("/pull/%d", number))
	return hasHost && hasNumber && strings.EqualFold(got, name)
}

// printPublished says what publishing p did and left on GitHub.
func printPublished(w io.Writer, p publish.Proposal, pr *pullRequest, pushed bool, how string) error {
	branch, draft := "was already there", "not a draft"
	if pushed {
		branch = "pushed"
	}
	if pr.Draft {
		draft = "a draft"
	}
	_, err := fmt.Fprintf(w, "Repository:   %q\nBranch:       %s at %s (%s)\nPull request: #%d %q (%s; %s)\n\nNothing was approved or merged.\n",
		p.Repo, p.Branch, p.Commit, branch, pr.Number, pr.URL, how, draft)
	return err
}

// printProposal prints what would be published. What comes from a commit, a path
// or GitHub is quoted, and the body is prefixed line by line, so that nothing
// can pass for the text around it. The findings are those of the approving
// review, none of them blocking; they are no part of the proposal.
func printProposal(w io.Writer, t target.Target, p publish.Proposal, remote onRemote, findings []develop.Finding, shown *string) error {
	var b strings.Builder
	fmt.Fprintf(&b, "Repository: %q\nIssue:     #%d %q\n            %q\n", p.Repo, p.Issue, t.Title, t.URL)
	fmt.Fprintf(&b, "Base:       %q at %s\nBranch:     %s at %s\nCommits:\n", p.BaseBranch, p.Base, p.Branch, p.Commit)
	for _, c := range p.Commits {
		fmt.Fprintf(&b, "  %s %q\n", c.SHA, c.Subject)
	}
	b.WriteString("Files:\n")
	for _, f := range p.Files {
		fmt.Fprintf(&b, "  %s %q\n", f.Status, f.Path)
	}
	b.WriteString("On GitHub:\n")
	if remote.branch {
		b.WriteString("  branch:       already there, at this commit\n")
	} else {
		b.WriteString("  branch:       none\n")
	}
	if pr := remote.pull; pr != nil {
		fmt.Fprintf(&b, "  pull request: #%d %q %q\n", pr.Number, pr.State, pr.URL)
	} else {
		b.WriteString("  pull request: none\n")
	}
	fmt.Fprintf(&b, "Title:      %s\n\n----- body -----\n", p.Title)
	for _, line := range strings.Split(strings.TrimSuffix(p.Body, "\n"), "\n") {
		fmt.Fprintf(&b, "| %s\n", line)
	}
	b.WriteString("----- end of body -----\n\n")
	if len(findings) > 0 {
		b.WriteString("The last review left these non-blocking findings, shown here only:\n")
		for _, f := range findings {
			fmt.Fprintf(&b, "  %q line %d: %q\n", f.Path, f.Line, f.Problem)
		}
		b.WriteString("\n")
	}
	fmt.Fprintf(&b, "Digest: %s\n\n", p.Digest())
	endPreview(&b, shown, "Nothing was sent. To publish exactly this", p.Digest())
	_, err := io.WriteString(w, b.String())
	return err
}
