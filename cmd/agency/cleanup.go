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

func (f *developFlags) cleanupCommand(stdout io.Writer) *cobra.Command {
	c := &cobra.Command{
		Use:   "cleanup RUN_ID",
		Short: "Preview or, with --approve, remove a merged run's local worktrees and branches",
		Long: "Without --approve, print which local worktrees and branches of a run would be removed,\n" +
			"the ignored files that would go with them, and a digest. It changes nothing.\n" +
			"With --approve DIGEST, remove exactly that. The run's pull request must be merged.\n" +
			"Nothing is written to GitHub, nothing is fetched or forced, and the journal stays.\n" +
			"See docs/develop.md.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return f.cleanup(cmd.Context(), args[0], cmd.Flags().Changed("approve"), stdout)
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
	m, err := target.LoadMap()
	if err != nil {
		return err
	}
	// Not target.Resolve: it refuses a closed issue, and merging closes it.
	r, err := m.LookupGitHub(run.Plan.Repo)
	if err != nil {
		return err
	}
	rctx, cancel := context.WithTimeout(ctx, resolveTimeout)
	defer cancel()
	local, err := repo.Open(rctx, r.Checkout)
	if err != nil {
		return fmt.Errorf("checkout of %s: %w", r.Shortcut, err)
	}
	if err := local.OnlyOrigin(rctx, "github.com/"+r.GitHub); err != nil {
		return fmt.Errorf("checkout of %s: %w", r.Shortcut, err)
	}
	defaultBranch, pr, err := mergedPull(rctx, local, r.GitHub, run.Worktree.Branch)
	if err != nil {
		return err
	}
	plan, err := develop.PlanCleanup(ctx, local.Root, run, defaultBranch, pr.Head.SHA)
	if err != nil {
		return fmt.Errorf("run %s cannot be cleaned up: %w", runID, err)
	}
	plan.Pull = pr.Number
	if dir, err = filepath.EvalSymlinks(dir); err != nil {
		return err
	}
	for _, i := range plan.Items {
		if i.Worktree != "" && develop.Under(i.Worktree, dir) {
			return fmt.Errorf("run %s cannot be cleaned up: the journal %q is inside worktree %q, which would be removed: move it out and give --journal", runID, dir, i.Worktree)
		}
	}

	if plan.Empty() || !approved {
		return printCleanup(stdout, plan, pr.URL)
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
	var pr *struct {
		pullRequest
		Merged *bool `json:"merged"`
	}
	if err := readGitHub(ctx, local, fmt.Sprintf("repos/%s/pulls/%d", name, found.Number), &pr); err != nil {
		return "", nil, err
	}
	if pr == nil || pr.Number != found.Number || !isPullURL(pr.URL, name, found.Number) {
		return "", nil, fmt.Errorf("check pull request %s: GitHub returned an unexpected reply", found.URL)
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
func printCleanup(w io.Writer, c develop.Cleanup, url string) error {
	var b, remove, gone strings.Builder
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
	fmt.Fprintf(&b, "Repository:   %q\nRun:          %s\nPull request: #%d %q, merged, head %s\n", c.Repo, c.RunID, c.Pull, url, c.Head)
	if remove.Len() > 0 {
		b.WriteString("To remove:\n" + remove.String())
	}
	if gone.Len() > 0 {
		b.WriteString("Gone already:\n" + gone.String())
	}
	if c.Empty() {
		b.WriteString("\nNothing is left to remove.\n")
	} else {
		d := c.Digest()
		fmt.Fprintf(&b, "\nDigest: %s\n\nNothing was removed. To remove exactly this, run the same command with:\n  --approve %s\n", d, d)
	}
	_, err := io.WriteString(w, b.String())
	return err
}

// printRemoved says what was removed.
func printRemoved(w io.Writer, c develop.Cleanup) error {
	var b strings.Builder
	b.WriteString("Removed:\n")
	for _, i := range c.Items {
		if i.Worktree != "" {
			fmt.Fprintf(&b, "  worktree %q\n", i.Worktree)
		}
		if i.Commit != "" {
			fmt.Fprintf(&b, "  branch %s at %s\n", i.Branch, i.Commit)
		}
	}
	b.WriteString("\nThe journal's record stays. Your own branch and GitHub were left alone.\n")
	_, err := io.WriteString(w, b.String())
	return err
}
