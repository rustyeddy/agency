package sdlc

// The local work after a merge, and of a cleanup. The host does the work.

import "github.com/rustyeddy/agency/workflows/sdlc/internal"

type (
	// LocalConfig describes the local work of one approval.
	LocalConfig = internal.LocalConfig
	// Local is the open local work of an approval.
	Local = internal.Local
	// LocalPins is the local work as the operator approved it.
	LocalPins = internal.LocalPins
	// LocalItem is what one session of a run has left.
	LocalItem = internal.LocalItem
	// LocalHost does the steps of the local work.
	LocalHost = internal.LocalHost
	// LocalKind is what a step does.
	LocalKind = internal.LocalKind
	// LocalResult is what a step came to.
	LocalResult = internal.LocalResult
	// LocalStep is one step of the plan.
	LocalStep = internal.LocalStep
	// LocalStatus is the saved local work.
	LocalStatus = internal.LocalStatus
)

// The kinds of step.
const (
	LocalUpdate = internal.LocalUpdate // Fast-forward the checkout.
	LocalRemove = internal.LocalRemove // Remove a worktree.
	LocalDelete = internal.LocalDelete // Delete a branch.
)

// The outcomes of a step.
const (
	LocalDone      = internal.LocalDone
	LocalGone      = internal.LocalGone
	LocalSkipped   = internal.LocalSkipped
	LocalUnchanged = internal.LocalUnchanged
	LocalFailed    = internal.LocalFailed
)

// OpenLocal opens the local work of an approval. It calls no host.
func OpenLocal(cfg LocalConfig) (*Local, error) { return internal.OpenLocal(cfg) }

// PeekLocal reads saved local work without opening it, and whether there is
// some. It writes nothing.
func PeekLocal(dir, instance string) (LocalStatus, bool, error) {
	return internal.PeekLocal(dir, instance)
}
