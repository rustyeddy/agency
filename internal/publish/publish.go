// Package publish says what publishing an approved run of internal/develop
// would put on GitHub. It works on a run's report only: it holds no network,
// git or gh code and sends nothing.
package publish

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/rustyeddy/agency/internal/develop"
)

// Commit is one commit that would be published.
type Commit struct {
	SHA     string `json:"sha"`
	Subject string `json:"subject"`
}

// File is one file the change touches.
type File struct {
	Status string `json:"status"` // As `git diff --name-status` has it.
	Path   string `json:"path"`
}

// Proposal is what would be published as a draft pull request.
type Proposal struct {
	Repo       string   `json:"repo"`
	Issue      int      `json:"issue"`
	RunID      string   `json:"run_id"`
	Base       string   `json:"base"`
	BaseBranch string   `json:"base_branch"`
	Branch     string   `json:"branch"`
	Commit     string   `json:"commit"`
	Commits    []Commit `json:"commits"` // Oldest first.
	Files      []File   `json:"files"`
	Title      string   `json:"title"`
	Body       string   `json:"body"`
}

// Digest is the lowercase hex SHA-256 of a version tag and every field of p
// except RunID, each written as its byte length, a colon and its bytes. The
// lists are preceded by their lengths, so that no two different proposals share
// an encoding.
func (p Proposal) Digest() string {
	fields := []string{"agency/publish/proposal/v1", p.Repo, strconv.Itoa(p.Issue), p.Base, p.BaseBranch, p.Branch, p.Commit}
	fields = append(fields, strconv.Itoa(len(p.Commits)))
	for _, c := range p.Commits {
		fields = append(fields, c.SHA, c.Subject)
	}
	fields = append(fields, strconv.Itoa(len(p.Files)))
	for _, f := range p.Files {
		fields = append(fields, f.Status, f.Path)
	}
	fields = append(fields, p.Title, p.Body)
	h := sha256.New()
	for _, f := range fields {
		fmt.Fprintf(h, "%d:", len(f))
		io.WriteString(h, f)
	}
	return hex.EncodeToString(h.Sum(nil))
}

var fullSHA = regexp.MustCompile(`^[0-9a-f]{40}$`)

// Evidence fails, saying why, unless r is of an approved run whose last round
// passed exactly the required checks, in order, and was approved by its review,
// all of the run's commit.
func Evidence(r develop.Report, required [][]string) error {
	switch {
	case r.Outcome != develop.OutcomeApproved:
		return fmt.Errorf("the run's outcome is %q, not approved", r.Outcome)
	case !fullSHA.MatchString(r.Commit):
		return fmt.Errorf("the run's commit %q is not a full SHA", r.Commit)
	case len(r.Rounds) == 0 || r.Rounds[len(r.Rounds)-1].Commit != r.Commit:
		return errors.New("the run's last round is not of its commit")
	case len(required) == 0:
		return errors.New("no checks are required")
	}
	last := r.Rounds[len(r.Rounds)-1]
	if len(last.Checks) != len(required) {
		return fmt.Errorf("%d check(s) ran, but %d are required", len(last.Checks), len(required))
	}
	for i, c := range last.Checks {
		switch {
		case !slices.Equal(c.Argv, required[i]):
			return fmt.Errorf("check %d ran %q, but %q is required", i+1, c.Argv, required[i])
		case c.ExitCode != 0 || c.Err != "":
			return fmt.Errorf("check %q did not pass", c.Argv)
		case c.Commit != r.Commit:
			return fmt.Errorf("check %q ran on another commit", c.Argv)
		}
	}
	switch v := last.Verdict; {
	case v == nil:
		return errors.New("the commit has no review")
	case v.Verdict != develop.VerdictApprove:
		return fmt.Errorf("the review's verdict is %q, not %s", v.Verdict, develop.VerdictApprove)
	case v.Commit != r.Commit:
		return errors.New("the review is of another commit")
	case slices.ContainsFunc(v.Findings, func(f develop.Finding) bool { return f.Blocking }):
		return errors.New("the review has a blocking finding")
	}
	return nil
}

// New is the proposal for the run of r, which must have passed Evidence. The
// title and body hold no text from the issue, the plan or a model, except that
// the body shows the check commands as they are: they are read from files
// committed at the base, which GitHub already has.
func New(r develop.Report, baseBranch string, commits []Commit, files []File) Proposal {
	return Proposal{
		Repo: r.Plan.Repo, Issue: r.Plan.Issue, RunID: r.RunID, Base: r.Plan.Base, BaseBranch: baseBranch,
		Branch: r.Worktree.Branch, Commit: r.Commit, Commits: commits, Files: files,
		Title: fmt.Sprintf("Reviewed change for issue #%d", r.Plan.Issue),
		Body:  body(r),
	}
}

func body(r develop.Report) string {
	var last develop.Round
	if n := len(r.Rounds); n > 0 {
		last = r.Rounds[n-1]
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Refs #%d\n\n- Base: %s\n- Commit: %s\n\n## Checks\n\n", r.Plan.Issue, r.Plan.Base, r.Commit)
	for _, c := range last.Checks {
		fmt.Fprintf(&b, "- %s: passed (exit 0)\n", command(c.Argv))
	}
	if r.HostChecks {
		b.WriteString("\nThe checks ran directly on the operator's machine, with no isolation.\n")
	} else {
		b.WriteString("\nThe checks ran in a container without network.\n")
	}
	findings := 0
	if last.Verdict != nil {
		for _, f := range last.Verdict.Findings {
			if !f.Blocking {
				findings++
			}
		}
	}
	fmt.Fprintf(&b, "\n## Review\n\nAn independent model review approved this exact commit, after %d round(s), with %d non-blocking finding(s).\n",
		len(r.Rounds), findings)
	b.WriteString("\n## Not checked\n\nNo person has reviewed this change. Nothing here is permission to merge it.\n")
	return b.String()
}

// command is argv as a Markdown code span. Arguments are separated by spaces;
// one that would not read as a single literal word is quoted as in Go. A quoted
// word starts with a double quote and no other word holds one, so two different
// commands never give the same span.
func command(argv []string) string {
	words := make([]string, len(argv))
	for i, a := range argv {
		if a == "" || !utf8.ValidString(a) || strings.ContainsFunc(a, func(c rune) bool {
			return c == ' ' || c == '"' || !unicode.IsPrint(c)
		}) {
			words[i] = strconv.Quote(a)
		} else {
			words[i] = a
		}
	}
	// A code span ends only at a run of as many backticks as opened it, and
	// drops one space of padding at each end.
	s, fence := strings.Join(words, " "), "`"
	for strings.Contains(s, fence) {
		fence += "`"
	}
	if strings.HasPrefix(s, "`") || strings.HasSuffix(s, "`") {
		s = " " + s + " "
	}
	return fence + s + fence
}
