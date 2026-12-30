package sdlc

// The merge of an approved pull request. The host does the work.

import "github.com/rustyeddy/agency/workflows/sdlc/internal"

type (
	// MergeConfig describes the merge of one run.
	MergeConfig = internal.MergeConfig
	// Merge is the open merge of a run.
	Merge = internal.Merge
	// MergePins is the merge as the operator approved it.
	MergePins = internal.MergePins
	// MergeHost does the GitHub work of a merge.
	MergeHost = internal.MergeHost
	// MergePull is a pull request as the host read it.
	MergePull = internal.MergePull
	// MergeStatus is the saved merge of a run.
	MergeStatus = internal.MergeStatus
)

// The states of a merge.
const (
	MergeApproved = internal.MergeApproved // Nothing is under way, and nothing was sent.
	MergeReadying = internal.MergeReadying
	MergeMerging  = internal.MergeMerging
	MergeMerged   = internal.MergeMerged   // Verified as approved.
	MergeDiverged = internal.MergeDiverged // Merged, but not as approved.
)

// OpenMerge opens the merge of a run. It calls no host.
func OpenMerge(cfg MergeConfig) (*Merge, error) { return internal.OpenMerge(cfg) }

// PeekMerge reads a saved merge without opening it, and whether there is one. It
// writes nothing.
func PeekMerge(dir, instance string) (MergeStatus, bool, error) {
	return internal.PeekMerge(dir, instance)
}
