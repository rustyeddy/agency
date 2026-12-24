package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/spf13/cobra"

	"github.com/rustyeddy/agency/internal/develop"
	"github.com/rustyeddy/agency/internal/publish"
	"github.com/rustyeddy/agency/internal/repo"
	"github.com/rustyeddy/agency/internal/target"
)

func (f *developFlags) publishCommand(stdout io.Writer) *cobra.Command {
	return &cobra.Command{
		Use:   "publish RUN_ID",
		Short: "Preview the publication of an approved run (read-only; sends nothing)",
		Long: "Print what a later version would publish as a draft pull request for an approved run:\n" +
			"the branch, commits, files, title, body and a digest, and what GitHub already has.\n" +
			"It only reads. Nothing is sent, and this version cannot publish. See docs/develop.md.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return f.publish(cmd.Context(), args[0], stdout)
		},
	}
}

// publish previews the publication of a run. All of it is read-only.
func (f *developFlags) publish(ctx context.Context, runID string, stdout io.Writer) error {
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
	baseBranch, tip, err := defaultTip(rctx, local, t.GitHub)
	// A moved default branch is said as such, whether or not it was fetched.
	var stale *originError
	if errors.As(err, &stale) && stale.githubTip != run.Plan.Base {
		baseBranch, tip, err = stale.branch, stale.githubTip, nil
	}
	if err != nil {
		return err
	}
	if tip != run.Plan.Base {
		return fmt.Errorf("the default branch %q has moved from %s to %q: the change was checked and reviewed on an older base and must be developed again on the new one",
			baseBranch, run.Plan.Base, tip)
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
	return printProposal(stdout, t, publish.New(run, baseBranch, commits, files), remote)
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

// pullRequest is one that GitHub already has for the branch.
type pullRequest struct {
	Number int    `json:"number"`
	State  string `json:"state"`
	URL    string `json:"html_url"`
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
	read := func(path string, v any) error {
		out, err := local.GitHub(ctx, "api", "--hostname", "github.com", path)
		if err == nil {
			err = json.Unmarshal([]byte(out), v)
		}
		if err != nil {
			return fmt.Errorf("read %s from GitHub: %w", path, err)
		}
		return nil
	}

	var refs []*struct {
		Ref    string `json:"ref"`
		Object struct {
			SHA string `json:"sha"`
		} `json:"object"`
	}
	path := "repos/" + name + "/git/matching-refs/heads/" + branch
	if err := read(path, &refs); err != nil {
		return found, err
	}
	unusable := errors.New("GitHub returned an unexpected reply about the branches and pull requests")
	if refs == nil { // "null".
		return found, unusable
	}
	for _, ref := range refs {
		if ref == nil || ref.Ref == "" || ref.Object.SHA == "" {
			return found, unusable
		}
		if !strings.HasPrefix(ref.Ref, "refs/heads/"+branch) {
			return found, unusable // Not what was asked for.
		}
		if ref.Ref != "refs/heads/"+branch {
			continue // It only starts with the name.
		}
		if ref.Object.SHA != sha {
			return found, fmt.Errorf("GitHub already has branch %s at %q, not at %s", branch, ref.Object.SHA, sha)
		}
		found.branch = true
	}

	var pulls []*pullRequest
	owner, _, _ := strings.Cut(name, "/")
	if err := read("repos/"+name+"/pulls?state=all&head="+owner+":"+branch, &pulls); err != nil {
		return found, err
	}
	switch {
	case pulls == nil:
		return found, unusable
	case len(pulls) > 1:
		return found, fmt.Errorf("GitHub has more than one pull request for branch %s", branch)
	case len(pulls) == 0:
		return found, nil
	}
	p := pulls[0]
	if p == nil || p.Number <= 0 || p.State == "" {
		return found, unusable
	}
	if want := fmt.Sprintf("https://github.com/%s/pull/%d", name, p.Number); p.URL != want {
		return found, fmt.Errorf("GitHub's pull request for branch %s has the URL %q, not %q", branch, p.URL, want)
	}
	found.pull = p
	return found, nil
}

// printProposal prints what would be published. What comes from a commit, a path
// or GitHub is quoted, and the body is prefixed line by line, so that nothing
// can pass for the text around it.
func printProposal(w io.Writer, t target.Target, p publish.Proposal, remote onRemote) error {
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
	fmt.Fprintf(&b, "----- end of body -----\n\nDigest: %s\n\nNothing was sent. This version cannot publish.\n", p.Digest())
	_, err := io.WriteString(w, b.String())
	return err
}
