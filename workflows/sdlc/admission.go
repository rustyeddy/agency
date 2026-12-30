package sdlc

// The admission of an approved plan. The host creates the worktree.

import "github.com/rustyeddy/agency/workflows/sdlc/internal"

type (
	// AdmissionConfig describes the admission of one run.
	AdmissionConfig = internal.AdmissionConfig
	// Admission is the open admission of a run.
	Admission = internal.Admission
	// AdmissionPins is what an admitted run is bound to.
	AdmissionPins = internal.AdmissionPins
	// AdmissionHost creates the worktree.
	AdmissionHost = internal.AdmissionHost
	// AdmissionResult is what creating came to.
	AdmissionResult = internal.AdmissionResult
	// AdmissionStatus is a saved admission.
	AdmissionStatus = internal.AdmissionStatus
)

// AdmissionFailed is the state of an admission whose creation was refused.
const AdmissionFailed = internal.AdmissionFailed

// OpenAdmission opens the admission of a run. It calls no host.
func OpenAdmission(cfg AdmissionConfig) (*Admission, error) { return internal.OpenAdmission(cfg) }

// PeekAdmission reads a saved admission without opening it, and whether there is
// one. It writes nothing.
func PeekAdmission(dir, instance string) (AdmissionStatus, bool, error) {
	return internal.PeekAdmission(dir, instance)
}
