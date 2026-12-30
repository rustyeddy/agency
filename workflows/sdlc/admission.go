package sdlc

// The admission of an approved plan. The host creates the worktree.

import "github.com/rustyeddy/agency/workflows/sdlc/internal/admission"

type (
	// AdmissionConfig describes the admission of one run.
	AdmissionConfig = admission.Config
	// Admission is the open admission of a run.
	Admission = admission.Workflow
	// AdmissionPins is what an admitted run is bound to.
	AdmissionPins = admission.Pins
	// AdmissionHost creates the worktree.
	AdmissionHost = admission.Host
	// AdmissionResult is what creating came to.
	AdmissionResult = admission.Result
	// AdmissionStatus is a saved admission.
	AdmissionStatus = admission.Status
)

// AdmissionFailed is the state of an admission whose creation was refused.
const AdmissionFailed = admission.Failed

// OpenAdmission opens the admission of a run. It calls no host.
func OpenAdmission(cfg AdmissionConfig) (*Admission, error) { return admission.Open(cfg) }

// PeekAdmission reads a saved admission without opening it, and whether there is
// one. It writes nothing.
func PeekAdmission(dir, instance string) (AdmissionStatus, bool, error) {
	return admission.Peek(dir, instance)
}
