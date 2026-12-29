// Package engine is an in-process state machine that an application drives.
//
// A transition table maps a current state and an event type to a destination,
// with an optional guard and an optional callback that edits an isolated copy
// of the data and describes actions. [Machine.Decide] proposes a transition
// and [Machine.Commit] installs it. A Machine alone does not deliver events or
// execute actions; a [Runtime] does both, and runs timers, in memory. The
// engine/durable package does the same for one instance with persisted state,
// so that it survives a process interruption.
//
// Guards and callbacks must be deterministic and free of I/O: they must give
// the same answer for the same inputs, and must not read the clock, generate
// random values or start goroutines. Pass such values in through the event.
package engine

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"sync/atomic"
)

// State names a state of a machine.
type State string

// Guard reports whether a transition applies to the data and event. A nil
// guard always matches.
type Guard[C any] func(C, Event) bool

// Callback edits a private working copy of the data and describes actions. A
// nil callback permits a state-only transition.
type Callback[C any] func(*C, Event) ([]Action, error)

// Transition is one row of a transition table.
type Transition[C any] struct {
	// From is the state the row applies in.
	From State

	// Event is the event type the row applies to.
	Event EventType

	// Guard further restricts the row. A nil guard always matches.
	Guard Guard[C]

	// To is the destination state.
	To State

	// Callback edits the data and describes actions. It may be nil.
	Callback Callback[C]
}

type rowKey struct {
	from  State
	event EventType
}

// Definition is a transition table and the function that copies its data. It
// is immutable after construction and safe to share between machines. Create
// one with [NewDefinition].
type Definition[C any] struct {
	table []Transition[C]
	index map[rowKey][]Transition[C]
	clone func(C) C
}

// Machine is one instance of a definition: its state, data and revision.
// Create one with [Definition.New].
//
// A Machine is not safe for concurrent use; its owner serializes calls.
// Separate machines of one definition are independent.
type Machine[C any] struct {
	def      *Definition[C]
	state    State
	data     C
	revision uint64
	attached atomic.Bool // set once a Runtime owns the machine
}

// Snapshot is a copy of a machine at one revision.
type Snapshot[C any] struct {
	// State is the current state.
	State State

	// Data is a copy of the current data.
	Data C

	// Revision counts the committed decisions.
	Revision uint64
}

// Decision is the result of [Machine.Decide]. Pass it to [Machine.Commit] on
// the machine that produced it to install it.
type Decision[C any] struct {
	// Handled reports whether a transition matched the event.
	Handled bool

	// From is the state the decision was made in.
	From State

	// To is the destination state. Commit takes the destination from the
	// table, so changing this field has no effect.
	To State

	// Data is the edited copy of the data.
	Data C

	// Actions describes the work the callback requested.
	Actions []Action

	// BaseRevision is the revision the decision was made against.
	BaseRevision uint64

	// Set only on handled decisions, and checked by Commit.
	machine  *Machine[C]
	to       State
	revision uint64
}

var (
	// ErrStaleRevision reports a revision that is no longer current.
	ErrStaleRevision = errors.New("engine: stale revision")

	// ErrAmbiguous reports that more than one transition matched an event.
	ErrAmbiguous = errors.New("engine: ambiguous transition")

	// ErrInvalidDecision reports a decision that the machine cannot commit:
	// an unhandled or zero decision, or one made by another machine.
	ErrInvalidDecision = errors.New("engine: invalid decision")
)

// NewDefinition builds a definition from a transition table. It copies the
// slice. It returns an error if clone is nil or a row has an empty From,
// Event or To. Rows may share a From and Event; their guards must be mutually
// exclusive, and [Machine.Decide] reports an overlap.
//
// clone must return data that shares no mutable memory (maps, slices or
// pointers) with its input. The isolation this package provides depends on it.
func NewDefinition[C any](clone func(C) C, transitions []Transition[C]) (*Definition[C], error) {
	if clone == nil {
		return nil, errors.New("engine: nil clone function")
	}
	d := &Definition[C]{
		table: slices.Clone(transitions),
		index: make(map[rowKey][]Transition[C]),
		clone: clone,
	}
	for i, t := range d.table {
		if t.From == "" || t.Event == "" || t.To == "" {
			return nil, fmt.Errorf("engine: transition %d: empty From, Event or To (from %q, event %q, to %q)", i, t.From, t.Event, t.To)
		}
		k := rowKey{t.From, t.Event}
		d.index[k] = append(d.index[k], t)
	}
	return d, nil
}

// Transitions returns a copy of the table in declared order, for inspection.
// Changing it does not affect the definition.
func (d *Definition[C]) Transitions() []Transition[C] {
	return slices.Clone(d.table)
}

// New returns a machine in the given state, at revision 0, holding a clone of
// data.
func (d *Definition[C]) New(state State, data C) *Machine[C] {
	return &Machine[C]{def: d, state: state, data: d.clone(data)}
}

// Restore returns a machine in the given state, at the given revision, holding
// a clone of data. It is for resuming an instance that was saved earlier.
func (d *Definition[C]) Restore(state State, data C, revision uint64) *Machine[C] {
	return &Machine[C]{def: d, state: state, data: d.clone(data), revision: revision}
}

// Snapshot returns the current state and revision and a clone of the data.
func (m *Machine[C]) Snapshot() Snapshot[C] {
	return Snapshot[C]{State: m.state, Data: m.def.clone(m.data), Revision: m.revision}
}

// Decide selects the transition for an event and runs its callback on a copy
// of the data. It never changes the machine and never executes actions.
//
// revision must be the current revision, otherwise Decide returns
// [ErrStaleRevision] without calling any guard or callback. Every guard for
// the current state and event type is evaluated. If none match, the decision
// has Handled false and the error is nil. If more than one matches, Decide
// returns [ErrAmbiguous] and calls no callback. A callback error is returned
// wrapped. The decision is zero whenever the error is not nil.
func (m *Machine[C]) Decide(e Event, revision uint64) (Decision[C], error) {
	var zero Decision[C]
	if revision != m.revision {
		return zero, fmt.Errorf("%w: got %d, current %d (state %q, event %q)", ErrStaleRevision, revision, m.revision, m.state, e.Type)
	}

	var matches []Transition[C]
	for _, t := range m.def.index[rowKey{m.state, e.Type}] {
		if t.Guard == nil || t.Guard(m.def.clone(m.data), copyEvent(e)) {
			matches = append(matches, t)
		}
	}
	if len(matches) == 0 {
		return Decision[C]{From: m.state, BaseRevision: revision}, nil
	}
	if len(matches) > 1 {
		return zero, fmt.Errorf("%w: %d matches (state %q, event %q)", ErrAmbiguous, len(matches), m.state, e.Type)
	}

	t := matches[0]
	data := m.def.clone(m.data)
	var actions []Action
	if t.Callback != nil {
		var err error
		actions, err = t.Callback(&data, copyEvent(e))
		if err != nil {
			return zero, fmt.Errorf("engine: callback (state %q, event %q): %w", m.state, e.Type, err)
		}
	}
	return Decision[C]{
		Handled:      true,
		From:         m.state,
		To:           t.To,
		Data:         data,
		Actions:      copyActions(actions),
		BaseRevision: revision,
		machine:      m,
		to:           t.To,
		revision:     revision,
	}, nil
}

// Commit installs a decision: the destination from the table, a clone of the
// decision's data and the next revision. A self-transition also advances the
// revision. It never executes actions.
//
// It returns [ErrInvalidDecision] if the decision is unhandled, zero or made
// by another machine, and [ErrStaleRevision] if another decision has been
// committed since it was made. On error the machine is unchanged.
func (m *Machine[C]) Commit(d Decision[C]) error {
	if !d.Handled || d.machine != m {
		return fmt.Errorf("%w (state %q, revision %d)", ErrInvalidDecision, m.state, m.revision)
	}
	if d.revision != m.revision {
		return fmt.Errorf("%w: decision made at %d, current %d (state %q)", ErrStaleRevision, d.revision, m.revision, m.state)
	}
	data := m.def.clone(d.Data)
	m.state = d.to
	m.data = data
	m.revision++
	return nil
}

func copyEvent(e Event) Event {
	e.Data = bytes.Clone(e.Data)
	return e
}

func copyActions(actions []Action) []Action {
	out := slices.Clone(actions)
	for i := range out {
		out[i].Data = bytes.Clone(out[i].Data)
	}
	return out
}
