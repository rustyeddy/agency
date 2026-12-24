package develop

import (
	"errors"

	"github.com/rustyeddy/agency/internal/llm"
)

// errFinal is matched by an error that ends a run for good: it is evidence that
// the result cannot be trusted, or that doing the step again must give the same
// answer. It is marked where that evidence is seen. Every other error may be
// temporary, and so may one met while looking for the evidence.
var errFinal = errors.New("final")

// finalError marks an error as final without changing what it says.
type finalError struct{ error }

func (e finalError) Is(target error) bool { return target == errFinal }
func (e finalError) Unwrap() error        { return e.error }

func final(err error) error { return finalError{err} }

// isFinal reports whether err ends a run for good. A plan provider's refusal on
// billing or tool policy does, unless it says that it may pass.
func isFinal(err error) bool {
	return errors.Is(err, errFinal) || errors.Is(err, llm.ErrRefused) && !errors.Is(err, llm.ErrMayPass)
}
