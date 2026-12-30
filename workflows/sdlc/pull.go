package sdlc

// The draft pull request of a published topic branch. The host does the work.

import "github.com/rustyeddy/agency/workflows/sdlc/internal/publication"

type (
	// PullConfig describes the opening of one pull request.
	PullConfig = publication.PullConfig
	// Pull is one open pull request publication.
	Pull = publication.PullWorkflow
	// PullPins is the pull request as the operator approved it.
	PullPins = publication.PullPins
	// PullHost does the work of opening a pull request.
	PullHost = publication.PullHost
	// PullOutcome is how it ended.
	PullOutcome = publication.PullOutcome
)

// The states that a call of Publish can end in.
const (
	PullApproved = publication.Approved // Nothing was sent.
	PullRecorded = publication.Recorded // Opened, verified and recorded.
	PullExisting = publication.Existing // Reused, and not recorded.
)

// OpenPull opens a pull request publication, saving its pins if the store has
// none. It calls no host and writes nothing to GitHub.
func OpenPull(cfg PullConfig) (*Pull, error) { return publication.OpenPull(cfg) }
