package durable

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"time"
)

// Settlement is a person's decision about a lost action.
type Settlement struct {
	By      string
	Reason  string
	Time    time.Time
	Offered bool // Offered again; otherwise finished with a given outcome.
}

// Offer lets a lost action be claimed once more. It records who decided, by, and
// why, reason, neither of which may be empty, and returns only once that is
// saved. An action that is not lost gives [ErrNotLost].
//
// The claims made so far still count: if the next claim expires too, the action
// is lost again, unless Config.Attempts allows more than that. It can be offered
// any number of times. The worker that lost the claim gets [ErrClaimEnded].
//
// Once no action is lost, the runner is no longer paused by one. [Runner.Run]
// has returned by then, so the host calls it again.
//
// The package does not check who decides. The host must let only the operator
// settle an action. Offer works while an adapter is running and while the runner
// is paused for another cause.
func (r *Runner[C]) Offer(ctx context.Context, actionID, by, reason string) error {
	if err := checkDecision(by, reason); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	i, err := r.outside(actionID)
	if err != nil {
		return err
	}
	if r.snap.Actions[i].Status != statusLost {
		return fmt.Errorf("%w: %q", ErrNotLost, actionID)
	}
	next, err := r.draft()
	if err != nil {
		return err
	}
	next.Actions[i].Status = statusWaiting
	next.Actions[i].Claim = nil
	return r.commitSettlement(next, i, by, reason, true)
}

// Settle finishes a lost action with the outcome a person gives for it, as
// [Runner.Complete] would: with the same result event, evidence and digest. An
// empty result type finishes it without an event. It records who decided, by,
// and why, reason, neither of which may be empty, and returns only once that is
// saved.
//
// An action that is not lost gives [ErrNotLost], except that one finished by
// Settle accepts the same completion again without effect, whoever gives it, and
// gives [ErrFinished] for another one. The action keeps its last claim, so
// [Runner.CompleteClaim] with that token answers as for any finished action.
//
// Once no action is lost, the runner is no longer paused by one. [Runner.Run]
// has returned by then, so the host calls it again.
//
// The package does not check who decides, nor whether the machine accepts the
// result event. The host must let only the operator settle an action, and must
// check the outcome: an event that the machine ignores leaves the instance with
// nothing to do. Settle works while an adapter is running and while the runner
// is paused for another cause.
func (r *Runner[C]) Settle(ctx context.Context, actionID, by, reason string, c Completion) error {
	if err := checkDecision(by, reason); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	i, err := r.outside(actionID)
	if err != nil {
		return err
	}
	a := r.snap.Actions[i]
	digest := completionDigest(c)
	// An action that was offered again was not finished by Settle.
	if n := len(a.Settlements); a.Status == statusDone && n > 0 && !a.Settlements[n-1].Offered {
		if !bytes.Equal(a.Digest, digest) {
			return fmt.Errorf("%w: %q", ErrFinished, actionID)
		}
		return nil
	}
	if a.Status != statusLost {
		return fmt.Errorf("%w: %q", ErrNotLost, actionID)
	}
	next, err := r.draft()
	if err != nil {
		return err
	}
	next.Actions[i].Digest = digest
	r.finish(&next, i, c)
	return r.commitSettlement(next, i, by, reason, false)
}

func checkDecision(by, reason string) error {
	switch {
	case by == "":
		return errors.New("durable: empty name of who decides")
	case reason == "":
		return errors.New("durable: empty reason")
	}
	return nil
}

// commitSettlement records the decision about action i in next, saves it and
// wakes [Runner.Run]. r.mu must be held.
func (r *Runner[C]) commitSettlement(next snapshot, i int, by, reason string, offered bool) error {
	next.Actions[i].Settlements = append(next.Actions[i].Settlements,
		storedSettlement{By: text(by), Reason: text(reason), Time: r.clock.Now(), Offered: offered})
	if err := r.commit(next); err != nil {
		return err
	}
	r.notify()
	return nil
}

// publicSettlements returns a copy of the settlements of an action, or nil.
func publicSettlements(a storedAction) []Settlement {
	var out []Settlement
	for _, s := range a.Settlements {
		out = append(out, Settlement{By: string(s.By), Reason: string(s.Reason), Time: s.Time, Offered: s.Offered})
	}
	return out
}
