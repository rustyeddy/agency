// Package review is the durable, read-only review of a pull request: its state
// machine, the adapter that runs the reviewer and the rules for a verdict.
package review

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/rustyeddy/agency/github"
)

// The two verdicts a review can give. A verdict is evidence about one commit. It
// authorizes neither publishing nor merging.
const (
	VerdictApprove = "APPROVE"
	VerdictBlocked = "BLOCKED"
)

// Finding is one thing a reviewer reports.
type Finding struct {
	Blocking bool   `json:"blocking"`
	Path     string `json:"path"` // May be empty for the change as a whole.
	Line     int    `json:"line"` // 0 for no particular line.
	Problem  string `json:"problem"`
}

// Verdict is a reviewer's answer about one commit.
type Verdict struct {
	Verdict  string    `json:"verdict"` // VerdictApprove or VerdictBlocked.
	Commit   string    `json:"commit"`  // The full SHA of the commit reviewed.
	Findings []Finding `json:"findings"`
}

// Input is what a Reviewer is given.
type Input struct {
	RequestID string
	Evidence  github.Evidence // Evidence.Head.SHA is the commit to review.
}

// Reviewer reviews one commit. It changes nothing. It must return when its
// context is cancelled.
type Reviewer interface {
	Review(context.Context, Input) (Verdict, error)
}

// Reader reads a pull request. [github.Reader] is one.
type Reader interface {
	Head(context.Context, github.PullRequestID) (github.Head, error)
	Evidence(context.Context, github.PullRequestID) (github.Evidence, error)
}

// check reports whether v is a usable verdict about commit.
func check(v Verdict, commit string) error {
	blocking := 0
	for i, f := range v.Findings {
		if strings.TrimSpace(f.Problem) == "" || f.Line < 0 {
			return fmt.Errorf("finding %d has an empty problem or a negative line", i+1)
		}
		if f.Blocking {
			blocking++
		}
	}
	switch {
	case v.Commit != commit:
		return fmt.Errorf("the verdict is about commit %q, not %s", v.Commit, commit)
	case v.Verdict != VerdictApprove && v.Verdict != VerdictBlocked:
		return fmt.Errorf("the verdict %q is neither APPROVE nor BLOCKED", v.Verdict)
	case v.Verdict == VerdictApprove && blocking > 0:
		return errors.New("the verdict approves but has a blocking finding")
	case v.Verdict == VerdictBlocked && blocking == 0:
		return errors.New("the verdict is BLOCKED without a blocking finding")
	}
	return nil
}

// fullSHA matches what pins a commit exactly, as [github.Reader] requires.
var fullSHA = regexp.MustCompile(`^[0-9a-f]{40}$`)

// checkHead reports whether a reply of a Reader is about pr and usable.
func checkHead(h github.Head, pr github.PullRequestID) error {
	if h.PR != pr || !fullSHA.MatchString(h.SHA) || (h.State != github.StateOpen && h.State != github.StateClosed) {
		return fmt.Errorf("the reader returned an unusable head for %s", pr)
	}
	return nil
}
