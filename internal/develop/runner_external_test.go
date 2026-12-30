package develop_test

import (
	"context"

	"github.com/rustyeddy/agency/engine/durable"
	"github.com/rustyeddy/agency/internal/develop"
	"github.com/rustyeddy/agency/internal/rounds"
	"github.com/rustyeddy/agency/workflows/sdlc"
)

func init() {
	develop.NewTestRounds = func(dir string) develop.RoundRunner { return testRounds{dir} }
}

// testRounds is as the runner of package delivery.
type testRounds struct{ dir string }

func (r testRounds) open(runID string, host rounds.Host) (*sdlc.Rounds, error) {
	store, err := durable.OpenStore(r.dir)
	if err != nil {
		return nil, err
	}
	return sdlc.OpenRounds(sdlc.RoundsConfig{Store: store, Instance: runID, Host: host})
}

func (r testRounds) Recover(ctx context.Context, p rounds.Pins, host rounds.Host) (pos rounds.Position, err error) {
	pos, err = sdlc.PeekRounds(r.dir, p.RunID)
	if err != nil || !pos.Found {
		return pos, err
	}
	w, err := r.open(p.RunID, host)
	if err != nil {
		return pos, err
	}
	defer func() {
		if cerr := w.Close(); err == nil {
			err = cerr
		}
	}()
	return w.Settle(ctx, p)
}

func (r testRounds) Run(ctx context.Context, p rounds.Pins, s rounds.Session, calls, checks int, host rounds.Host) (pos rounds.Position, err error) {
	w, err := r.open(p.RunID, host)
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
