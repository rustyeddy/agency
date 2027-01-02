package flowrun

import "errors"

// ErrRefused reports that something was refused by the rules: a bundle that
// cannot be read or may not be registered, or a run that cannot be prepared. It
// is not matched by errors of the journal or of a canceled context.
var ErrRefused = errors.New("refused")

// refusal is an error that also matches ErrRefused. Its text and what else it
// matches are those of the error.
type refusal struct{ err error }

func (r refusal) Error() string        { return r.err.Error() }
func (r refusal) Unwrap() error        { return r.err }
func (r refusal) Is(target error) bool { return target == ErrRefused }

func refuse(err error) error {
	if err == nil {
		return nil
	}
	return refusal{err}
}
