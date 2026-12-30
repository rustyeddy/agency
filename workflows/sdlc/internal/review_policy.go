package internal

// Review is the durable, read-only review of a pull request: its state
// machine, the adapter that runs the reviewer and the rules for a verdict.

import (
	"context"
	"fmt"
	"regexp"

	"github.com/rustyeddy/agency/github"
	"github.com/rustyeddy/agency/internal/reviewverdict"
)

// The two verdicts a review can give. A verdict is evidence about one commit. It
// authorizes neither publishing nor merging.
const (
	VerdictApprove = reviewverdict.Approve
	VerdictBlocked = reviewverdict.Blocked
)

// Finding is one thing a reviewer reports.
type Finding = reviewverdict.Finding

// Verdict is a reviewer's answer about one commit.
type Verdict = reviewverdict.Verdict

// Input is what a Reviewer is given.
type Input struct {
	RequestID string
	Evidence  github.Evidence // Evidence.Head.SHA is the commit to review.

	// Candidate, if set, is the commit to review instead: one that is not
	// published, on top of Evidence.Head.SHA. Payload is what the host pinned
	// with the request.
	Candidate string
	Payload   []byte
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

// reviewCheck reports whether v is a usable verdict about commit.
func reviewCheck(v Verdict, commit string) error {
	return reviewverdict.Validate(v, commit)
}

// reviewFullSHA matches what pins a commit exactly, as [github.Reader] requires.
var reviewFullSHA = regexp.MustCompile(`^[0-9a-f]{40}$`)

// checkHead reports whether a reply of a Reader is about pr and usable.
func checkHead(h github.Head, pr github.PullRequestID) error {
	if h.PR != pr || !reviewFullSHA.MatchString(h.SHA) || (h.State != github.StateOpen && h.State != github.StateClosed) {
		return fmt.Errorf("the reader returned an unusable head for %s", pr)
	}
	return nil
}
