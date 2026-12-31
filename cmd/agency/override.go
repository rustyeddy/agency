package main

import (
	"errors"
	"fmt"
	"io"
	"os/user"
	"strings"

	"github.com/spf13/cobra"

	"github.com/rustyeddy/agency/internal/delivery"
	"github.com/rustyeddy/agency/internal/develop"
)

// operatorName is who overrides; a variable for tests.
var operatorName = func() (string, error) {
	u, err := user.Current()
	if err != nil {
		return "", fmt.Errorf("find your user name: %w", err)
	}
	return u.Username, nil
}

func (f *developFlags) overrideCommand(stdout, stderr io.Writer) *cobra.Command {
	var reason string
	c := &cobra.Command{
		Use:   "override {RUN_ID | SHORTCUT NUMBER} --reason TEXT",
		Short: "Waive the blocking review findings of a blocked run whose checks passed",
		Long: "For a run that is blocked only by the review of its last commit, with every required\n" +
			"check passed on it: waive all the blocking findings on that exact commit, so that the run\n" +
			"can be published. Without --approve, print the run, commit, checks, findings, reason and a\n" +
			"digest, and then, in a terminal, ask. A yes there, or --approve DIGEST, records the\n" +
			"override. It is recorded as yours, not as the model's approval, whose verdict and findings\n" +
			"are kept. Nothing is published or merged, and such a run cannot be revised. See\n" +
			"docs/develop.md.",
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if strings.TrimSpace(reason) == "" {
				return errors.New("--reason must say why the findings are waived")
			}
			operator, err := operatorName()
			if err != nil {
				return err
			}
			id, err := f.runID(cmd.Context(), args, stdout, stderr)
			if err != nil || id == "" {
				return err
			}
			return f.approveOrAsk(cmd.Context(), cmd.Flags().Changed("approve"), stdout,
				"Waive these blocking findings?", func(approved bool) error {
					return f.override(id, operator, reason, approved, stdout)
				})
		},
	}
	c.Flags().StringVar(&reason, "reason", "", "why the blocking findings are waived (kept in the journal, not published)")
	c.Flags().StringVar(&f.approve, "approve", "", "record the override that the preview with this digest showed")
	return c
}

// override previews an override or, if approved, records it.
func (f *developFlags) override(runID, operator, reason string, approved bool, stdout io.Writer) error {
	if !approved {
		plan, err := f.service().PlanOverride(runID, operator, reason)
		if err != nil {
			return err
		}
		return printOverride(stdout, plan, f.shown)
	}
	report, err := f.service().ApplyOverride(runID, operator, reason, f.approve)
	if errors.Is(err, delivery.ErrNotApproved) || errors.Is(err, develop.ErrOverrideDigest) {
		return errors.New("what would be overridden is not what was approved: the digest given is not that of this run, reason and operator; look at the preview again, without --approve")
	}
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(stdout, "Recorded the operator override of run %s on commit %s.\n"+
		"Nothing was published or merged. To preview publishing it: %s\n",
		escaped(report.RunID), escaped(report.Commit), f.command("publish", report.RunID))
	return err
}

// printOverride prints what would be overridden. All that a model, a check or
// the operator wrote is escaped, and lines of findings are indented.
func printOverride(w io.Writer, p develop.OverridePlan, shown *string) error {
	var b strings.Builder
	fmt.Fprintf(&b, "Run:        %s\nIssue:      %s #%d\nCommit:     %s\nOutcome:    BLOCKED by the review of round %d\nChecks:\n",
		escaped(p.RunID), escaped(p.Repo), p.Issue, escaped(p.Commit), p.Round)
	for _, c := range p.Checks {
		fmt.Fprintf(&b, "  %q passed (exit %d)\n", c.Argv, c.ExitCode)
	}
	fmt.Fprintf(&b, "Blocking findings to waive (%d):\n", len(p.Findings))
	for i, f := range p.Findings {
		fmt.Fprintf(&b, "  %d) %q line %d\n", i+1, f.Path, f.Line)
		for _, line := range escapedLines(f.Problem) {
			fmt.Fprintf(&b, "     %s\n", line)
		}
	}
	fmt.Fprintf(&b, "Operator:   %s\n", escaped(p.Operator))
	writeOverrideReason(&b, p.Reason)
	fmt.Fprintf(&b, "\nDigest: %s\n\n", p.Digest())
	endPreview(&b, shown, "Nothing was recorded. To waive exactly these", p.Digest())
	_, err := io.WriteString(w, b.String())
	return err
}
