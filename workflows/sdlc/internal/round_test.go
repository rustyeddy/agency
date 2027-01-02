package internal

import (
	"context"
	"fmt"
	"testing"

	"github.com/rustyeddy/agency/engine/durable"
	"github.com/rustyeddy/agency/internal/rounds"
)

// failingRounds is a host whose check fails on every candidate.
type failingRounds struct{ coded int }

func (h *failingRounds) Code(_ context.Context, s rounds.Step) (rounds.Coded, error) {
	h.coded++
	return rounds.Coded{Round: s.Round, Status: rounds.Changed, Calls: s.Calls + 1,
		Intent: &rounds.Intent{Parent: s.Parent, Tree: "tree"}}, nil
}

func (h *failingRounds) Commit(_ context.Context, s rounds.Step) (rounds.Committed, error) {
	return rounds.Committed{Round: s.Round, Commit: fmt.Sprintf("commit%d", s.Round)}, nil
}

func (h *failingRounds) Validate(_ context.Context, s rounds.Step) (rounds.Validated, error) {
	return rounds.Validated{Round: s.Round, Status: rounds.Done, Commit: s.Commit, Calls: s.Calls,
		Checks: []rounds.CheckRun{{Argv: s.Pins.Checks[0], ExitCode: 1, Commit: s.Commit, Error: "failed"}}}, nil
}

func (h *failingRounds) ReconcileCode(context.Context, rounds.Step) (*rounds.Coded, error) {
	return nil, nil
}

func (h *failingRounds) ReconcileCommit(context.Context, rounds.Step) (*rounds.Committed, bool, error) {
	return nil, false, nil
}

func (h *failingRounds) ReconcileValidate(context.Context, rounds.Step) (*rounds.Validated, error) {
	return nil, nil
}

func TestBlockedRoundsGoOnWithARaisedLimit(t *testing.T) {
	store, err := durable.OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	host := &failingRounds{}
	w, err := OpenRounds(RoundsConfig{Store: store, Instance: "run", Host: host})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := w.Close(); err != nil {
			t.Error(err)
		}
	})
	pins := rounds.Pins{RunID: "run", Repo: "a/b", PlanDigest: "digest", Approver: "me", Base: "base",
		Checks: [][]string{{"check"}}, MaxFixes: 2}
	session := rounds.Session{Path: []byte("/wt"), Branch: "branch", Token: "token"}
	run := func(p rounds.Pins, round, coded int) {
		t.Helper()
		pos, err := w.Run(context.Background(), p, session, 0, 0)
		if err != nil || pos.State != rounds.Blocked || pos.Round != round || host.coded != coded {
			t.Fatalf("%+v, %d coded: %v", pos, host.coded, err)
		}
	}
	run(pins, 3, 3)
	run(pins, 3, 3) // The same limit leaves it as it is.

	more := pins
	more.MaxFixes = 3
	other := more
	other.PlanDigest = "another"
	lower := pins
	lower.MaxFixes = 1
	for name, p := range map[string]rounds.Pins{"another pin": other, "a lower limit": lower} {
		if _, err := w.Run(context.Background(), p, session, 0, 0); err == nil || host.coded != 3 {
			t.Errorf("%s: %d coded, %v", name, host.coded, err)
		}
		if _, err := w.Settle(context.Background(), p); err == nil {
			t.Errorf("%s: settled", name)
		}
	}
	run(more, 4, 4)
	// The raised limit is what is saved.
	if _, err := w.Run(context.Background(), pins, session, 0, 0); err == nil {
		t.Error("taken up with the limit of before")
	}
}
