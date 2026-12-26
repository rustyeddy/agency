package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/rustyeddy/agency/internal/delivery"
	"github.com/rustyeddy/agency/internal/develop"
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
	if !approved {
		plan, err := f.service().PlanCleanup(ctx, runID)
		if err != nil {
			return cleanupError(runID, err)
		}
		return printCleanup(stdout, plan, f.shown)
	}
	// Without this, writing to a closed pipe on stdout would kill the process,
	// and what was removed would never be said.
	pipe := make(chan os.Signal, 1)
	signal.Notify(pipe, syscall.SIGPIPE)
	defer signal.Stop(pipe)
	plan, err := f.service().ApplyCleanup(ctx, runID, f.approve)
	if err != nil {
		return cleanupError(runID, err)
	}
	if plan.Empty() {
		return printCleanup(stdout, plan, f.shown)
	}
	if err := printRemoved(stdout, plan.Cleanup); err != nil {
		return fmt.Errorf("the removal was done, but it could not be printed: %w", err)
	}
	return nil
}

// cleanupError says, for the command, what an error of a cleanup of the run
// means. Errors that need nothing said of a flag or a command are unchanged.
func cleanupError(runID string, err error) error {
	var inside *delivery.JournalInsideError
	switch {
	case errors.Is(err, delivery.ErrNoOutcome):
		return fmt.Errorf("run %s has no outcome, so it may still be running; if its process is gone, give it up first with `agency develop abandon %s`", runID, runID)
	case errors.Is(err, delivery.ErrNotApproved):
		return errors.New("what would be removed is not what was approved: the digest given is not that of the preview; look at the preview again, without --approve")
	case errors.As(err, &inside):
		return fmt.Errorf("run %s cannot be cleaned up: the journal %q is inside worktree %q, which would be removed: move it out and give --journal", inside.RunID, inside.Journal, inside.Worktree)
	}
	return err
}

// printCleanup prints what would be removed.
func printCleanup(w io.Writer, c delivery.Cleanup, shown *string) error {
	var b strings.Builder
	fmt.Fprintf(&b, "Repository:   %q\nRun:          %s\nPull request: #%d %q, merged, head %s\n", c.Repo, c.RunID, c.Pull, c.PullURL, c.Head)
	writeCleanupItems(&b, c.Cleanup)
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
