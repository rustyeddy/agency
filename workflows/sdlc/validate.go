package sdlc

// The validation of a committed candidate. The host runs the checks and the
// review.

import "github.com/rustyeddy/agency/workflows/sdlc/internal/validate"

type (
	// ValidationConfig describes one validation.
	ValidationConfig = validate.Config
	// Validation is an open validation.
	Validation = validate.Workflow
	// ValidationPins is what a validation is bound to.
	ValidationPins = validate.Pins
	// ValidationCheck is one pinned command.
	ValidationCheck = validate.Check
	// ValidationHost runs the checks and the review.
	ValidationHost = validate.Host
	// ValidationCheckRun is what one check did.
	ValidationCheckRun = validate.CheckRun
	// ValidationCheckResult is what the checks did.
	ValidationCheckResult = validate.CheckResult
	// ValidationReviewResult is what the review came to.
	ValidationReviewResult = validate.ReviewResult
	// ValidationStatus is a saved validation.
	ValidationStatus = validate.Status
)

// The final states of a validation.
const (
	ValidationChecksFailed = validate.ChecksFailed
	ValidationBlocked      = validate.Blocked
	ValidationApproved     = validate.Approved
)

// OpenValidation opens a validation. It calls no host.
func OpenValidation(cfg ValidationConfig) (*Validation, error) { return validate.Open(cfg) }

// PeekValidation reads a saved validation without opening it, and whether there
// is one. It writes nothing.
func PeekValidation(dir, instance string) (ValidationStatus, bool, error) {
	return validate.Peek(dir, instance)
}
