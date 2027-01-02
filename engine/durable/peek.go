package durable

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"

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
				Claim: publicClaim(a), Lost: a.Status == statusLost, Settlements: publicSettlements(a),
				ScheduledAction: engine.ScheduledAction{ID: string(a.ID), Target: instance, CauseID: string(a.CauseID),
					Action: engine.Action{Type: string(a.Type), Data: bytes.Clone(a.Data)}}})
		}
	}
	return saved, true, nil
}
