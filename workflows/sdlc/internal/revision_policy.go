package internal

// Revision is the durable revision of a pull request and the publishing of
// it: its state machine, the adapters that act through the host, and the rules
// for what may be published. It holds no git or GitHub code.

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/rustyeddy/agency/github"
	"github.com/rustyeddy/agency/internal/publish"
	"github.com/rustyeddy/agency/internal/reviewverdict"
)

// RevisionOutcomeApproved is the Outcome of a Result that may be published, if it also
// holds the evidence for that.
const RevisionOutcomeApproved = "approved"

// outcomeStale is that of a revision whose pull request did not stay at its
// parent.
const outcomeStale = "stale"

// RevisionRequest is one revision as the operator approved it.
type RevisionRequest struct {
	Number int                  `json:"number"` // Of the revisions of the run, from 1.
	RunID  string               `json:"run_id"`
	PR     github.PullRequestID `json:"pr"`
	Digest string               `json:"digest"` // What was approved.

	// PlanDigest, Approver and ApprovedAt are of the original plan's approval.
	PlanDigest string    `json:"plan_digest"`
	Approver   string    `json:"approver"`
	ApprovedAt time.Time `json:"approved_at"`

	// Parent is the head of the pull request, which the revision starts at.
	Parent   string `json:"parent"`
	Branch   string `json:"branch"`
	Worktree string `json:"worktree"`

	Comments   []github.Comment `json:"comments"`
	Amendments []string         `json:"amendments"` // Every approved one, oldest first.
	Required   [][]string       `json:"required"`   // The checks, each as its arguments.
}

// RevisionCheck is what one check did.
type RevisionCheck struct {
	Argv   []string `json:"argv"`
	Commit string   `json:"commit"`
	Passed bool     `json:"passed"`
}

// RevisionLink is one commit and its only parent.
type RevisionLink struct {
	SHA    string `json:"sha"`
	Parent string `json:"parent"`
}

// RevisionResult is what the host's revision came to.
type RevisionResult struct {
	Outcome string `json:"outcome"`
	Reason  string `json:"reason"`
	// Candidate is the local commit, which is not the head of the pull request.
	// Checks and Verdict are about it.
	Candidate string `json:"candidate"`
	// Line is the commits from the parent to the candidate, oldest first: the
	// evidence that the candidate descends from the parent.
	Line    []RevisionLink         `json:"line"`
	Checks  []RevisionCheck        `json:"checks"`
	Verdict *reviewverdict.Verdict `json:"verdict"`
}

// Publication is one approval to publish: Digest is that of Update, which says
// what is published.
type Publication struct {
	Digest string         `json:"digest"`
	Update publish.Update `json:"update"`
}

// RemoteHead is where the remote has the pull request.
type RemoteHead = github.RemoteHead

// RevisionHost does what the workflow cannot: it has no code for models, git or GitHub.
type RevisionHost interface {
	// Revise runs the coder, the checks and the review. An error means that what
	// it did is unknown; a failure that is known is a Result.
	Revise(context.Context, RevisionRequest) (RevisionResult, error)
	// Recorded returns the result of a revision that was started, if the host
	// recorded one.
	Recorded(context.Context, RevisionRequest) (RevisionResult, bool, error)
	// Head reads where the pull request is. It fails unless it is still the same
	// open pull request of the request's branch.
	Head(context.Context, RevisionRequest) (RemoteHead, error)
	// Push moves the branch from the update's Old to its New, only if it is at
	// Old. It returns nil only if this call moved it.
	Push(context.Context, RevisionRequest, Publication) error
}

var revisionFullSHA = regexp.MustCompile(`^[0-9a-f]{40}$`)

func (r RevisionRequest) validate() error {
	switch {
	case r.Number <= 0 || r.RunID == "" || r.Digest == "" || r.Branch == "" || r.Worktree == "":
		return errors.New("sdlc: an incomplete revision request")
	case r.PlanDigest == "" || r.Approver == "":
		return errors.New("sdlc: a revision needs the approval of its plan")
	case !revisionFullSHA.MatchString(r.Parent):
		return errors.New("sdlc: the parent is not a full commit SHA")
	case len(r.Comments) == 0:
		return errors.New("sdlc: a revision needs a comment")
	case len(r.Required) == 0:
		return errors.New("sdlc: a revision needs checks")
	}
	return r.PR.Validate()
}

// accept fails unless res may be published as a revision of r: an approved
// outcome, a new commit that descends from the parent, every required check
// passed on exactly that commit and an approving verdict about exactly that
// commit.
func accept(r RevisionRequest, res RevisionResult) error {
	switch {
	case res.Outcome != RevisionOutcomeApproved:
		return fmt.Errorf("the revision ended as %q: %s", res.Outcome, res.Reason)
	case !revisionFullSHA.MatchString(res.Candidate) || res.Candidate == r.Parent:
		return fmt.Errorf("the candidate %q is not a new commit", res.Candidate)
	case len(res.Checks) != len(r.Required):
		return fmt.Errorf("%d check(s) ran, but %d are required", len(res.Checks), len(r.Required))
	}
	prev := r.Parent
	for _, c := range res.Line {
		if c.Parent != prev || !revisionFullSHA.MatchString(c.SHA) || c.SHA == r.Parent {
			return fmt.Errorf("the candidate %s is not shown to descend from the parent %s", res.Candidate, r.Parent)
		}
		prev = c.SHA
	}
	if prev != res.Candidate {
		return fmt.Errorf("the candidate %s is not shown to descend from the parent %s", res.Candidate, r.Parent)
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

// approves fails unless p is an approval of publishing exactly the accepted
// candidate of r. The digest is computed here, from what is published, so that
// the approval of the revision, or of another publication, is none of it.
func approves(r RevisionRequest, res *RevisionResult, p Publication) error {
	u := p.Update
	switch {
	case res == nil:
		return errors.New("sdlc: the revision has no result")
	case p.Digest != u.Digest():
		return errors.New("sdlc: the digest is not that of the publication")
	case u.Request != r.Digest || u.Revision != r.Number || u.RunID != r.RunID || u.Pull != r.PR.Number ||
		!strings.EqualFold(u.Repo, r.PR.Repo) || u.Branch != r.Branch:
		return errors.New("sdlc: the publication is not of this revision")
	case u.Old != r.Parent || u.New != res.Candidate:
		return errors.New("sdlc: the publication is not of this revision's commits")
	}
	return nil
}
