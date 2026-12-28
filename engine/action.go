package engine

import "encoding/json"

// Action describes requested work. This package only describes actions; it
// never executes them.
type Action struct {
	// Type names the kind of work.
	Type string

	// Data is the parameters of the work.
	Data json.RawMessage
}
