// Package result makes what the adapters of the SDLC workflows return.
package result

import (
	"encoding/json"
	"fmt"

	"github.com/rustyeddy/agency/engine"
	"github.com/rustyeddy/agency/engine/durable"
)

// Completion is the completion with the result event, whose data and evidence
// are payload as JSON. what names the payload if it cannot be encoded.
func Completion(event engine.EventType, what string, payload any) (durable.Completion, error) {
	encoded, err := json.Marshal(payload)
	if err != nil {
		return durable.Completion{}, fmt.Errorf("encode %s: %w", what, err)
	}
	return durable.Completion{Result: engine.Result{Type: event, Data: encoded}, Evidence: encoded}, nil
}

// Decode returns the data of the event.
func Decode[T any](e engine.Event) (T, error) {
	var v T
	if err := json.Unmarshal(e.Data, &v); err != nil {
		return v, fmt.Errorf("decode %s: %w", e.Type, err)
	}
	return v, nil
}
