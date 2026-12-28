// Package event defines the envelope of an event: a fact that a state machine
// or another consumer reacts to.
package event

import (
	"encoding/json"
	"time"
)

// Type names a kind of event.
type Type string

// Event records a fact. The envelope carries routing and history, and Data
// carries the message specific to the event type.
type Event struct {
	// ID identifies the event. A producer reuses it on redelivery.
	ID string
	// Type names the kind of event.
	Type Type
	// Source names the producer of the event.
	Source string
	// Target names the instance the event is addressed to.
	Target string
	// Timestamp is the time the event occurred.
	Timestamp time.Time
	// CauseID is the ID of the action or event that caused this one. It may be
	// empty.
	CauseID string
	// Data is the message of the event.
	Data json.RawMessage
}
