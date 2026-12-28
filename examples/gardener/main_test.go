package main

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/rustyeddy/agency/engine"
)

func TestCycles(t *testing.T) {
	for _, tc := range []struct {
		name   string
		events []engine.Event
		want   []string
	}{
		{"normal", normalCycle(), nil},
		{"ineffective", ineffectiveCycle(), []string{"watering_ineffective"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), timeout)
			defer cancel()

			actions, err := runCycle(ctx, tc.events)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, a := range actions {
				got = append(got, a.Type)
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("actions = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestMalformedEvent(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), timeout)
	defer cancel()

	// Had the bad reading been skipped, the elapsed event would raise an alert.
	events := ineffectiveCycle()
	events[2].Data = json.RawMessage(`{"percent":"wet"}`)

	actions, err := runCycle(ctx, events)
	if err == nil || !strings.Contains(err.Error(), "malformed soil.moisture payload") {
		t.Fatalf("error = %v, want a malformed payload error", err)
	}
	if len(actions) != 0 {
		t.Fatalf("actions = %v, want none", actions)
	}
}
