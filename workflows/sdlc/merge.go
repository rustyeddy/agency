package sdlc

// The merge of an approved pull request. The host does the work.

import "github.com/rustyeddy/agency/workflows/sdlc/internal/merge"

type (
	// MergeConfig describes the merge of one run.
	MergeConfig = merge.Config
	// Merge is the open merge of a run.
	Merge = merge.Workflow
	// MergePins is the merge as the operator approved it.
	MergePins = merge.Pins
	// MergeHost does the GitHub work of a merge.
	MergeHost = merge.Host
	// MergePull is a pull request as the host read it.
	MergePull = merge.Pull
	// MergeStatus is the saved merge of a run.
	MergeStatus = merge.Status
)

// The states of a merge.
const (
	MergeApproved = merge.Approved // Nothing is under way, and nothing was sent.
	MergeReadying = merge.Readying
	MergeMerging  = merge.Merging
	MergeMerged   = merge.Merged   // Verified as approved.
	MergeDiverged = merge.Diverged // Merged, but not as approved.
)

// OpenMerge opens the merge of a run. It calls no host.
func OpenMerge(cfg MergeConfig) (*Merge, error) { return merge.Open(cfg) }

// PeekMerge reads a saved merge without opening it, and whether there is one. It
// writes nothing.
func PeekMerge(dir, instance string) (MergeStatus, bool, error) { return merge.Peek(dir, instance) }
