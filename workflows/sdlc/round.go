package sdlc

// The rounds of a run: coding, committing, validation and bounded fixes. The
// host does the work.

import (
	"github.com/rustyeddy/agency/internal/rounds"
	"github.com/rustyeddy/agency/workflows/sdlc/internal"
)

type (
	// RoundsConfig describes the rounds of one run.
	RoundsConfig = internal.RoundsConfig
	// Rounds is the open rounds of a run.
	Rounds = internal.Rounds
)

// OpenRounds opens the rounds of a run. It calls no host.
func OpenRounds(cfg RoundsConfig) (*Rounds, error) { return internal.OpenRounds(cfg) }

// PeekRounds reads the saved rounds of a run without opening them. It writes
// nothing.
func PeekRounds(dir, instance string) (rounds.Position, error) {
	return internal.PeekRounds(dir, instance)
}
