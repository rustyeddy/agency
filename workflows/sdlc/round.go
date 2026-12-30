package sdlc

// The rounds of a run: coding, committing, validation and bounded fixes. The
// host does the work.

import (
	"github.com/rustyeddy/agency/internal/rounds"
	"github.com/rustyeddy/agency/workflows/sdlc/internal/round"
)

type (
	// RoundsConfig describes the rounds of one run.
	RoundsConfig = round.Config
	// Rounds is the open rounds of a run.
	Rounds = round.Workflow
)

// OpenRounds opens the rounds of a run. It calls no host.
func OpenRounds(cfg RoundsConfig) (*Rounds, error) { return round.Open(cfg) }

// PeekRounds reads the saved rounds of a run without opening them. It writes
// nothing.
func PeekRounds(dir, instance string) (rounds.Position, error) { return round.Peek(dir, instance) }
