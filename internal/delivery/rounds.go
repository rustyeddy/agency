package delivery

// The durable rounds of a run: each step is saved before the coder, Git, the
// checks or the reviewer are started.

import (
	"context"
	"path/filepath"
	"strings"

	"github.com/rustyeddy/agency/engine/durable"
	"github.com/rustyeddy/agency/internal/develop"
	"github.com/rustyeddy/agency/internal/rounds"
	"github.com/rustyeddy/agency/workflows/sdlc"
)

// roundStore is where the rounds of runs are kept, below the journal.
const roundStore = "sdlc-round"

// roundName is the ID, in roundStore, of the rounds of the run.
func roundName(repoName, runID string) string {
	return "rnd-" + hashed(strings.ToLower(repoName), runID)
}

// roundRunner drives the rounds of runs whose journal is in journalDir.
type roundRunner struct{ journalDir string }

var _ develop.RoundRunner = roundRunner{}

func (r roundRunner) open(repoName, runID string, host rounds.Host) (*sdlc.Rounds, error) {
	store, err := durable.OpenStore(filepath.Join(r.journalDir, roundStore))
	if err != nil {
		return nil, err
	}
	return sdlc.OpenRounds(sdlc.RoundsConfig{Store: store, Instance: roundName(repoName, runID), Host: host})
}

// Recover finishes what an earlier session left unfinished. It makes nothing if
// the run has no saved rounds.
func (r roundRunner) Recover(ctx context.Context, p rounds.Pins, host rounds.Host) (pos rounds.Position, err error) {
	pos, err = sdlc.PeekRounds(filepath.Join(r.journalDir, roundStore), roundName(p.Repo, p.RunID))
	if err != nil || !pos.Found {
		return pos, err
	}
	w, err := r.open(p.Repo, p.RunID, host)
	if err != nil {
		return pos, err
	}
	// Deferred, so that the instance is released if the host panics.
	defer func() {
		if cerr := w.Close(); err == nil {
			err = cerr
		}
	}()
	return w.Settle(ctx, p)
}

// Run has the rounds of p go on in the session s.
func (r roundRunner) Run(ctx context.Context, p rounds.Pins, s rounds.Session, calls, checks int, host rounds.Host) (pos rounds.Position, err error) {
	w, err := r.open(p.Repo, p.RunID, host)
	if err != nil {
		return pos, err
	}
	defer func() {
		if cerr := w.Close(); err == nil {
			err = cerr
		}
	}()
	return w.Run(ctx, p, s, calls, checks)
}
