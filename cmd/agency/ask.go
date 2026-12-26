package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"unicode"

	"github.com/rustyeddy/agency/internal/develop"
	"github.com/rustyeddy/agency/internal/target"
)

// terminal returns the operator's input, if both it and stdout are terminals. A
// variable for tests.
var terminal = func(stdout io.Writer) (io.Reader, bool) {
	out, ok := stdout.(*os.File)
	if !ok || !isTerminal(os.Stdin) || !isTerminal(out) {
		return nil, false
	}
	return os.Stdin, true
}

func isTerminal(f *os.File) bool {
	fi, err := f.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}

// ask prints question and returns the line typed in reply. A line that did not
// end, as at end of input, is empty. A cancelled ctx ends the wait.
func ask(ctx context.Context, in io.Reader, out io.Writer, question string) (string, error) {
	if _, err := io.WriteString(out, question); err != nil {
		return "", err
	}
	type reply struct {
		line string
		err  error
	}
	got := make(chan reply, 1)
	// A read cannot be cancelled: after ctx it is left to end with the process.
	go func() {
		// A byte at a time, so that nothing of a later answer is taken.
		var line []byte
		b := make([]byte, 1)
		for {
			n, err := in.Read(b)
			if n > 0 {
				if b[0] == '\n' {
					got <- reply{line: string(line)}
					return
				}
				line = append(line, b[0])
			}
			if err != nil {
				got <- reply{err: err}
				return
			}
		}
	}()
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case r := <-got:
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if errors.Is(r.err, io.EOF) {
			_, err := io.WriteString(out, "\n")
			return "", err
		}
		return r.line, r.err
	}
}

func nothingDone(w io.Writer) error {
	_, err := io.WriteString(w, "Nothing was done.\n")
	return err
}

// approveOrAsk runs do, which previews or, if approved, acts on f.approve. In a
// terminal without --approve, it previews, asks question and, after a yes, acts
// on the digest of the preview that was shown.
func (f *developFlags) approveOrAsk(ctx context.Context, approved bool, stdout io.Writer, question string, do func(approved bool) error) error {
	in, ok := terminal(stdout)
	if approved || !ok {
		return do(approved)
	}
	var digest string
	f.shown = &digest
	err := do(false)
	f.shown = nil
	// A preview with nothing to approve leaves no digest.
	if err != nil || digest == "" {
		return err
	}
	answer, err := ask(ctx, in, stdout, question+" [y/N] ")
	if err != nil {
		return err
	}
	switch strings.ToLower(strings.TrimSpace(answer)) {
	case "y", "yes":
		f.approve = digest
		return do(true)
	}
	return nothingDone(stdout)
}

// endPreview ends the preview of what has digest: with how to approve it, which
// lead starts, or, if a question follows, by handing it the digest in shown.
func endPreview(b *strings.Builder, shown *string, lead, digest string) {
	if shown != nil {
		*shown = digest
		return
	}
	fmt.Fprintf(b, "%s, run the same command with:\n  --approve %s\n", lead, digest)
}

// runID is the ID of the run that args name: a run ID, or a shortcut and an
// issue number. It is empty, with no error, if the operator chose none of the
// issue's runs.
func (f *developFlags) runID(ctx context.Context, args []string, stdout, stderr io.Writer) (string, error) {
	text := strings.Join(args, " ")
	if text == "" {
		return "", errors.New("the run ID is empty")
	}
	if len(args) == 1 && !strings.ContainsFunc(text, unicode.IsSpace) {
		return text, nil
	}
	m, err := target.LoadMap()
	if err != nil {
		return "", err
	}
	ref, err := m.Parse(text)
	if err != nil {
		return "", err
	}
	if ref.Kind == target.PR {
		return "", fmt.Errorf("%q is a pull request: name a run by its issue or its ID", text)
	}
	dir, j, err := f.service().ExistingJournal()
	if err != nil {
		return "", err
	}
	all, err := develop.Runs(j)
	if err != nil {
		return "", err
	}
	var ids []string
	var outcomes []develop.Outcome
	for _, id := range all {
		r, err := develop.Load(j, id)
		if err != nil {
			fmt.Fprintf(stderr, "passed over run %s, which cannot be read: %v\n", id, err)
			continue
		}
		if strings.EqualFold(r.Plan.Repo, ref.Repo.GitHub) && r.Plan.Issue == ref.Number {
			ids, outcomes = append(ids, id), append(outcomes, r.Outcome)
		}
	}
	of := fmt.Sprintf("%s issue #%d", ref.Repo.GitHub, ref.Number)
	switch len(ids) {
	case 0:
		return "", fmt.Errorf("no run of %s in the journal %s", of, dir)
	case 1:
		fmt.Fprintf(stderr, "run %s\n", ids[0])
		return ids[0], nil
	}
	in, ok := terminal(stdout)
	if !ok {
		return "", fmt.Errorf("%d runs of %s; name one by its ID:\n  %s", len(ids), of, strings.Join(ids, "\n  "))
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Runs of %s:\n", of)
	for i, id := range ids {
		outcome := string(outcomes[i])
		if outcome == "" {
			outcome = "no outcome"
		}
		fmt.Fprintf(&b, "  %d) %s  %s\n", i+1, id, outcome)
	}
	fmt.Fprintf(&b, "Which run? [1-%d] ", len(ids))
	answer, err := ask(ctx, in, stdout, b.String())
	if err != nil {
		return "", err
	}
	n, err := strconv.Atoi(strings.TrimSpace(answer))
	if err != nil || n < 1 || n > len(ids) {
		return "", nothingDone(stdout)
	}
	return ids[n-1], nil
}
