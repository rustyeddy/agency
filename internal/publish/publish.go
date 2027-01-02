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
// or was blocked by it and has an operator's override of exactly its blocking
// findings, all of the run's commit.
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
	case r.Override != nil:
		return overridden(r, *v)
	case v.Verdict != develop.VerdictApprove:
		return fmt.Errorf("the review's verdict is %q, not %s", v.Verdict, develop.VerdictApprove)
	case v.Commit != r.Commit:
		return errors.New("the review is of another commit")
	case slices.ContainsFunc(v.Findings, func(f develop.Finding) bool { return f.Blocking }):
		return errors.New("the review has a blocking finding")
	}
	return nil
}

// overridden fails unless the override of r is of the blocking review v of its
// last round.
func overridden(r develop.Report, v develop.Verdict) error {
	o := r.Override
	var blocking []develop.Finding
	for _, f := range v.Findings {
		if f.Blocking {
			blocking = append(blocking, f)
		}
	}
	switch {
	case strings.TrimSpace(o.Operator) == "" || strings.TrimSpace(o.Reason) == "" || o.At.IsZero():
		return errors.New("the operator override does not say who, why and when")
	case o.Commit != r.Commit || o.Round != len(r.Rounds):
		return errors.New("the operator override is of another commit or review")
	case v.Verdict != develop.VerdictBlocked || v.Commit != r.Commit:
		return errors.New("the operator override has no blocking review of the commit")
	case len(blocking) == 0 || !slices.Equal(o.Findings, blocking):
		return errors.New("the operator override is not of exactly the blocking findings")
	}
	return nil
}

// New is the proposal for the run of r, which must have passed Evidence and
// whose commits Scan must have found no problem in. The title may be the plan's
// heading. The body holds no text from the issue, the plan or a model, with two
// exceptions: the check commands as they are, which are read from files
// committed at the base that GitHub already has, and the names of the models,
// which develop records only if they are made of a few plain characters.
func New(r develop.Report, baseBranch string, commits []Commit, files []File) Proposal {
	return Proposal{
		Repo: r.Plan.Repo, Issue: r.Plan.Issue, RunID: r.RunID, Base: r.Plan.Base, BaseBranch: baseBranch,
		Branch: r.Worktree.Branch, Commit: r.Commit, Commits: commits, Files: files,
		Title: title(r.Plan),
		Body:  body(r),
	}
}

// maxTitle is the most characters of a heading that make a title.
const maxTitle = 120

// title is the heading of the plan: its first line that is not blank, if that
// starts with "# ", with its white space made single spaces and without a
// leading "Issue #N:" of the plan's own issue. If there is none, or what is left
// is empty or longer than maxTitle, it names only the issue.
func title(p develop.Plan) string {
	for _, line := range strings.Split(p.Body, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		rest, ok := strings.CutPrefix(line, "# ")
		if !ok {
			break
		}
		t := strings.Join(strings.Fields(rest), " ")
		prefix := fmt.Sprintf("Issue #%d:", p.Issue)
		if len(t) >= len(prefix) && strings.EqualFold(t[:len(prefix)], prefix) {
			t = strings.TrimPrefix(t[len(prefix):], " ")
		}
		if t != "" && utf8.RuneCountInString(t) <= maxTitle {
			return t
		}
		break
	}
	return fmt.Sprintf("Reviewed change for issue #%d", p.Issue)
}

func body(r develop.Report) string {
	var last develop.Round
	if n := len(r.Rounds); n > 0 {
		last = r.Rounds[n-1]
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Closes #%d\n\n- Base: %s\n- Commit: %s\n\n## Checks\n\n", r.Plan.Issue, r.Plan.Base, r.Commit)
	for _, c := range last.Checks {
		fmt.Fprintf(&b, "- %s: passed (exit 0)\n", command(c.Argv))
	}
	for i, round := range r.Rounds {
		if re := round.Rerun; re != nil && len(re.Checks) > 0 {
			fmt.Fprintf(&b, "\n%s failed in round %d and was run again on the same commit, after the coder found nothing to change.\n",
				command(re.Checks[len(re.Checks)-1].Argv), i+1)
		}
	}
	if r.HostChecks {
		b.WriteString("\nThe checks ran directly on the operator's machine, with no isolation.\n")
	} else {
		b.WriteString("\nThe checks ran in a container without network.\n")
	}
	findings, blocking := 0, 0
	if last.Verdict != nil {
		for _, f := range last.Verdict.Findings {
			if f.Blocking {
				blocking++
			} else {
				findings++
			}
		}
	}
	if r.Override == nil {
		fmt.Fprintf(&b, "\n## Review\n\nAn independent model review approved this exact commit, after %d round(s), with %d non-blocking finding(s).\n",
			len(r.Rounds), findings)
	} else {
		// Neither the findings nor the operator's words: both stay private.
		fmt.Fprintf(&b, "\n## Operator override\n\nThe independent model review did **not** approve this commit: after %d round(s) it blocked it, "+
			"with %d blocking and %d non-blocking finding(s). An operator waived the blocking findings for this exact commit.\n",
			len(r.Rounds), blocking, findings)
	}
	var coder, reviewer []develop.Call
	for _, c := range r.Calls {
		switch c.Role {
		case "coder":
			coder = append(coder, c)
		case "reviewer":
			reviewer = []develop.Call{c} // The last one gave the verdict.
		}
	}
	fmt.Fprintf(&b, "\n- Written by: %s\n- Reviewed by: %s\n", models(coder), models(reviewer))
	unreviewed := "No person has reviewed this change."
	if r.Override != nil {
		unreviewed = "The override is not a review of this change by a person."
	}
	fmt.Fprintf(&b, "\n## Not checked\n\n%s Nothing here is permission to merge it.\n", unreviewed)
	b.WriteString("Each commit was searched for well-known secret formats and unexpected files, which does not prove that there are none.\n")
	b.WriteString("The checks and the review were of this commit on the base above, not of what was merged into the default branch since.\n")
	return b.String()
}

// models names each different model of calls once, in the order of their first
// calls. A name the provider reported for any call is marked as reported.
func models(calls []develop.Call) string {
	var names []string // The empty name is of calls with no recorded model.
	reported := map[string]bool{}
	for _, c := range calls {
		name := c.Served
		if name == "" {
			name = c.Model
		} else {
			reported[name] = true
		}
		if !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return "not recorded"
	}
	for i, name := range names {
		switch {
		case name == "":
			names[i] = "not recorded"
		case reported[name]:
			names[i] = "`" + name + "` (reported by the provider)"
		default:
			names[i] = "`" + name + "` (as requested; the provider did not say)"
		}
	}
	return strings.Join(names, ", ")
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
