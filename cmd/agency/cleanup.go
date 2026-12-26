package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/rustyeddy/agency/internal/develop"
	"github.com/rustyeddy/agency/internal/repo"
	"github.com/rustyeddy/agency/internal/target"
)

// maxShownIgnored is how many ignored paths of a worktree the preview lists.
const maxShownIgnored = 50

func (f *developFlags) cleanupCommand(stdout, stderr io.Writer) *cobra.Command {
	c := &cobra.Command{
		Use:   "cleanup {RUN_ID | SHORTCUT NUMBER}",
		Short: "Preview and, once approved, remove a merged run's local worktrees and branches",
		Long: "Without --approve, print which local worktrees and branches of a run would be removed,\n" +
			"the ignored files that would go with them, and a digest, and then, in a terminal, ask if\n" +
			"anything is left to remove. A yes there, or --approve DIGEST, which shows no preview and\n" +
			"asks nothing, removes exactly that. Without a yes or --approve, it changes nothing. The\n" +
			"run's pull request must be merged. Nothing is written to GitHub, nothing is fetched or\n" +
			"forced, and the journal stays. See docs/develop.md.",
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := f.runID(cmd.Context(), args, stdout, stderr)
			if err != nil || id == "" {
				return err
			}
			return f.approveOrAsk(cmd.Context(), cmd.Flags().Changed("approve"), stdout, "Remove these?", func(approved bool) error {
				return f.cleanup(cmd.Context(), id, approved, stdout)
			})
		},
	}
	c.Flags().StringVar(&f.approve, "approve", "", "remove what the preview with this digest showed")
	return c
}

// cleanup previews the cleanup of a run or, if approved, does it.
func (f *developFlags) cleanup(ctx context.Context, runID string, approved bool, stdout io.Writer) error {
	dir, j, err := f.existingJournal()
	if err != nil {
		return err
	}
	run, err := develop.Load(j, runID)
	if err != nil {
		return err
	}
	if run.Outcome == "" {
		return fmt.Errorf("run %s has no outcome, so it may still be running; if its process is gone, give it up first with `agency develop abandon %s`", runID, runID)
	}
	rctx, cancel := context.WithTimeout(ctx, resolveTimeout)
	defer cancel()
	r, local, err := runCheckout(rctx, run)
	if err != nil {
		return err
	}
	defaultBranch, pr, err := mergedPull(rctx, local, r.GitHub, run.Worktree.Branch)
	if err != nil {
		return err
	}
	plan, err := planCleanup(ctx, local.Root, dir, run, defaultBranch, pr.Head.SHA, pr.Number)
	if err != nil {
		return err
	}

	if plan.Empty() || !approved {
		return printCleanup(stdout, plan, pr.URL, f.shown)
	}
	// The digest as given, never only the plan's: that is what was reviewed.
	if f.approve != plan.Digest() {
		return errors.New("what would be removed is not what was approved: the digest given is not that of the preview; look at the preview again, without --approve")
	}
	// Without this, writing to a closed pipe on stdout would kill the process,
	// and what was removed would never be said.
	pipe := make(chan os.Signal, 1)
	signal.Notify(pipe, syscall.SIGPIPE)
	defer signal.Stop(pipe)
	if err := plan.Remove(ctx); err != nil {
		return err
	}
	if err := printRemoved(stdout, plan); err != nil {
		return fmt.Errorf("the removal was done, but it could not be printed: %w", err)
	}
	return nil
}

// runCheckout finds and opens the checkout of the run's repository, which must
// have that repository as its only origin. The run's issue is not read.
func runCheckout(ctx context.Context, run develop.Report) (target.Repo, *repo.Repo, error) {
	m, err := target.LoadMap()
	if err != nil {
		return target.Repo{}, nil, err
	}
	// Not target.Resolve: it refuses a closed issue, and merging closes it.
	r, err := m.LookupGitHub(run.Plan.Repo)
	if err != nil {
		return r, nil, err
	}
	local, err := repo.Open(ctx, r.Checkout)
	if err == nil {
		err = local.OnlyOrigin(ctx, "github.com/"+r.GitHub)
	}
	if err != nil {
		return r, nil, fmt.Errorf("checkout of %s: %w", r.Shortcut, err)
	}
	return r, local, nil
}

// planCleanup plans the cleanup of run, whose pull request number has the head
// commit head. It refuses one that would remove the journal in dir.
func planCleanup(ctx context.Context, checkout, dir string, run develop.Report, defaultBranch, head string, number int) (develop.Cleanup, error) {
	plan, err := develop.PlanCleanup(ctx, checkout, run, defaultBranch, head)
	if err != nil {
		return plan, fmt.Errorf("run %s cannot be cleaned up: %w", run.RunID, err)
	}
	plan.Pull = number
	if dir, err = filepath.EvalSymlinks(dir); err != nil {
		return plan, err
	}
	for _, i := range plan.Items {
		if i.Worktree != "" && develop.Under(i.Worktree, dir) {
			return plan, fmt.Errorf("run %s cannot be cleaned up: the journal %q is inside worktree %q, which would be removed: move it out and give --journal", run.RunID, dir, i.Worktree)
		}
	}
	return plan, nil
}

// readPullRecord reads the whole record of pull request number of the
// repository name; url is what an error names.
func readPullRecord(ctx context.Context, local *repo.Repo, name string, number int, url string) (*pullRecord, error) {
	var pr *pullRecord
	if err := readGitHub(ctx, local, fmt.Sprintf("repos/%s/pulls/%d", name, number), &pr); err != nil {
		return nil, err
	}
	if pr == nil || pr.Number != number || !isPullURL(pr.URL, name, number) {
		return nil, fmt.Errorf("check pull request %s: GitHub returned an unexpected reply", url)
	}
	return pr, nil
}

// pullRecord is a pull request as GitHub has it when asked for that one.
type pullRecord struct {
	pullRequest
	Merged    *bool `json:"merged"`
	Mergeable *bool `json:"mergeable"` // Null while GitHub is working it out.
}

// mergedPull returns the default branch of the repository name and the merged
// pull request of branch into it. Anything else is an error.
func mergedPull(ctx context.Context, local *repo.Repo, name, branch string) (string, *pullRequest, error) {
	// The name goes into a request.
	if !repo.ValidBranch(branch) {
		return "", nil, fmt.Errorf("invalid branch name %q", branch)
	}
	var meta struct {
		DefaultBranch string `json:"default_branch"`
	}
	if err := readGitHub(ctx, local, "repos/"+name, &meta); err != nil {
		return "", nil, err
	}
	if meta.DefaultBranch == "" {
		return "", nil, fmt.Errorf("GitHub did not name the default branch of %s", name)
	}
	found, err := readPull(ctx, local, name, branch)
	if err != nil {
		return "", nil, err
	}
	if found == nil {
		return "", nil, fmt.Errorf("GitHub has no pull request for branch %s: only a merged run is cleaned up", branch)
	}
	pr, err := readPullRecord(ctx, local, name, found.Number, found.URL)
	if err != nil {
		return "", nil, err
	}
	var why string
	switch {
	case pr.Merged == nil:
		why = "GitHub does not say whether it is merged"
	case !*pr.Merged:
		why = fmt.Sprintf("it is not merged (its state is %q)", pr.State)
	case pr.Base.Ref != meta.DefaultBranch:
		why = fmt.Sprintf("its base is %q, not the default branch %q", pr.Base.Ref, meta.DefaultBranch)
	case pr.Head.Ref != branch:
		why = fmt.Sprintf("its head is %q, not %q", pr.Head.Ref, branch)
	case !pr.Head.in(name) || !pr.Base.in(name):
		why = "its head or base is not in " + name
	case !fullCommit.MatchString(pr.Head.SHA):
		why = fmt.Sprintf("its head commit %q is not a full SHA", pr.Head.SHA)
	default:
		return meta.DefaultBranch, &pr.pullRequest, nil
	}
	return "", nil, fmt.Errorf("pull request %s: %s", pr.URL, why)
}

// printCleanup prints what would be removed.
func printCleanup(w io.Writer, c develop.Cleanup, url string, shown *string) error {
	var b strings.Builder
	fmt.Fprintf(&b, "Repository:   %q\nRun:          %s\nPull request: #%d %q, merged, head %s\n", c.Repo, c.RunID, c.Pull, url, c.Head)
	writeCleanupItems(&b, c)
	if c.Empty() {
		b.WriteString("\nNothing is left to remove.\n")
	} else {
		d := c.Digest()
		fmt.Fprintf(&b, "\nDigest: %s\n\n", d)
		endPreview(&b, shown, "Nothing was removed. To remove exactly this", d)
	}
	_, err := io.WriteString(w, b.String())
	return err
}

// writeCleanupItems lists what c would remove, and what is gone already.
func writeCleanupItems(b *strings.Builder, c develop.Cleanup) {
	var remove, gone strings.Builder
	for _, i := range c.Items {
		if i.Worktree == "" {
			fmt.Fprintf(&gone, "  worktree %q\n", i.Path)
		} else {
			fmt.Fprintf(&remove, "  worktree %q\n", i.Worktree)
			for _, name := range i.Ignored[:min(len(i.Ignored), maxShownIgnored)] {
				fmt.Fprintf(&remove, "    ignored, deleted with it: %q\n", name)
			}
			if more := len(i.Ignored) - maxShownIgnored; more > 0 {
				fmt.Fprintf(&remove, "    and %d more ignored paths\n", more)
			}
		}
		if i.Commit == "" {
			fmt.Fprintf(&gone, "  branch %s\n", i.Branch)
		} else {
			fmt.Fprintf(&remove, "  branch %s at %s\n", i.Branch, i.Commit)
		}
	}
	if remove.Len() > 0 {
		b.WriteString("To remove:\n" + remove.String())
	}
	if gone.Len() > 0 {
		b.WriteString("Gone already:\n" + gone.String())
	}
}

// printRemoved says what was removed.
func printRemoved(w io.Writer, c develop.Cleanup) error {
	var b strings.Builder
	writeRemoved(&b, c)
	b.WriteString("\nThe journal's record stays. Your own branch and GitHub were left alone.\n")
	_, err := io.WriteString(w, b.String())
	return err
}

// writeRemoved lists what the removal of c removed.
func writeRemoved(b *strings.Builder, c develop.Cleanup) {
	b.WriteString("Removed:\n")
	for _, i := range c.Items {
		if i.Worktree != "" {
			fmt.Fprintf(b, "  worktree %q\n", i.Worktree)
		}
		if i.Commit != "" {
			fmt.Fprintf(b, "  branch %s at %s\n", i.Branch, i.Commit)
		}
	}
}
