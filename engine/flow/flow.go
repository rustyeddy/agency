// Package flow defines a workflow as data: a JSON state machine whose steps
// name agents, workers and approvals. A [Definition] is validated strictly and
// compiled to an [engine.Definition]. See docs/adr/0008-external-workflows.md.
//
// Entering a state requests its one action, and the outcomes declared by the
// state are the only events it accepts in reply. The package performs no I/O,
// reads no clock and calls no model: the host executes the actions.
//
// The package does not check who sent an event. A host must accept the outcome
// of an approval only from the operator: not from an agent, a worker or any
// other source that could grant itself approval.
package flow

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"regexp"
	"slices"

	"github.com/rustyeddy/agency/engine"
	"github.com/rustyeddy/agency/internal/strictjson"
)

// Definition is a workflow as data.
type Definition struct {
	ID      string           `json:"id"`
	Version string           `json:"version"`
	Initial string           `json:"initial"`
	States  map[string]State `json:"states"`
}

// State is one state of a workflow. An end state has only End set. Any other
// state has a Do and at least one outcome in On.
type State struct {
	Do        *Do               `json:"do,omitempty"`
	On        map[string]string `json:"on,omitempty"` // Outcome to next state.
	End       bool              `json:"end,omitempty"`
	MaxVisits int               `json:"max_visits,omitempty"`
	Exhausted string            `json:"exhausted,omitempty"` // Entered instead, after MaxVisits.
}

// Do names who does the step. Exactly one of agent, worker and approval is set.
type Do struct {
	Agent    string `json:"agent,omitempty"`
	Worker   string `json:"worker,omitempty"`
	Approval string `json:"approval,omitempty"`

	// Attempts is how often a worker step may be claimed in all. Zero means that
	// it is left out: the step is never repeated automatically, as with 1.
	Attempts int `json:"attempts,omitempty"`
}

const (
	maxDefinitionBytes = 1 << 20
	maxNameBytes       = 63
)

var namePattern = regexp.MustCompile(`^[a-z][a-z0-9]*([._-][a-z0-9]+)*$`)

// Decode reads and validates a definition of at most 1 MiB. It requires one
// JSON object with no key given twice and no unknown field. A field that is
// given counts as set, even if its value is empty or null.
//
// Decode never reads more than 1 MiB from r. A definition of exactly that size
// is therefore accepted only if r has a Len method, as a [bytes.Reader] and a
// [strings.Reader] do, which then reports that nothing is left unread.
func Decode(r io.Reader) (Definition, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxDefinitionBytes))
	if err != nil {
		return Definition{}, fmt.Errorf("flow: read definition: %w", err)
	}
	if len(data) == maxDefinitionBytes {
		if l, ok := r.(interface{ Len() int }); !ok || l.Len() != 0 {
			return Definition{}, fmt.Errorf("flow: definition is, or may be, larger than %d bytes", maxDefinitionBytes)
		}
	}
	if err := strictjson.CheckObject(data); err != nil {
		return Definition{}, fmt.Errorf("flow: decode definition: %w", err)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var d Definition
	if err := dec.Decode(&d); err != nil {
		return Definition{}, fmt.Errorf("flow: decode definition: %w", err)
	}
	var written writtenDefinition
	if err := json.Unmarshal(data, &written); err != nil {
		return Definition{}, fmt.Errorf("flow: decode definition: %w", err)
	}
	if err := d.validate(written); err != nil {
		return Definition{}, err
	}
	return d, nil
}

// writtenDefinition records which fields of the states the JSON gives, which a
// [Definition] cannot tell from their zero values. A field is nil if absent.
type writtenDefinition struct {
	States map[string]writtenState `json:"states"`
}

type writtenState struct {
	Do        json.RawMessage `json:"do"`
	On        json.RawMessage `json:"on"`
	MaxVisits json.RawMessage `json:"max_visits"`
	Exhausted json.RawMessage `json:"exhausted"`
}

type writtenDo struct {
	Agent    json.RawMessage `json:"agent"`
	Worker   json.RawMessage `json:"worker"`
	Approval json.RawMessage `json:"approval"`
	Attempts json.RawMessage `json:"attempts"`
}

// Agents returns the names of the agents the steps name, sorted and without
// duplicates.
func (d Definition) Agents() []string {
	var names []string
	for _, s := range d.States {
		if s.Do != nil && s.Do.Agent != "" {
			names = append(names, s.Do.Agent)
		}
	}
	slices.Sort(names)
	return slices.Compact(names)
}

// Validate reports the first thing wrong with the definition. States and
// outcomes are checked in sorted order, so the same definition always gives the
// same error.
func (d Definition) Validate() error {
	return d.validate(writtenDefinition{})
}

// validate is Validate, which also counts the fields written in the JSON as set.
func (d Definition) validate(written writtenDefinition) error {
	if !validName(d.ID) {
		return fmt.Errorf("flow: id %q: not a valid name", d.ID)
	}
	if !validVersion(d.Version) {
		return fmt.Errorf("flow: version %q: need 1 to %d bytes of printable ASCII without spaces", d.Version, maxNameBytes)
	}
	names := slices.Sorted(maps.Keys(d.States))
	for _, name := range names {
		if err := d.validateState(name, written.States[name]); err != nil {
			return fmt.Errorf("flow: state %q%w", name, err)
		}
	}
	if _, ok := d.States[d.Initial]; !ok {
		return fmt.Errorf("flow: initial state %q is not declared", d.Initial)
	}
	if err := d.checkReachable(names); err != nil {
		return err
	}
	return d.checkCycles(names)
}

// validateState checks one state. The error continues a message that names it,
// so it begins with ": " or with ", outcome".
func (d Definition) validateState(name string, w writtenState) error {
	s := d.States[name]
	if !validName(name) {
		return errors.New(": not a valid state name")
	}
	if name == string(StateNew) {
		return errors.New(": the name is reserved")
	}
	if s.End {
		if s.Do != nil || s.On != nil || s.MaxVisits != 0 || s.Exhausted != "" ||
			w.Do != nil || w.On != nil || w.MaxVisits != nil || w.Exhausted != nil {
			return errors.New(": an end state has nothing but end")
		}
		return nil
	}

	if s.Do == nil {
		return errors.New(": no do")
	}
	var wd writtenDo
	if w.Do != nil {
		if err := json.Unmarshal(w.Do, &wd); err != nil {
			return fmt.Errorf(": do: %w", err)
		}
	}
	var set []string
	for _, f := range []struct {
		name    string
		written json.RawMessage
	}{{s.Do.Agent, wd.Agent}, {s.Do.Worker, wd.Worker}, {s.Do.Approval, wd.Approval}} {
		if f.name != "" || f.written != nil {
			set = append(set, f.name)
		}
	}
	if len(set) != 1 {
		return errors.New(": do needs exactly one of agent, worker and approval")
	}
	if !validName(set[0]) {
		return fmt.Errorf(": do names %q, which is not a valid name", set[0])
	}
	if s.Do.Attempts != 0 || wd.Attempts != nil {
		switch {
		case s.Do.Worker == "":
			return errors.New(": attempts needs a worker")
		case s.Do.Attempts < 1:
			return errors.New(": attempts is not positive")
		}
	}

	if len(s.On) == 0 {
		return errors.New(": no outcomes")
	}
	for _, outcome := range slices.Sorted(maps.Keys(s.On)) {
		switch {
		case !validName(outcome):
			return fmt.Errorf(", outcome %q: not a valid name", outcome)
		case outcome == string(EventStart) || outcome == string(engine.TimerExpired):
			return fmt.Errorf(", outcome %q: the name is reserved", outcome)
		}
		if _, ok := d.States[s.On[outcome]]; !ok {
			return fmt.Errorf(", outcome %q: target %q is not declared", outcome, s.On[outcome])
		}
	}

	switch {
	case s.MaxVisits < 0:
		return errors.New(": max_visits is negative")
	case s.MaxVisits > 0 && s.Exhausted == "":
		return errors.New(": max_visits needs exhausted")
	case s.MaxVisits == 0 && (s.Exhausted != "" || w.Exhausted != nil):
		return errors.New(": exhausted needs a positive max_visits")
	case s.Exhausted == "":
		return nil
	}
	exhausted, ok := d.States[s.Exhausted]
	if !ok {
		return fmt.Errorf(": exhausted state %q is not declared", s.Exhausted)
	}
	if exhausted.MaxVisits != 0 {
		return fmt.Errorf(": exhausted state %q has a max_visits of its own", s.Exhausted)
	}
	return nil
}

// checkReachable requires every state to be reachable from the initial one.
func (d Definition) checkReachable(names []string) error {
	seen := map[string]bool{d.Initial: true}
	queue := []string{d.Initial}
	for len(queue) > 0 {
		s := d.States[queue[0]]
		queue = queue[1:]
		next := slices.Collect(maps.Values(s.On))
		if s.Exhausted != "" {
			next = append(next, s.Exhausted)
		}
		for _, n := range next {
			if !seen[n] {
				seen[n] = true
				queue = append(queue, n)
			}
		}
	}
	for _, name := range names {
		if !seen[name] {
			return fmt.Errorf("flow: state %q: not reachable from the initial state", name)
		}
	}
	return nil
}

// checkCycles requires every cycle to go through a state with max_visits or an
// approval. It searches the graph without those states for a cycle. An outcome
// leads to its target and, if the target has max_visits, possibly to the
// target's exhausted state instead.
func (d Definition) checkCycles(names []string) error {
	bounded := func(name string) bool {
		s := d.States[name]
		return s.MaxVisits > 0 || (s.Do != nil && s.Do.Approval != "")
	}
	const visiting, done = 1, 2
	mark := make(map[string]int, len(names))
	var visit func(string) error
	visit = func(name string) error {
		mark[name] = visiting
		s := d.States[name]
		for _, outcome := range slices.Sorted(maps.Keys(s.On)) {
			target := s.On[outcome]
			next := []string{target}
			if t := d.States[target]; t.MaxVisits > 0 {
				next = append(next, t.Exhausted)
			}
			for _, n := range next {
				switch {
				case bounded(n) || mark[n] == done:
				case mark[n] == visiting:
					return fmt.Errorf("flow: state %q, outcome %q: a cycle through %q has no max_visits and no approval", name, outcome, n)
				default:
					if err := visit(n); err != nil {
						return err
					}
				}
			}
		}
		mark[name] = done
		return nil
	}
	for _, name := range names {
		if !bounded(name) && mark[name] == 0 {
			if err := visit(name); err != nil {
				return err
			}
		}
	}
	return nil
}

func validName(s string) bool {
	return len(s) <= maxNameBytes && namePattern.MatchString(s)
}

func validVersion(s string) bool {
	if len(s) == 0 || len(s) > maxNameBytes {
		return false
	}
	for i := range len(s) {
		if s[i] <= ' ' || s[i] > '~' {
			return false
		}
	}
	return true
}
