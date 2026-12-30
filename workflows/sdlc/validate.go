package sdlc

// The validation of a committed candidate. The host runs the checks and the
// review.

import "github.com/rustyeddy/agency/workflows/sdlc/internal"

type (
	// ValidationConfig describes one validation.
	ValidationConfig = internal.ValidationConfig
	// Validation is an open validation.
	Validation = internal.Validation
	// ValidationPins is what a validation is bound to.
	ValidationPins = internal.ValidationPins
	// ValidationCheck is one pinned command.
	ValidationCheck = internal.ValidationCheck
	// ValidationHost runs the checks and the review.
	ValidationHost = internal.ValidationHost
	// ValidationCheckRun is what one check did.
	ValidationCheckRun = internal.ValidationCheckRun
	// ValidationCheckResult is what the checks did.
	ValidationCheckResult = internal.ValidationCheckResult
	// ValidationReviewResult is what the review came to.
	ValidationReviewResult = internal.ValidationReviewResult
	// ValidationStatus is a saved validation.
	ValidationStatus = internal.ValidationStatus
)

// The final states of a validation.
const (
	ValidationChecksFailed = internal.ValidationChecksFailed
	ValidationBlocked      = internal.ValidationBlocked
	ValidationApproved     = internal.ValidationApproved
)

// OpenValidation opens a validation. It calls no host.
func OpenValidation(cfg ValidationConfig) (*Validation, error) { return internal.OpenValidation(cfg) }

// PeekValidation reads a saved validation without opening it, and whether there
// is one. It writes nothing.
func PeekValidation(dir, instance string) (ValidationStatus, bool, error) {
	return internal.PeekValidation(dir, instance)
}
