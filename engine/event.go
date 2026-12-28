package engine

import (
	"encoding/json"
	"time"
)

// EventType names a kind of event. Transitions are selected by it.
type EventType string

// Event records a fact. The envelope carries routing and history, and Data
// carries the message specific to the event type.
type Event struct {
	// ID identifies the event. The producer assigns it.
	ID string

	// Type is the kind of event.
	Type EventType

	// Source names what produced the event.
	Source string

	// Target names the instance the event is for.
	Target string

	// Timestamp records when the event occurred.
	Timestamp time.Time

	// CauseID identifies what caused the event. It may be empty.
	CauseID string

	// Data is the payload of the event.
	Data json.RawMessage
}
