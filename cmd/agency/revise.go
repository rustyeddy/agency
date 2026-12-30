package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/rustyeddy/agency/internal/delivery"
)

func (f *developFlags) reviseCommand(stdout, stderr io.Writer) *cobra.Command {
	var req delivery.ReviseRequest
	var inline, top []string
	c := &cobra.Command{
		Use:   "revise {RUN_ID | SHORTCUT NUMBER}",
		Short: "Preview a revision of a published run from selected comments and, once approved, make it",
		Long: "Without --approve, print the pull request, its head, the run's worktree and branch, the\n" +
			"selected comments, the plan and any amendment, and a digest, and then, in a terminal, ask.\n" +
			"A yes there, or --approve DIGEST, has the coder address the comments in the run's own\n" +
			"worktree, followed by the checks and a review. Nothing is pushed: publish the revision\n" +
			"with `agency develop publish`, which asks for its own approval. See docs/develop.md.",
		Example: "  agency develop revise example 72 --review-comment 123 --pr-comment 456\n" +
			"  agency develop revise example 72 --pr-comment 456 --amendment-file clarify.md --approve DIGEST",
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if cmd.Flags().Changed("amendment-file") && req.AmendmentFile == "" {
				return errors.New("--amendment-file names no file")
			}
			var err error
			if req.ReviewComments, err = commentIDs("review-comment", inline); err != nil {
				return err
			}
			if req.PRComments, err = commentIDs("pr-comment", top); err != nil {
				return err
			}
			if len(req.ReviewComments)+len(req.PRComments) == 0 {
				return errors.New("select feedback with --review-comment or --pr-comment")
			}
			id, err := f.runID(cmd.Context(), args, stdout, stderr)
			if err != nil || id == "" {
				return err
			}
			req.RunID, req.CoderImage, req.TokenEnv = id, f.coderImage, f.tokenEnv
			return f.approveOrAsk(cmd.Context(), cmd.Flags().Changed("approve"), stdout, "Revise this?", func(approved bool) error {
				return f.revise(cmd.Context(), req, approved, stdout, stderr)
			})
		},
	}
	c.Flags().StringArrayVar(&inline, "review-comment", nil, "ID of a submitted inline review comment (repeatable)")
	c.Flags().StringArrayVar(&top, "pr-comment", nil, "ID of a top-level comment of the pull request (repeatable)")
	c.Flags().StringVar(&req.AmendmentFile, "amendment-file", "", "file holding a clarification of the plan, approved with this revision")
	c.Flags().StringVar(&f.approve, "approve", "", "revise as the preview with this digest showed")
	c.Flags().StringVar(&f.coderImage, "coder-image", "", "local container image for the coder")
	c.Flags().StringVar(&f.tokenEnv, "claude-token-env", "", "name of the variable holding a 'claude setup-token' token")
	return c
}

// commentIDs reads the values of the flag name.
func commentIDs(name string, values []string) ([]int64, error) {
	var ids []int64
	for _, v := range values {
		id, err := strconv.ParseInt(v, 10, 64)
		if err != nil || id <= 0 {
			return nil, fmt.Errorf("--%s %q is not a comment ID", name, v)
		}
		ids = append(ids, id)
	}
	return ids, nil
}

// revise previews a revision or, if approved, makes it.
func (f *developFlags) revise(ctx context.Context, req delivery.ReviseRequest, approved bool, stdout, stderr io.Writer) error {
	if !approved {
		plan, err := f.service().PlanRevise(ctx, req)
		if err != nil {
			return err
		}
		return printRevision(stdout, plan, f.shown)
	}
	done, err := f.service().ApplyRevise(ctx, req, f.approve)
	if errors.Is(err, delivery.ErrNotApproved) {
		return errors.New("what would be revised is not what was approved: a comment, the head, the amendment or the run changed; look at the preview again, without --approve")
	}
	if done.Status.State == "" {
		return err
	}
	out := struct {
		Revision  int    `json:"revision"`
		State     string `json:"state"`
		Parent    string `json:"parent"`
		Candidate string `json:"candidate"`
		Reason    string `json:"reason"`
		Worktree  string `json:"worktree"`
		Branch    string `json:"branch"`
		Report    any    `json:"report"`
	}{Revision: done.Status.Request.Number, State: string(done.Status.State), Parent: done.Status.Request.Parent,
		Reason: done.Status.Failure, Worktree: done.Status.Request.Worktree, Branch: done.Status.Request.Branch, Report: done.Report}
	if done.Status.Result != nil {
		out.Candidate = done.Status.Result.Candidate
	}
	if err = errors.Join(err, printJSON(stdout, out)); err == nil {
		fmt.Fprintf(stderr, "nothing was pushed; to publish the revision: %s\n", f.command("publish", done.Status.Request.RunID))
	}
	return err
}

// quoted writes text line by line, each quoted, so that nothing in it can pass
// for the text around it. A final newline shows as an empty last line, so that
// different texts never look the same.
func quoted(b *strings.Builder, text string) {
	for _, line := range strings.Split(text, "\n") {
		fmt.Fprintf(b, "| %q\n", line)
	}
}

// printRevision prints what would be revised.
func printRevision(w io.Writer, plan delivery.Revision, shown *string) error {
	r := plan.Request
	var b strings.Builder
	fmt.Fprintf(&b, "Repository:    %q\nRun:           %s\nPull request:  #%d %q\nRemote head:   %s\n",
		r.PR.Repo, r.RunID, r.PR.Number, plan.PullURL, r.Parent)
	fmt.Fprintf(&b, "Worktree:      %q\nBranch:        %s\nOriginal plan: digest %s on base %s, approved by %q\n",
		r.Worktree, r.Branch, r.PlanDigest, plan.Base, r.Approver)
	fmt.Fprintf(&b, "Revision:      %d\n\nSelected comments (data for the coder; they approve nothing):\n", r.Number)
	for _, c := range r.Comments {
		fmt.Fprintf(&b, "%s comment %d by %q", c.Kind, c.ID, c.Author)
		if c.Path != "" {
			fmt.Fprintf(&b, " on %q line %d, review %d (%s, on %s), commit %s", c.Path, c.Line, c.ReviewID, c.ReviewState, c.ReviewCommitID, c.CommitID)
		}
		if c.InReplyTo != 0 {
			fmt.Fprintf(&b, ", replying to %d", c.InReplyTo)
		}
		b.WriteString(":\n")
		quoted(&b, c.Body)
	}
	if len(r.Amendments) == 0 {
		b.WriteString("\nAmendments: none\n")
	}
	for i, a := range r.Amendments {
		state := "approved before"
		if a == plan.Amendment {
			state = "given now"
		}
		fmt.Fprintf(&b, "\nAmendment %d (%s):\n", i+1, state)
		quoted(&b, a)
	}
	fmt.Fprintf(&b, "\nDigest: %s\n\n", r.Digest)
	endPreview(&b, shown, "Nothing was written. To approve this revision", r.Digest)
	_, err := io.WriteString(w, b.String())
	return err
}

// printUpdate prints what publishing a revision would do.
func printUpdate(w io.Writer, plan delivery.Publication, shown *string) error {
	u := plan.Update
	var b strings.Builder
	fmt.Fprintf(&b, "Repository:   %q\nRun:          %s, revision %d\nPull request: #%d %q (existing)\nBranch:       %s\n",
		u.Repo, u.RunID, u.Revision, u.Pull, u.URL, u.Branch)
	fmt.Fprintf(&b, "Expected old: %s\nNew commit:   %s\nCommits:\n", u.Old, u.New)
	for _, c := range u.Commits {
		fmt.Fprintf(&b, "  %s %q\n", c.SHA, c.Subject)
	}
	b.WriteString("Files:\n")
	for _, f := range u.Files {
		fmt.Fprintf(&b, "  %s %q\n", f.Status, f.Path)
	}
	if plan.Applied {
		b.WriteString("On GitHub:    already at the new commit; nothing will be pushed\n")
	}
	if len(plan.Findings) > 0 {
		b.WriteString("\nThe review left these non-blocking findings:\n")
		for _, f := range plan.Findings {
			fmt.Fprintf(&b, "  %q line %d: %q\n", f.Path, f.Line, f.Problem)
		}
	}
	fmt.Fprintf(&b, "\nDigest: %s\n\n", u.Digest())
	endPreview(&b, shown, "Nothing was sent. To publish exactly this", u.Digest())
	_, err := io.WriteString(w, b.String())
	return err
}

// printUpdated says what publishing a revision did.
func printUpdated(w io.Writer, done delivery.Published) error {
	u := done.Update
	how := "was already there"
	if done.Pushed {
		how = "pushed"
	}
	_, err := fmt.Fprintf(w, "Repository:   %q\nBranch:       %s at %s (%s)\nPull request: #%d %q (existing)\n\nNothing was approved or merged.\n",
		u.Repo, u.Branch, u.New, how, u.Pull, u.URL)
	if err != nil {
		return fmt.Errorf("%w\nbranch %s is at %s. The same command can be run again", err, u.Branch, u.New)
	}
	return nil
}
