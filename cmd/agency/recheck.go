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

// maxShownCommits is how many new commits of the default branch are printed.
const maxShownCommits = 20

func (f *developFlags) recheckCommand(stdout, stderr io.Writer) *cobra.Command {
	return &cobra.Command{
		Use:   "recheck {RUN_ID | SHORTCUT NUMBER}",
		Short: "Check an approved commit together with a default branch that has moved",
		Long: "For an approved run, published or not, whose default branch has moved from its base:\n" +
			"merge the commit with the branch's tip locally, run the checks that the tip names on the\n" +
			"result and, if all pass, record it, so that `merge` accepts it. No ref is changed,\n" +
			"nothing is pushed and no model is called: the two together are checked, not reviewed.\n" +
			"Run `git fetch origin` first. See docs/develop.md.",
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := f.runID(cmd.Context(), args, stdout, stderr)
			if err != nil || id == "" {
				return err
			}
			return f.recheck(cmd.Context(), id, stdout, stderr)
		},
	}
}

// recheck rechecks a run, with the progress of its checks on stderr.
func (f *developFlags) recheck(ctx context.Context, runID string, stdout, stderr io.Writer) error {
	// Without this, writing to a closed pipe would kill the process, and leave
	// the worktree of the checks.
	pipe := make(chan os.Signal, 1)
	signal.Notify(pipe, syscall.SIGPIPE)
	progress := newProgressPrinter(stderr)
	done, err := f.service().Recheck(ctx, runID, progress.event)
	// A printer that did not end is stuck writing stderr, and then the signal
	// stays caught until the process ends.
	if progress.close() {
		defer signal.Stop(pipe)
	}
	var (
		notMoved *delivery.NotMovedError
		failed   *delivery.RecheckFailedError
		conflict *develop.ConflictError
		unusable *delivery.MovedError
	)
	switch {
	case errors.As(err, &unusable):
		return fmt.Errorf("%w\nnothing was run: develop the issue again on the new base", err)
	case errors.As(err, &notMoved):
		return fmt.Errorf("%w: `%s` needs no recheck", err, f.command("merge", runID))
	case errors.As(err, &failed):
		err = fmt.Errorf("%w\nnothing was recorded: develop the issue again on the new base", err)
		return errors.Join(err, printFailedCheck(stdout, failed.Results))
	case errors.As(err, &conflict):
		return fmt.Errorf("%w\nnothing was recorded: develop the issue again on the new base", err)
	case err != nil:
		return err
	}
	return f.printRecheck(stdout, done)
}

// printFailedCheck prints the ends of the output of the last of results, escaped
// and prefixed line by line.
func printFailedCheck(w io.Writer, results []develop.CheckResult) error {
	last := results[len(results)-1]
	var b strings.Builder
	fmt.Fprintf(&b, "Failed check: %q (exit %d)\n", strings.Join(last.Argv, " "), last.ExitCode)
	for _, out := range []struct{ name, tail string }{{"stdout", last.StdoutTail}, {"stderr", last.StderrTail}} {
		if out.tail == "" {
			continue
		}
		fmt.Fprintf(&b, "----- end of %s -----\n", out.name)
		for _, line := range escapedLines(strings.TrimSuffix(out.tail, "\n")) {
			fmt.Fprintf(&b, "| %s\n", line)
		}
	}
	_, err := io.WriteString(w, b.String())
	return err
}

func (f *developFlags) printRecheck(w io.Writer, done delivery.Recheck) error {
	var b strings.Builder
	fmt.Fprintf(&b, "Repository:   %q\nRun:          %s\nCommit:       %s\nBase:         %s\nNow:          %q at %s\n",
		done.Repo, done.RunID, done.Commit, done.Base, done.Branch, done.Tip)
	if done.Already {
		fmt.Fprintf(&b, "Already rechecked on %s: nothing was run.\n", done.FinishedAt.UTC().Format("2006-01-02 15:04 UTC"))
	}
	b.WriteString("New commits:\n")
	for _, c := range done.Commits[:min(len(done.Commits), maxShownCommits)] {
		fmt.Fprintf(&b, "  %s %q\n", c.SHA, c.Subject)
	}
	if n := len(done.Commits) - maxShownCommits; n > 0 {
		fmt.Fprintf(&b, "  and %d more\n", n)
	}
	b.WriteString("Checks:\n")
	for _, c := range done.Checks {
		fmt.Fprintf(&b, "  %q: passed\n", strings.Join(c.Argv, " "))
	}
	fmt.Fprintf(&b, "\nThe commit and the default branch together were checked and NOT reviewed.\n"+
		"Nothing was pushed. To merge, once the run is published: `%s`\n", f.command("merge", done.RunID))
	_, err := io.WriteString(w, b.String())
	return err
}
