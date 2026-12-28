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

	"github.com/rustyeddy/agency/internal/delivery"
)

// postFile is `plan TARGET --from FILE`: it previews the posting of the file's
// plan and, once approved, posts it. No model is called.
func (f *developFlags) postFile(ctx context.Context, target string, approved bool, stdout io.Writer) error {
	// Also an unset shell variable.
	if f.planFrom == "" {
		return errors.New("--from names no file")
	}
	req := delivery.PostRequest{Target: target, File: f.planFrom}
	return f.approveOrAsk(ctx, approved, stdout, "Post this plan?", func(approved bool) error {
		return f.post(ctx, req, approved, stdout)
	})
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
