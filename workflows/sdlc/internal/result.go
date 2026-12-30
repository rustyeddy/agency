package internal

// What the adapters of the SDLC workflows return, and how events are read.

import (
	"encoding/json"
	"fmt"

	"github.com/rustyeddy/agency/engine"
	"github.com/rustyeddy/agency/engine/durable"
)

// newCompletion is the completion with the result event, whose data and evidence
// are payload as JSON. what names the payload if it cannot be encoded.
func newCompletion(event engine.EventType, what string, payload any) (durable.Completion, error) {
	encoded, err := json.Marshal(payload)
	if err != nil {
		return durable.Completion{}, fmt.Errorf("encode %s: %w", what, err)
	}
	return durable.Completion{Result: engine.Result{Type: event, Data: encoded}, Evidence: encoded}, nil
}

// decodeEvent returns the data of the event.
func decodeEvent[T any](e engine.Event) (T, error) {
	var v T
	if err := json.Unmarshal(e.Data, &v); err != nil {
		return v, fmt.Errorf("decode %s: %w", e.Type, err)
	}
	return v, nil
}
