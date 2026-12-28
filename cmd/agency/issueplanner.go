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

	"github.com/rustyeddy/agency/internal/delivery"
	"github.com/rustyeddy/agency/internal/planner"
)

// issuePlan is `plan TARGET`: it posts the plan of --from or, without it, has a
// plan written. Flags that do not go together are refused before anything is
// read or written.
func issuePlan(cmd *cobra.Command, args []string, f *developFlags, file, journalDir string, stdout, stderr io.Writer) error {
	for _, name := range []string{"config", "workflow", "repo", "base"} {
		if cmd.Flags().Changed(name) {
			return fmt.Errorf("--%s does not apply to the plan of an issue", name)
		}
	}
	if cmd.Flags().Changed("from") {
		for _, name := range []string{"file", "journal"} {
			if cmd.Flags().Changed(name) {
				return fmt.Errorf("--%s does not apply with --from", name)
			}
		}
		return f.postFile(cmd.Context(), strings.Join(args, " "), cmd.Flags().Changed("approve"), stdout)
	}
	if cmd.Flags().Changed("approve") {
		return errors.New("--approve needs --from: a plan that is written now has no digest yet")
	}
	return writePlan(cmd, strings.Join(args, " "), file, journalDir, stdout, stderr)
}

// writePlan has a plan written for the issue that text names, and writes it to
// file or, after a yes in a terminal, posts it.
func writePlan(cmd *cobra.Command, text, file, journalDir string, stdout, stderr io.Writer) error {
	toFile := cmd.Flags().Changed("file")
	var in io.Reader
	// Before the model is called, as its plan would be lost.
	if toFile {
		if file == "" {
			return errors.New("--file names no file")
		}
		if err := planner.CheckFile(file); err != nil {
			return err
		}
	} else {
		var ok bool
		if in, ok = terminal(stdout); !ok {
			return errors.New("posting a plan needs a terminal to confirm it in: pass --file PATH to write it to a file")
		}
	}

	ctx := cmd.Context()
	draft, err := planner.Service{JournalDir: journalDir}.Generate(ctx, text)
	if err != nil {
		return err
	}
	fmt.Fprintf(stderr, "run %s, journal %s\n", draft.RunID, draft.Journal)
	if toFile {
		if err := planner.WriteFile(file, draft.Body); err != nil {
			return err
		}
		_, err := fmt.Fprintf(stdout, "Wrote the plan to %s. Nothing was posted.\n", file)
		return err
	}
	return confirmPost(ctx, draft, in, stdout)
}

// saveDraft keeps the plan of a draft that is not posted, as a new private file
// in its journal directory, and returns the file's path.
func saveDraft(draft planner.Draft) (string, error) {
	path := filepath.Join(draft.Journal, "plan-"+draft.RunID+".md")
	if err := planner.WriteFile(path, draft.Body); err != nil {
		return "", fmt.Errorf("save the draft: %w", err)
	}
	return path, nil
}

// keepDraft saves the draft after cause, and adds to cause where it is.
func keepDraft(draft planner.Draft, cause error) error {
	path, err := saveDraft(draft)
	if err != nil {
		return errors.Join(cause, err)
	}
	return fmt.Errorf("%w (the draft is saved to %s)", cause, path)
}

// confirmPost shows the comment that would be posted, asks, and posts it after a
// yes. A draft that is not posted is saved.
func confirmPost(ctx context.Context, draft planner.Draft, in io.Reader, stdout io.Writer) error {
	// The plan stays in memory: what is posted is what was shown.
	svc := delivery.Service{}
	req := delivery.PostRequest{Target: draft.Target.URL, Body: draft.Body}
	posting, err := svc.PlanPost(ctx, req)
	if err != nil {
		return keepDraft(draft, err)
	}
	var digest string
	if _, err := fmt.Fprintf(stdout, "Base:       %s\n", draft.Base); err != nil {
		return keepDraft(draft, err)
	}
	if err := printPosting(stdout, posting, &digest); err != nil {
		return keepDraft(draft, err)
	}
	answer, err := ask(ctx, in, stdout, "Post this plan? [y/N] ")
	if err != nil {
		return keepDraft(draft, err)
	}
	switch strings.ToLower(strings.TrimSpace(answer)) {
	case "y", "yes":
	default:
		path, err := saveDraft(draft)
		if err != nil {
			return err
		}
		if _, err := fmt.Fprintf(stdout, "Nothing was done.\nThe draft is saved for editing: %s\nTo post it: agency plan %s %d --from FILE\n",
			path, draft.Target.Shortcut, draft.Target.Number); err != nil {
			return fmt.Errorf("%w (the draft is saved to %s)", err, path)
		}
		return nil
	}

	// As publish does: what was posted must still be said.
	pipe := make(chan os.Signal, 1)
	signal.Notify(pipe, syscall.SIGPIPE)
	defer signal.Stop(pipe)

	done, err := svc.ApplyPost(ctx, req, digest)
	if err != nil {
		return keepDraft(draft, err)
	}
	return printPosted(stdout, done)
}
