// Package revise is the durable revision of a pull request and the publishing of
// it: its state machine, the adapters that act through the host, and the rules
// for what may be published. It holds no git or GitHub code.
package revise

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"

	"github.com/rustyeddy/agency/github"
	"github.com/rustyeddy/agency/internal/reviewverdict"
)

// OutcomeApproved is the Outcome of a Result that may be published, if it also
// holds the evidence for that.
const OutcomeApproved = "approved"

// Request is one revision as the operator approved it.
type Request struct {
	Number int                  `json:"number"` // Of the revisions of the run, from 1.
	RunID  string               `json:"run_id"`
	PR     github.PullRequestID `json:"pr"`
	Digest string               `json:"digest"` // What was approved.

	// Parent is the head of the pull request, which the revision starts at.
	Parent   string `json:"parent"`
	Branch   string `json:"branch"`
	Worktree string `json:"worktree"`

	Comments   []github.Comment `json:"comments"`
	Amendments []string         `json:"amendments"` // Every approved one, oldest first.
	Required   [][]string       `json:"required"`   // The checks, each as its arguments.
}

// Check is what one check did.
type Check struct {
	Argv   []string `json:"argv"`
	Commit string   `json:"commit"`
	Passed bool     `json:"passed"`
}

// Result is what the host's revision came to.
type Result struct {
	Outcome string `json:"outcome"`
	Reason  string `json:"reason"`
	// Candidate is the local commit, which is not the head of the pull request.
	// Checks and Verdict are about it.
	Candidate string                 `json:"candidate"`
	Checks    []Check                `json:"checks"`
	Verdict   *reviewverdict.Verdict `json:"verdict"`
}

// Publication is one approval to publish: move the pull request's branch from
// Old to New.
type Publication struct {
	Digest string `json:"digest"`
	Old    string `json:"old"`
	New    string `json:"new"`
}

// RemoteHead is where the remote has the pull request: its branch and, which can
// lag behind, the pull request itself.
type RemoteHead struct {
	Branch      string
	PullRequest string
}

// at reports whether both are at sha.
func (h RemoteHead) at(sha string) bool { return h.Branch == sha && h.PullRequest == sha }

// Host does what the workflow cannot: it has no code for models, git or GitHub.
type Host interface {
	// Revise runs the coder, the checks and the review. An error means that what
	// it did is unknown; a failure that is known is a Result.
	Revise(context.Context, Request) (Result, error)
	// Recorded returns the result of a revision that was started, if the host
	// recorded one.
	Recorded(context.Context, Request) (Result, bool, error)
	// Head reads where the pull request is. It fails unless it is still the same
	// open pull request of the request's branch.
	Head(context.Context, Request) (RemoteHead, error)
	// Push moves the branch from Old to New, only if it is at Old.
	Push(context.Context, Request, Publication) error
}

var fullSHA = regexp.MustCompile(`^[0-9a-f]{40}$`)

func (r Request) validate() error {
	switch {
	case r.Number <= 0 || r.RunID == "" || r.Digest == "" || r.Branch == "" || r.Worktree == "":
		return errors.New("sdlc: an incomplete revision request")
	case !fullSHA.MatchString(r.Parent):
		return errors.New("sdlc: the parent is not a full commit SHA")
	case len(r.Comments) == 0:
		return errors.New("sdlc: a revision needs a comment")
	case len(r.Required) == 0:
		return errors.New("sdlc: a revision needs checks")
	}
	return r.PR.Validate()
}

// accept fails unless res may be published as a revision of r: an approved
// outcome, a new commit, every required check passed on exactly that commit and
// an approving verdict about exactly that commit.
func accept(r Request, res Result) error {
	switch {
	case res.Outcome != OutcomeApproved:
		return fmt.Errorf("the revision ended as %q: %s", res.Outcome, res.Reason)
	case !fullSHA.MatchString(res.Candidate) || res.Candidate == r.Parent:
		return fmt.Errorf("the candidate %q is not a new commit", res.Candidate)
	case len(res.Checks) != len(r.Required):
		return fmt.Errorf("%d check(s) ran, but %d are required", len(res.Checks), len(r.Required))
	}
	for i, c := range res.Checks {
		switch {
		case !slices.Equal(c.Argv, r.Required[i]):
			return fmt.Errorf("check %d ran %q, but %q is required", i+1, c.Argv, r.Required[i])
		case !c.Passed:
			return fmt.Errorf("check %q did not pass", c.Argv)
		case c.Commit != res.Candidate:
			return fmt.Errorf("check %q ran on another commit", c.Argv)
		}
	}
	if res.Verdict == nil {
		return errors.New("the candidate has no review")
	}
	if err := reviewverdict.Validate(*res.Verdict, res.Candidate); err != nil {
		return err
	}
	if res.Verdict.Verdict != reviewverdict.Approve {
		return fmt.Errorf("the review's verdict is %q", res.Verdict.Verdict)
	}
	return nil
}
