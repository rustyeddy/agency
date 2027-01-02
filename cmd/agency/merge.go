package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/rustyeddy/agency/internal/delivery"
)

func (f *developFlags) mergeCommand(stdout, stderr io.Writer) *cobra.Command {
	c := &cobra.Command{
		Use:   "merge {RUN_ID | SHORTCUT NUMBER}",
		Short: "Preview and, once approved, merge a published run, update the checkout and clean up",
		Long: "Read the pull request first. Without --approve, check that the run's published pull\n" +
			"request can be merged, print what would be done and a digest, and then, in a terminal,\n" +
			"ask. A yes there, or --approve DIGEST, which shows no preview and asks nothing, does\n" +
			"exactly that: it marks the pull request ready, merges the reviewed commit, runs git pull\n" +
			"--ff-only in the checkout if it is on the default branch, and removes the run's worktrees\n" +
			"and branches. Without a yes or --approve, it only reads. With --wait, checks that are\n" +
			"not finished are waited for before the preview. See docs/develop.md.",
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if f.wait && cmd.Flags().Changed("approve") {
				return errors.New("--wait and --approve are exclusive: the wait comes before the preview, whose digest --approve takes")
			}
			id, err := f.runID(cmd.Context(), args, stdout, stderr)
			if err != nil || id == "" {
				return err
			}
			return f.approveOrAsk(cmd.Context(), cmd.Flags().Changed("approve"), stdout, "Merge this and clean up?", func(approved bool) error {
				return f.merge(cmd.Context(), id, approved, stdout, stderr)
			})
		},
	}
	c.Flags().StringVar(&f.approve, "approve", "", "merge what the preview with this digest showed")
	c.Flags().BoolVar(&f.wait, "wait", false, fmt.Sprintf("before the preview, wait for checks that are not finished, at most %s", delivery.CheckWait))
	return c
}

// merge previews the merge of a run or, if approved, does it.
func (f *developFlags) merge(ctx context.Context, runID string, approved bool, stdout, stderr io.Writer) error {
	if !approved {
		plan := f.service().PlanMerge
		if f.wait {
			plan = func(ctx context.Context, runID string) (delivery.Merge, error) {
				return f.service().WaitMerge(ctx, runID, func(why error) {
					fmt.Fprintf(stderr, "waiting, at most %s in all (Ctrl-C stops it): %v\n", delivery.CheckWait, why)
				})
			}
		}
		m, err := plan(ctx, runID)
		if err != nil {
			return f.mergeError(runID, err)
		}
		return printMerge(stdout, m, f.shown)
	}

	// Without this, writing to a closed pipe on stdout would kill the process,
	// and what was done would never be said.
	pipe := make(chan os.Signal, 1)
	signal.Notify(pipe, syscall.SIGPIPE)
	defer signal.Stop(pipe)

	done, err := f.service().ApplyMerge(ctx, runID, f.approve)
	var unfinished *delivery.UnfinishedMergeError
	if err != nil && !errors.As(err, &unfinished) {
		return f.mergeError(runID, err)
	}
	return f.printMerged(stdout, done, unfinished)
}

// mergeError says, for the command, what an error of a merge of the run means.
// Errors that need nothing said of a flag or a command are unchanged.
func (f *developFlags) mergeError(runID string, err error) error {
	var (
		already *delivery.MergedAlreadyError
		noPull  *delivery.NoPullError
		head    *delivery.OtherHeadError
		inside  *delivery.JournalInsideError
		moved   *delivery.MovedError
	)
	switch {
	case errors.As(err, &moved) && moved.Why != "":
		// A record is written once, so another recheck cannot replace it.
		return fmt.Errorf("%w: develop the issue again on the new base", err)
	case errors.As(err, &moved):
		return fmt.Errorf("%w: run `git fetch origin` in the checkout and then `%s`", err, f.command("recheck", runID))
	case errors.Is(err, delivery.ErrNotApproved):
		return errors.New("what would be merged is not what was approved: the digest given is not that of the preview; look at the preview again, without --approve")
	case errors.As(err, &already):
		return fmt.Errorf("pull request %s is merged already: run `git pull --ff-only` in the checkout and `%s`",
			already.URL, f.command("cleanup", runID))
	case errors.As(err, &noPull):
		return fmt.Errorf("GitHub has no pull request for branch %s: publish the run first with `%s`", noPull.Branch, f.command("publish", runID))
	case errors.As(err, &head):
		err = fmt.Errorf("pull request %s is merged, but GitHub gives %q as its head, not the reviewed commit %s; "+
			"nothing was pulled or removed; look at the pull request on GitHub first, then finish with "+
			"`git pull --ff-only origin %s` in %q and `%s`",
			head.URL, head.Head, head.Commit, head.Branch, head.Checkout, f.command("cleanup", runID))
		if head.Err != nil {
			err = fmt.Errorf("%w; the merge request failed: %w", err, head.Err)
		}
		return err
	case errors.As(err, &inside):
		return cleanupError(runID, err)
	}
	return err
}

// printMerged says what was done, after the merge; unfinished is nil if all of
// it was. Every error says that the pull request is merged.
func (f *developFlags) printMerged(stdout io.Writer, done delivery.Merged, unfinished *delivery.UnfinishedMergeError) error {
	var b strings.Builder
	fmt.Fprintf(&b, "Merged:       #%d %q (%s), commit %s into %q\n", done.Pull.Number, done.Pull.URL, done.Method, done.Commit, done.Branch)

	var pullErr, cleanupErr error
	if unfinished != nil {
		pullErr, cleanupErr = unfinished.Pull, unfinished.Cleanup
	}
	var problems []error
	switch {
	case pullErr != nil:
		state, was := "NOT updated", "was not updated"
		if errors.Is(pullErr, delivery.ErrUpdateUnknown) {
			state, was = "NOT KNOWN whether updated", "may not have been updated"
		}
		fmt.Fprintf(&b, "Checkout:     %s\n", state)
		// The remote and branch are named: the branch may have no upstream, or
		// another one. The branch is a ValidBranch, so it needs no quoting.
		where := "the checkout"
		if unfinished.Checkout != "" { // Not known if the repository map could not be read.
			where = strconv.Quote(unfinished.Checkout)
		}
		pull := "`git pull --ff-only origin " + unfinished.Branch + "` in " + where
		problems = append(problems, fmt.Errorf("the checkout %s: %w; finish with %s", was, pullErr, pull))
	case done.Updated:
		b.WriteString("Checkout:     updated with git pull --ff-only\n")
	case done.Unchanged:
		b.WriteString("Checkout:     nothing to update: git pull --ff-only did not move it\n")
	default:
		fmt.Fprintf(&b, "Checkout:     not touched, as it is not on %q\n", done.Branch)
	}

	if cleanupErr != nil {
		problems = append(problems, fmt.Errorf("the cleanup was not finished: %w; finish with `%s`", cleanupErr, f.command("cleanup", done.Cleanup.RunID)))
	} else if !done.Cleanup.Empty() {
		writeRemoved(&b, done.Cleanup)
		b.WriteString("\nThe journal's record stays.\n")
	}
	if done.Kept {
		fmt.Fprintf(&b, "Cleanup:      nothing was removed, as ownership of the run's worktrees was not verified; `%s` says how to remove them\n",
			f.command("cleanup", done.Cleanup.RunID))
	}

	if _, err := io.WriteString(stdout, b.String()); err != nil {
		problems = append(problems, fmt.Errorf("what was done could not be printed: %w; `%s` shows what is left", err, f.command("cleanup", done.Cleanup.RunID)))
	}
	if len(problems) > 0 {
		return fmt.Errorf("pull request %s is merged, but %w", done.Pull.URL, errors.Join(problems...))
	}
	return nil
}

// command is the develop command of this name for the run, as to be typed.
func (f *developFlags) command(name, runID string) string {
	command := "agency develop " + name + " " + runID
	if f.journalDir != "" {
		dir, err := f.service().JournalPath()
		if err != nil {
			dir = f.journalDir
		}
		command += " --journal '" + strings.ReplaceAll(dir, "'", `'\''`) + "'"
	}
	return command
}

// printMerge prints what would be merged. What comes from GitHub is quoted.
func printMerge(w io.Writer, m delivery.Merge, shown *string) error {
	var b strings.Builder
	draft, checks := "no", "none reported"
	if m.Pull.Draft {
		draft = "yes, it will be marked ready"
	}
	if m.Passed > 0 {
		checks = fmt.Sprintf("%d passed", m.Passed)
	}
	fmt.Fprintf(&b, "Repository:   %q\nRun:          %s\nPull request: #%d %q\n              %q\nDraft:        %s\n",
		m.Cleanup.Repo, m.Cleanup.RunID, m.Pull.Number, m.Pull.Title, m.Pull.URL, draft)
	fmt.Fprintf(&b, "Commit:       %s\nBase:         %q at %s\nMethod:       %s\nChecks:       %s\n",
		m.Commit, m.Branch, m.Base, m.Method, checks)
	if r := m.Recheck; r != nil {
		fmt.Fprintf(&b, "Rechecked:    %s: the commit and the base above were checked together; no model reviewed them together\n",
			r.FinishedAt.UTC().Format("2006-01-02 15:04 UTC"))
	}
	if o := m.Override; o != nil {
		fmt.Fprintf(&b, "Approval:     OPERATOR OVERRIDE by %s of %d blocking finding(s); the model review blocked this commit\n",
			escaped(o.Operator), len(o.Findings))
	}
	writeCleanupItems(&b, m.Cleanup)
	if m.Unowned != nil {
		fmt.Fprintf(&b, "No cleanup:   the merge will remove no worktree or branch: %v\n", m.Unowned)
	} else if m.Cleanup.Empty() {
		b.WriteString("Nothing is left to remove.\n")
	}
	d := m.Digest()
	fmt.Fprintf(&b, "\nRead the pull request before you merge it.\n\nDigest: %s\n\n", d)
	endPreview(&b, shown, "Nothing was changed. To merge exactly this", d)
	_, err := io.WriteString(w, b.String())
	return err
}
