package sdlc

// A revision of a pull request: a local commit made from selected feedback, and,
// as a separate approval, its publication. The host does the work.

import (
	"github.com/rustyeddy/agency/internal/publish"
	"github.com/rustyeddy/agency/workflows/sdlc/internal/revise"
)

type (
	// RevisionConfig describes one revision.
	RevisionConfig = revise.Config
	// Revision is one open revision.
	Revision = revise.Workflow
	// RevisionStatus describes a revision.
	RevisionStatus = revise.Status
	// RevisionRequest is a revision as the operator approved it.
	RevisionRequest = revise.Request
	// RevisionResult is what the host's revision came to.
	RevisionResult = revise.Result
	// RevisionCheck is what one check did.
	RevisionCheck = revise.Check
	// RevisionLink is one commit of a candidate with its parent.
	RevisionLink = revise.Link
	// RevisionHost does the work of a revision.
	RevisionHost = revise.Host
	// Publication is one approval to publish a revision.
	Publication = revise.Publication
	// RevisionUpdate is what a Publication approves.
	RevisionUpdate = publish.Update
	// RemoteHead is where the remote has a pull request.
	RemoteHead = revise.RemoteHead
)

// The states of a revision.
const (
	RevisionApproved   = revise.Approved
	RevisionRevising   = revise.Revising
	RevisionReady      = revise.Ready
	RevisionRejected   = revise.Rejected
	RevisionPublishing = revise.Publishing
	RevisionPublished  = revise.Published
)

// OpenRevision opens a revision, saving its request if the store has none. It
// calls no host.
func OpenRevision(cfg RevisionConfig) (*Revision, error) { return revise.Open(cfg) }

// PeekRevision reads a saved revision without opening it, and whether there is
// one. It writes nothing.
func PeekRevision(dir, instance string) (RevisionStatus, bool, error) {
	return revise.Peek(dir, instance)
}
