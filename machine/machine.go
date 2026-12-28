// Package machine is an in-memory state machine with staged decisions.
//
// A transition table maps a current state and an event type to a destination,
// with an optional guard and callback. [Machine.Decide] proposes a transition
// without changing the machine, and [Machine.Commit] installs it. The package
// only describes actions; it never executes them.
//
// Guards and callbacks must be deterministic and free of I/O: the same inputs
// give the same answer, and they do not read the clock, generate random values
// or start goroutines. Supply such values through the event.
package machine

import (
	"bytes"
	"errors"
	"fmt"
	"slices"

	"github.com/rustyeddy/agency/action"
	"github.com/rustyeddy/agency/event"
)

var (
	// ErrStaleRevision reports a revision that is no longer the current one.
	ErrStaleRevision = errors.New("machine: stale revision")
	// ErrAmbiguous reports that more than one transition matched an event.
	ErrAmbiguous = errors.New("machine: ambiguous transition")
	// ErrInvalidDecision reports a decision that the machine cannot commit.
	ErrInvalidDecision = errors.New("machine: invalid decision")
)

// State names a state of a machine.
type State string

// Guard reports whether a transition applies to the data and event. A nil
// guard always matches.
type Guard[C any] func(C, event.Event) bool

// Callback edits a private copy of the data and describes the actions of a
// transition. A nil callback permits a state-only transition.
type Callback[C any] func(*C, event.Event) ([]action.Action, error)

// Transition is one row of a transition table.
type Transition[C any] struct {
	// From is the state the row applies to.
	From State
	// Event is the event type the row applies to.
	Event event.Type
	// Guard further limits when the row applies. It may be nil.
	Guard Guard[C]
	// To is the destination state.
	To State
	// Callback edits the data and describes actions. It may be nil.
	Callback Callback[C]
}

// key indexes the transition table.
type key struct {
	from  State
	event event.Type
}

// Definition is a transition table and the way to copy its data. It is
// immutable after construction and safe to share between machines.
type Definition[C any] struct {
	table []Transition[C]
	index map[key][]Transition[C]
	clone func(C) C
}

// NewDefinition builds a definition from a copy of transitions. Every row
// needs a From state, an Event type and a To state. Rows may share a From state
// and Event type; their guards must be mutually exclusive, which
// [Machine.Decide] checks.
//
// clone must return data that shares no mutable memory (maps, slices,
// pointers) with its input. Isolation of a machine's data depends on this.
func NewDefinition[C any](clone func(C) C, transitions []Transition[C]) (*Definition[C], error) {
	if clone == nil {
		return nil, errors.New("machine: clone is nil")
	}
	d := &Definition[C]{
		table: slices.Clone(transitions),
		index: make(map[key][]Transition[C]),
		clone: clone,
	}
	for i, t := range d.table {
		if t.From == "" || t.Event == "" || t.To == "" {
			return nil, fmt.Errorf("machine: transition %d: From %q, Event %q and To %q must not be empty", i, t.From, t.Event, t.To)
		}
		k := key{t.From, t.Event}
		d.index[k] = append(d.index[k], t)
	}
	return d, nil
}

// Transitions returns a copy of the table in declared order, for inspection.
func (d *Definition[C]) Transitions() []Transition[C] {
	return slices.Clone(d.table)
}

// New returns a machine in the given state, holding a clone of data, at
// revision 0.
func (d *Definition[C]) New(state State, data C) *Machine[C] {
	return &Machine[C]{def: d, state: state, data: d.clone(data)}
}

// Machine is one instance of a definition. It is not safe for concurrent use;
// the owner serializes calls. Separate machines are independent.
type Machine[C any] struct {
	def      *Definition[C]
	state    State
	data     C
	revision uint64
}

// Snapshot is a copy of a machine at one revision.
type Snapshot[C any] struct {
	// State is the current state.
	State State
	// Data is a clone of the machine's data.
	Data C
	// Revision counts the decisions committed so far.
	Revision uint64
}

// Decision is a proposed transition. It changes nothing until it is committed.
type Decision[C any] struct {
	// Handled reports whether a transition matched the event.
	Handled bool
	// From is the state the decision was made in.
	From State
	// To is the destination from the table. Editing it does not change what is
	// committed.
	To State
	// Data is the edited copy of the data that a commit installs.
	Data C
	// Actions describes the work of the transition.
	Actions []action.Action
	// BaseRevision is the revision the decision was made at. Editing it does
	// not make a stale decision current.
	BaseRevision uint64

	machine  *Machine[C]
	to       State
	revision uint64
}

// Snapshot returns a copy of the machine's state, data and revision.
func (m *Machine[C]) Snapshot() Snapshot[C] {
	return Snapshot[C]{State: m.state, Data: m.def.clone(m.data), Revision: m.revision}
}

// Decide proposes the transition for e at the given revision, without changing
// the machine.
//
// It returns [ErrStaleRevision], calling no guard or callback, if revision is
// not current. Otherwise it evaluates every guard of the rows for the current
// state and event type. If none matches, the decision has Handled false and the
// error is nil. If more than one matches, it returns [ErrAmbiguous]. If one
// matches, its callback runs on a copy of the data; a callback error is
// returned wrapped, with a zero decision.
func (m *Machine[C]) Decide(e event.Event, revision uint64) (Decision[C], error) {
	var zero Decision[C]
	if revision != m.revision {
		return zero, fmt.Errorf("%w: decide at revision %d, current revision %d", ErrStaleRevision, revision, m.revision)
	}

	var match Transition[C]
	matches := 0
	for _, t := range m.def.index[key{m.state, e.Type}] {
		if t.Guard == nil || t.Guard(m.def.clone(m.data), copyEvent(e)) {
			match = t
			matches++
		}
	}
	switch {
	case matches == 0:
		return Decision[C]{From: m.state, BaseRevision: m.revision}, nil
	case matches > 1:
		return zero, fmt.Errorf("%w: %d transitions match state %q, event %q", ErrAmbiguous, matches, m.state, e.Type)
	}

	data := m.def.clone(m.data)
	var actions []action.Action
	if match.Callback != nil {
		var err error
		actions, err = match.Callback(&data, copyEvent(e))
		if err != nil {
			return zero, fmt.Errorf("machine: callback for state %q, event %q: %w", m.state, e.Type, err)
		}
	}
	return Decision[C]{
		Handled:      true,
		From:         m.state,
		To:           match.To,
		Data:         data,
		Actions:      copyActions(actions),
		BaseRevision: m.revision,
		machine:      m,
		to:           match.To,
		revision:     m.revision,
	}, nil
}

// Commit installs the destination state and a clone of the data of d, and
// increments the revision. A self-transition increments it too.
//
// It returns [ErrInvalidDecision] if d is unhandled, zero or was produced by
// another machine, and [ErrStaleRevision] if the machine has moved on since d
// was made. On an error the machine is unchanged.
func (m *Machine[C]) Commit(d Decision[C]) error {
	if !d.Handled || d.machine != m {
		return fmt.Errorf("%w: state %q, revision %d", ErrInvalidDecision, m.state, m.revision)
	}
	if d.revision != m.revision {
		return fmt.Errorf("%w: decision made at revision %d, current revision %d", ErrStaleRevision, d.revision, m.revision)
	}
	data := m.def.clone(d.Data)
	m.state, m.data = d.to, data
	m.revision++
	return nil
}

// copyEvent returns e with its own copy of the message bytes.
func copyEvent(e event.Event) event.Event {
	e.Data = bytes.Clone(e.Data)
	return e
}

// copyActions returns a copy of actions that shares no memory with it.
func copyActions(actions []action.Action) []action.Action {
	out := slices.Clone(actions)
	for i := range out {
		out[i].Data = bytes.Clone(out[i].Data)
	}
	return out
}
