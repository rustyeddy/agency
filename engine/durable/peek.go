package durable

import (
	"errors"
	"fmt"
	"io/fs"
	"slices"

	"github.com/rustyeddy/agency/engine"
	"github.com/rustyeddy/agency/internal/journal"
)

// Saved is an instance as it is stored.
type Saved[C any] struct {
	Version string
	State   engine.State
	Data    C

	// Events are the accepted events not yet processed, oldest first.
	Events []engine.Event

	// Actions are the unfinished actions, in execution order.
	Actions []PendingAction
}

// Peek reads an instance of the store in dir without owning, creating or
// changing anything, so it can be used while another process owns it. It reports
// false if there is no such store or instance.
func Peek[C any](dir, instance string) (Saved[C], bool, error) {
	var none Saved[C]
	snap, found, err := peekSnapshot(dir, instance)
	if !found || err != nil {
		return none, false, err
	}
	data, err := decodeData[C](snap.Data)
	if err != nil {
		return none, false, err
	}
	saved := Saved[C]{Version: string(snap.Version), State: engine.State(snap.State), Data: data}
	for _, stored := range snap.Inbox {
		saved.Events = append(saved.Events, stored.event())
	}
	for _, a := range snap.Actions {
		if a.Status != statusDone {
			saved.Actions = append(saved.Actions, PendingAction{Started: a.Status == statusStarted, Waiting: a.Status == statusWaiting,
				Claim: publicClaim(a), Attempts: a.Attempts, Lost: a.Status == statusLost, Settlements: publicSettlements(a),
				ScheduledAction: scheduledAction(instance, a)})
		}
	}
	return saved, true, nil
}

// PeekFinished is [Runner.Finished] for an instance that is read as [Peek] reads
// it.
func PeekFinished(dir, instance string) ([]FinishedAction, bool, error) {
	snap, found, err := peekSnapshot(dir, instance)
	if !found || err != nil {
		return nil, false, err
	}
	return finishedActions(instance, snap.Actions), true, nil
}

// PeekCompleted says how [Runner.CompleteClaim] would answer for a finished
// action, without owning the instance: nil for the same completion with the token
// of its last claim, [ErrFinished] for another one, and [ErrClaimEnded] for
// another token or an action that is not finished.
func PeekCompleted(dir, instance, actionID, token string, c Completion) error {
	snap, _, err := peekSnapshot(dir, instance)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(snap.Actions, func(a storedAction) bool { return string(a.ID) == actionID })
	if i < 0 {
		return fmt.Errorf("%w: %q", ErrUnknownAction, actionID)
	}
	switch a := snap.Actions[i]; {
	case a.Status == statusDone && a.Digest == nil:
		return errNotOutside(actionID)
	case lastHolder(a, token):
		return again(a, completionDigest(c))
	}
	return fmt.Errorf("%w: %q", ErrClaimEnded, actionID)
}

// peekSnapshot reads the latest snapshot of an instance without owning it.
func peekSnapshot(dir, instance string) (snapshot, bool, error) {
	var none snapshot
	if err := checkInstance(instance); err != nil {
		return none, false, err
	}
	files, err := journal.OpenReadOnly(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return none, false, nil
	}
	if err != nil {
		return none, false, fmt.Errorf("durable: open store: %w", err)
	}
	record, err := files.Latest(recordKind, journalID(instance))
	if errors.Is(err, journal.ErrNotFound) {
		return none, false, nil
	}
	if err != nil {
		return none, false, fmt.Errorf("durable: load instance %q: %w", instance, err)
	}
	snap, err := decodeSnapshot(record.Payload)
	if err != nil {
		return none, false, err
	}
	return snap, true, nil
}
