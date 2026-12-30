// Package sdlc lets an embedded host run the durable review of a pull request.
// It only reads GitHub. A verdict is evidence about one commit, and authorizes
// neither publishing nor merging.
//
// The host opens one [Workflow] per pull request, calls
// [Workflow.RequestReview] and then [Workflow.Step] until there is no more
// work, and reads the result with [Workflow.Status].
package sdlc

import "github.com/rustyeddy/agency/workflows/sdlc/internal/review"

type (
	// Config describes the review of one pull request.
	Config = review.Config
	// Workflow is the open review of one pull request.
	Workflow = review.Workflow
	// Status describes a review.
	Status = review.Status
	// Reader reads a pull request.
	Reader = review.Reader
	// Reviewer reviews one commit.
	Reviewer = review.Reviewer
	// Input is what a Reviewer is given.
	Input = review.Input
	// Verdict is a reviewer's answer about one commit.
	Verdict = review.Verdict
	// Finding is one thing a reviewer reports.
	Finding = review.Finding
)

// The states of a review.
const (
	AwaitingReview = review.AwaitingReview
	Reviewing      = review.Reviewing
	Reviewed       = review.Reviewed
)

// The two verdicts a review can give.
const (
	VerdictApprove = review.VerdictApprove
	VerdictBlocked = review.VerdictBlocked
)

// Open opens the review of a pull request, creating it if the store has none.
// It calls neither the reader nor the reviewer.
func Open(cfg Config) (*Workflow, error) { return review.Open(cfg) }

// PeekReview reads a saved review without opening it, and whether there is one.
// It writes nothing.
func PeekReview(dir, instance string) (Status, bool, error) { return review.Peek(dir, instance) }
