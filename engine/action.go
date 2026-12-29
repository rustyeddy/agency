package engine

import "encoding/json"

// Action describes requested work. A [Machine] only describes actions; a
// [Runtime] executes them.
type Action struct {
	// Type names the kind of work.
	Type string

	// Data is the parameters of the work.
	Data json.RawMessage
}

// ScheduledAction is an action of a committed decision, identified so that its
// outcome can be traced.
type ScheduledAction struct {
	// ID identifies the scheduled action.
	ID string

	// Target names the instance that requested the action.
	Target string

	// CauseID is the ID of the triggering event.
	CauseID string

	// Action is the requested work.
	Action Action
}
