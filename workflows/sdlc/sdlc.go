// Package sdlc lets an embedded host run the durable review of a pull request.
// It only reads GitHub. A verdict is evidence about one commit, and authorizes
// neither publishing nor merging.
//
// The host opens one [Workflow] per pull request, calls
// [Workflow.RequestReview] and then [Workflow.Step] until there is no more
// work, and reads the result with [Workflow.Status].
package sdlc

import "github.com/rustyeddy/agency/workflows/sdlc/internal"

type (
	// Config describes the review of one pull request.
	Config = internal.ReviewConfig
	// Workflow is the open review of one pull request.
	Workflow = internal.ReviewWorkflow
	// Status describes a review.
	Status = internal.ReviewStatus
	// Reader reads a pull request.
	Reader = internal.Reader
	// Reviewer reviews one commit.
	Reviewer = internal.Reviewer
	// Input is what a Reviewer is given.
	Input = internal.Input
	// Verdict is a reviewer's answer about one commit.
	Verdict = internal.Verdict
	// Finding is one thing a reviewer reports.
	Finding = internal.Finding
)

// The states of a review.
const (
	AwaitingReview = internal.AwaitingReview
	Reviewing      = internal.Reviewing
	Reviewed       = internal.Reviewed
)

// The two verdicts a review can give.
const (
	VerdictApprove = internal.VerdictApprove
	VerdictBlocked = internal.VerdictBlocked
)

// Open opens the review of a pull request, creating it if the store has none.
// It calls neither the reader nor the reviewer.
func Open(cfg Config) (*Workflow, error) { return internal.OpenReview(cfg) }

// PeekReview reads a saved review without opening it, and whether there is one.
// It writes nothing.
func PeekReview(dir, instance string) (Status, bool, error) {
	return internal.PeekReview(dir, instance)
}
