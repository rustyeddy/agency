package sdlc

// The local work after a merge, and of a cleanup. The host does the work.

import "github.com/rustyeddy/agency/workflows/sdlc/internal/local"

type (
	// LocalConfig describes the local work of one approval.
	LocalConfig = local.Config
	// Local is the open local work of an approval.
	Local = local.Workflow
	// LocalPins is the local work as the operator approved it.
	LocalPins = local.Pins
	// LocalItem is what one session of a run has left.
	LocalItem = local.Item
	// LocalHost does the steps of the local work.
	LocalHost = local.Host
	// LocalKind is what a step does.
	LocalKind = local.Kind
	// LocalResult is what a step came to.
	LocalResult = local.Result
	// LocalStep is one step of the plan.
	LocalStep = local.Step
	// LocalStatus is the saved local work.
	LocalStatus = local.Status
)

// The kinds of step.
const (
	LocalUpdate = local.Update // Fast-forward the checkout.
	LocalRemove = local.Remove // Remove a worktree.
	LocalDelete = local.Delete // Delete a branch.
)

// The outcomes of a step.
const (
	LocalDone      = local.Done
	LocalGone      = local.Gone
	LocalSkipped   = local.Skipped
	LocalUnchanged = local.Unchanged
	LocalFailed    = local.Failed
)

// OpenLocal opens the local work of an approval. It calls no host.
func OpenLocal(cfg LocalConfig) (*Local, error) { return local.Open(cfg) }

// PeekLocal reads saved local work without opening it, and whether there is
// some. It writes nothing.
func PeekLocal(dir, instance string) (LocalStatus, bool, error) { return local.Peek(dir, instance) }
