package sdlc

// The draft pull request of a published topic branch. The host does the work.

import "github.com/rustyeddy/agency/workflows/sdlc/internal"

type (
	// PullConfig describes the opening of one pull request.
	PullConfig = internal.PullConfig
	// Pull is one open pull request publication.
	Pull = internal.Pull
	// PullPins is the pull request as the operator approved it.
	PullPins = internal.PullPins
	// PullHost does the work of opening a pull request.
	PullHost = internal.PullHost
	// PullOutcome is how it ended.
	PullOutcome = internal.PullOutcome
)

// The states that a call of Publish can end in.
const (
	PullApproved = internal.PublicationApproved // Nothing was sent.
	PullRecorded = internal.PullRecorded        // Opened, verified and recorded.
	PullExisting = internal.PullExisting        // Reused, and not recorded.
)

// OpenPull opens a pull request publication, saving its pins if the store has
// none. It calls no host and writes nothing to GitHub.
func OpenPull(cfg PullConfig) (*Pull, error) { return internal.OpenPull(cfg) }
