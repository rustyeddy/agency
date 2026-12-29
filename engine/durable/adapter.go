package durable

import (
	"context"
	"encoding/json"

	"github.com/rustyeddy/agency/engine"
)

// Outcome is what reconciliation established about an unfinished action.
type Outcome int

const (
	// Ambiguous means the outcome cannot be established. It is the zero value,
	// and pauses the instance.
	Ambiguous Outcome = iota

	// Done means success was verified.
	Done

	// NotDone may be returned only when the action has not taken effect, no
	// earlier request can still take effect, and executing it is safe.
	NotDone
)

// Completion is the record of a finished action.
type Completion struct {
	// Result is delivered to the instance as an event. An empty Type means
	// there is no result event. An expected operational failure is a Result.
	Result engine.Result

	// Evidence shows what was done. It is saved with the action.
	Evidence json.RawMessage
}

// Reconciliation is the answer of [Adapter.Reconcile].
type Reconciliation struct {
	Outcome Outcome

	// Completion is used when Outcome is Done.
	Completion Completion
}

// Adapter performs the actions of one type and checks what became of them. The
// action ID is stable across restarts, so an adapter can use it to identify its
// own work in the external system.
//
// Both methods must return when their context is cancelled. An adapter must
// tolerate Execute being called again for an action after it reported NotDone.
type Adapter interface {
	// Execute performs the action. An expected operational failure, such as a
	// refused request, is a Result in the Completion. An error means the
	// outcome is unknown.
	Execute(context.Context, engine.ScheduledAction) (Completion, error)

	// Reconcile establishes from external evidence what became of an action
	// that was started and not recorded as finished. It performs no writes.
	Reconcile(context.Context, engine.ScheduledAction) (Reconciliation, error)
}
