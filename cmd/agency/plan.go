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

func (f *developFlags) planCommand(stdout, stderr io.Writer) *cobra.Command {
	c := &cobra.Command{
		Use:   "plan TARGET --from FILE",
		Short: "Preview a written plan and, once approved, post it on the issue",
		Long: "Post the plan of --from FILE as a new \"## Plan\" comment on the issue; no model is\n" +
			"called. The file holds the plan without that line. Without --approve, print the comment\n" +
			"and its digest and whether the repository is public, and then, in a terminal, ask. A yes\n" +
			"there, or --approve DIGEST, which shows no preview and asks nothing, posts exactly that,\n" +
			"with one attempt. Without a yes or --approve, it only reads. No comment is edited or\n" +
			"deleted. TARGET is as for `agency resolve`. See docs/develop.md.",
		Example: "  agency develop plan example 72 --from plan.md\n  agency develop plan example 72 --from plan.md --approve DIGEST",
		Args:    cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			// Also an unset shell variable.
			if f.planFrom == "" {
				return errors.New("--from names no file")
			}
			req := delivery.PostRequest{Target: strings.Join(args, " "), File: f.planFrom}
			return f.approveOrAsk(cmd.Context(), cmd.Flags().Changed("approve"), stdout, "Post this plan?", func(approved bool) error {
				return f.post(cmd.Context(), req, approved, stdout)
			})
		},
	}
	c.Flags().StringVar(&f.planFrom, "from", "", "file holding the plan")
	c.Flags().StringVar(&f.approve, "approve", "", "post what the preview with this digest showed")
	return c
}

// post previews the posting of a plan or, if approved, posts it.
func (f *developFlags) post(ctx context.Context, req delivery.PostRequest, approved bool, stdout io.Writer) error {
	if !approved {
		posting, err := f.service().PlanPost(ctx, req)
		if err != nil {
			return err
		}
		return printPosting(stdout, posting, f.shown)
	}

	// As publish does: what was posted must still be said.
	pipe := make(chan os.Signal, 1)
	signal.Notify(pipe, syscall.SIGPIPE)
	defer signal.Stop(pipe)

	done, err := f.service().ApplyPost(ctx, req, f.approve)
	switch {
	case errors.Is(err, delivery.ErrNotApproved):
		return errors.New("what would be posted is not what was approved: the digest given is not that of the preview; look at the preview again, without --approve")
	case err != nil:
		return err
	}
	return printPosted(stdout, done)
}

// printPosted says where the comment is and, if a start counts it, how to start.
func printPosted(w io.Writer, done delivery.Posted) error {
	out := fmt.Sprintf("Comment:  %s\n", done.URL)
	var untrusted error
	if done.Trusted {
		out += fmt.Sprintf("To start: agency develop start %s %d\n", done.Target.Shortcut, done.Target.Number)
	} else {
		untrusted = fmt.Errorf("the comment %s was posted, but GitHub does not say its author is an owner, member or collaborator, so `agency develop start` will pass it over", done.URL)
	}
	if _, err := io.WriteString(w, out); err != nil {
		return errors.Join(fmt.Errorf("the comment was posted, at %s, but this could not be printed: %w", done.URL, err), untrusted)
	}
	return untrusted
}

// printPosting prints what would be posted. The comment is prefixed line by
// line, so that nothing in it can pass for the text around it.
func printPosting(w io.Writer, posting delivery.Posting, shown *string) error {
	t := posting.Target
	visibility := "private"
	if posting.Public {
		visibility = "PUBLIC: anyone can read the comment"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Repository: %s\nVisibility: %s\nIssue:      #%d %q\n            %s\n\n----- comment -----\n",
		t.GitHub, visibility, t.Number, t.Title, t.URL)
	for _, line := range strings.Split(strings.TrimSuffix(posting.Comment(), "\n"), "\n") {
		fmt.Fprintf(&b, "| %s\n", line)
	}
	fmt.Fprintf(&b, "----- end of comment -----\n\nDigest: %s\n\n", posting.Digest())
	endPreview(&b, shown, "Nothing was sent. To post exactly this", posting.Digest())
	_, err := io.WriteString(w, b.String())
	return err
}
