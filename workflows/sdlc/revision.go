package sdlc

// A revision of a pull request: a local commit made from selected feedback, and,
// as a separate approval, its publication. The host does the work.

import (
	"github.com/rustyeddy/agency/internal/publish"
	"github.com/rustyeddy/agency/workflows/sdlc/internal"
)

type (
	// RevisionConfig describes one revision.
	RevisionConfig = internal.RevisionConfig
	// Revision is one open revision.
	Revision = internal.Revision
	// RevisionStatus describes a revision.
	RevisionStatus = internal.RevisionStatus
	// RevisionRequest is a revision as the operator approved it.
	RevisionRequest = internal.RevisionRequest
	// RevisionResult is what the host's revision came to.
	RevisionResult = internal.RevisionResult
	// RevisionCheck is what one check did.
	RevisionCheck = internal.RevisionCheck
	// RevisionLink is one commit of a candidate with its parent.
	RevisionLink = internal.RevisionLink
	// RevisionHost does the work of a revision.
	RevisionHost = internal.RevisionHost
	// Publication is one approval to publish a revision.
	Publication = internal.Publication
	// RevisionUpdate is what a Publication approves.
	RevisionUpdate = publish.Update
	// RemoteHead is where the remote has a pull request.
	RemoteHead = internal.RemoteHead
)

// The states of a revision.
const (
	RevisionApproved   = internal.RevisionApproved
	RevisionRevising   = internal.RevisionRevising
	RevisionReady      = internal.RevisionReady
	RevisionRejected   = internal.RevisionRejected
	RevisionPublishing = internal.RevisionPublishing
	RevisionPublished  = internal.RevisionPublished
)

// OpenRevision opens a revision, saving its request if the store has none. It
// calls no host.
func OpenRevision(cfg RevisionConfig) (*Revision, error) { return internal.OpenRevision(cfg) }

// PeekRevision reads a saved revision without opening it, and whether there is
// one. It writes nothing.
func PeekRevision(dir, instance string) (RevisionStatus, bool, error) {
	return internal.PeekRevision(dir, instance)
}
