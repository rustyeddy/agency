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
)

// pushURL is where the branch of the repository name is pushed; nil means
// GitHub. A variable for tests.
var pushURL func(name string) string

func (f *developFlags) publishCommand(stdout, stderr io.Writer) *cobra.Command {
	c := &cobra.Command{
		Use:   "publish {RUN_ID | SHORTCUT NUMBER}",
		Short: "Preview an approved run and, once approved, publish it as a draft pull request",
		Long: "Without --approve, print what would be published for an approved run (the branch,\n" +
			"commits, files, title, body and a digest) and what GitHub already has, and then, in a\n" +
			"terminal, ask. A yes there, or --approve DIGEST, which shows no preview and asks nothing,\n" +
			"publishes exactly that: it pushes the run's commit to its own new branch and opens one\n" +
			"draft pull request. Without a yes or --approve, it only reads. No ref is updated, forced\n" +
			"or deleted, and nothing is approved or merged.\n\n" +
			"For a run with a revision (`agency develop revise`), it is the revision that is published,\n" +
			"with its own digest: the existing pull request's branch is fast-forwarded from the\n" +
			"expected head to the approved commit, and nothing else is changed. See docs/develop.md.",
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
func (f *developFlags) publish(ctx context.Context, runID string, approved bool, stdout io.Writer) error {
	if !approved {
		plan, err := f.service().PlanPublish(ctx, runID)
		if err != nil {
			return err
		}
		if plan.Update != nil {
			return printUpdate(stdout, plan, f.shown)
		}
		return printProposal(stdout, plan, f.shown)
	}

	// Without this, writing to a closed pipe on stdout would kill the process,
	// and what may be on GitHub would never be said: the write fails instead.
	pipe := make(chan os.Signal, 1)
	signal.Notify(pipe, syscall.SIGPIPE)
	defer signal.Stop(pipe)

	done, err := f.service().ApplyPublish(ctx, runID, f.approve)
	var unfinished *delivery.UnfinishedPublishError
	switch {
	case errors.Is(err, delivery.ErrNotApproved):
		return errors.New("what would be published is not what was approved: the digest given is not that of the proposal; look at the preview again, without --approve")
	case errors.As(err, &unfinished):
		return mayBePublished(unfinished.Err, unfinished.Branch)
	case err != nil:
		return err
	}
	if done.Update != nil {
		return printUpdated(stdout, done)
	}
	if err := printPublished(stdout, done); err != nil {
		return mayBePublished(err, done.Proposal.Branch)
	}
	return nil
}

// mayBePublished says after err what a publish of branch may have left.
func mayBePublished(err error, branch string) error {
	return fmt.Errorf("%w\nGitHub may now have branch %s, and perhaps a pull request for it. Nothing was removed. The same command can be run again: it goes on from what is there",
		err, branch)
}

// printPublished says what publishing did and left on GitHub.
func printPublished(w io.Writer, done delivery.Published) error {
	p, pr := done.Proposal, done.Pull
	branch, draft := "was already there", "not a draft"
	if done.Pushed {
		branch = "pushed"
	}
	if pr.Draft {
		draft = "a draft"
	}
	_, err := fmt.Fprintf(w, "Repository:   %q\nBranch:       %s at %s (%s)\nPull request: #%d %q (%s; %s)\n\nNothing was approved or merged.\n",
		p.Repo, p.Branch, p.Commit, branch, pr.Number, pr.URL, done.How, draft)
	return err
}

// printProposal prints what would be published. What comes from a commit, a path
// or GitHub is quoted, and the body is prefixed line by line, so that nothing
// can pass for the text around it. The findings are those of the approving
// review, none of them blocking; they are no part of the proposal.
func printProposal(w io.Writer, plan delivery.Publication, shown *string) error {
	t, p, remote, findings := plan.Target, plan.Proposal, plan.Remote, plan.Findings
	var b strings.Builder
	fmt.Fprintf(&b, "Repository: %q\nIssue:     #%d %q\n            %q\n", p.Repo, p.Issue, t.Title, t.URL)
	fmt.Fprintf(&b, "Base:       %q at %s\n", p.BaseBranch, p.Base)
	if plan.Moved != "" {
		fmt.Fprintf(&b, "Moved:      %q is now at %s; `agency develop recheck %s` is needed before the merge\n", p.BaseBranch, plan.Moved, p.RunID)
	}
	fmt.Fprintf(&b, "Branch:     %s at %s\nCommits:\n", p.Branch, p.Commit)
	for _, c := range p.Commits {
		fmt.Fprintf(&b, "  %s %q\n", c.SHA, c.Subject)
	}
	b.WriteString("Files:\n")
	for _, f := range p.Files {
		fmt.Fprintf(&b, "  %s %q\n", f.Status, f.Path)
	}
	b.WriteString("On GitHub:\n")
	if remote.Branch {
		b.WriteString("  branch:       already there, at this commit\n")
	} else {
		b.WriteString("  branch:       none\n")
	}
	if pr := remote.Pull; pr != nil {
		fmt.Fprintf(&b, "  pull request: #%d %q %q\n", pr.Number, pr.State, pr.URL)
	} else {
		b.WriteString("  pull request: none\n")
	}
	fmt.Fprintf(&b, "Title:      %s\n\n----- body -----\n", p.Title)
	for _, line := range strings.Split(strings.TrimSuffix(p.Body, "\n"), "\n") {
		fmt.Fprintf(&b, "| %s\n", line)
	}
	b.WriteString("----- end of body -----\n\n")
	if o := plan.Override; o != nil {
		fmt.Fprintf(&b, "OPERATOR OVERRIDE by %s: the model review blocked this commit.\n", escaped(o.Operator))
		writeOverrideReason(&b, o.Reason)
		b.WriteString("The last review left these findings, the blocking ones waived, shown here only:\n")
		for _, f := range findings {
			kind := "non-blocking"
			if f.Blocking {
				kind = "blocking"
			}
			fmt.Fprintf(&b, "  %s %q line %d: %q\n", kind, f.Path, f.Line, f.Problem)
		}
		b.WriteString("\n")
	} else if len(findings) > 0 {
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
