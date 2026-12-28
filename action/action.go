// Package action describes work to be done. An action is only a description:
// nothing in this package executes it.
package action

import "encoding/json"

// Action requests work.
type Action struct {
	// Type names the kind of work.
	Type string
	// Data holds the parameters of the work.
	Data json.RawMessage
}
