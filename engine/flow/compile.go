package flow

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"slices"

	"github.com/rustyeddy/agency/engine"
)

const (
	// StateNew is the state to create an instance in.
	StateNew engine.State = "new"
	// EventStart moves a new instance to the initial state. Its data, if any,
	// is the input of the instance.
	EventStart engine.EventType = "start"

	// The action types, one for each field of [Do].
	ActionAgent    = "agent"
	ActionWorker   = "worker"
	ActionApproval = "approval"
)

// Data is the data of an instance. It round-trips through encoding/json.
type Data struct {
	Step    uint64                     `json:"step"`              // Counts the states entered.
	Visits  map[string]int             `json:"visits,omitempty"`  // Entries, by state.
	Input   json.RawMessage            `json:"input,omitempty"`   // Given with EventStart.
	Outputs map[string]json.RawMessage `json:"outputs,omitempty"` // Latest, by state.
}

// Request is the Data of an action.
type Request struct {
	Name     string                     `json:"name"` // Of the agent, worker or approval.
	State    string                     `json:"state"`
	Step     uint64                     `json:"step"`
	Outcomes []string                   `json:"outcomes"` // Sorted.
	Input    json.RawMessage            `json:"input,omitempty"`
	Outputs  map[string]json.RawMessage `json:"outputs,omitempty"`
}

// Report is the Data of the event that reports an outcome. The type of the
// event is the outcome, and Step is that of the request it answers.
type Report struct {
	Step   uint64          `json:"step"`
	Output json.RawMessage `json:"output,omitempty"`
}

// Attempts returns how often the worker step that requested the action may be
// claimed in all, or 0 if the definition does not say. It is made for the
// Attempts of a durable.Config.
func (d Definition) Attempts(a engine.ScheduledAction) int {
	if a.Action.Type != ActionWorker {
		return 0
	}
	var req Request
	if err := json.Unmarshal(a.Action.Data, &req); err != nil {
		return 0
	}
	s, ok := d.States[req.State]
	if !ok || s.Do == nil {
		return 0
	}
	return s.Do.Attempts
}

// step is what compiled callbacks need of a state. It shares no memory with the
// definition it was made from.
type step struct {
	action   string // Empty for an end state.
	name     string
	outcomes []string
}

type steps map[string]step

// Compile validates the definition and returns its state machine. Create an
// instance in [StateNew]. Later changes to d do not affect the result.
func (d Definition) Compile() (*engine.Definition[Data], error) {
	if err := d.Validate(); err != nil {
		return nil, err
	}
	names := slices.Sorted(maps.Keys(d.States))
	compiled := make(steps, len(names))
	for _, name := range names {
		s := d.States[name]
		if s.End {
			compiled[name] = step{}
			continue
		}
		st := step{outcomes: slices.Sorted(maps.Keys(s.On))}
		switch {
		case s.Do.Agent != "":
			st.action, st.name = ActionAgent, s.Do.Agent
		case s.Do.Worker != "":
			st.action, st.name = ActionWorker, s.Do.Worker
		default:
			st.action, st.name = ActionApproval, s.Do.Approval
		}
		compiled[name] = st
	}

	rows := []engine.Transition[Data]{{
		From:     StateNew,
		Event:    EventStart,
		Guard:    validInput,
		To:       engine.State(d.Initial),
		Callback: compiled.start(d.Initial),
	}}
	for _, from := range names {
		s := d.States[from]
		for _, outcome := range compiled[from].outcomes {
			to := s.On[outcome]
			row := func(to string, guard engine.Guard[Data]) engine.Transition[Data] {
				return engine.Transition[Data]{
					From:     engine.State(from),
					Event:    engine.EventType(outcome),
					Guard:    guard,
					To:       engine.State(to),
					Callback: compiled.report(from, to),
				}
			}
			target := d.States[to]
			limit := target.MaxVisits
			if limit == 0 {
				rows = append(rows, row(to, currentStep))
				continue
			}
			rows = append(rows,
				row(to, func(c Data, e engine.Event) bool {
					return currentStep(c, e) && c.Visits[to] < limit
				}),
				row(target.Exhausted, func(c Data, e engine.Event) bool {
					return currentStep(c, e) && c.Visits[to] >= limit
				}),
			)
		}
	}
	return engine.NewDefinition(cloneData, rows)
}

func validInput(_ Data, e engine.Event) bool {
	return len(e.Data) == 0 || json.Valid(e.Data)
}

// currentStep reports whether the event is a report on the current step.
func currentStep(c Data, e engine.Event) bool {
	var r Report
	return json.Unmarshal(e.Data, &r) == nil && r.Step == c.Step
}

func (s steps) start(initial string) engine.Callback[Data] {
	return func(c *Data, e engine.Event) ([]engine.Action, error) {
		c.Input = nil
		if len(e.Data) > 0 {
			c.Input = bytes.Clone(e.Data)
		}
		return s.enter(c, initial)
	}
}

// report records the output of the state being left and enters the next one.
func (s steps) report(from, to string) engine.Callback[Data] {
	return func(c *Data, e engine.Event) ([]engine.Action, error) {
		var r Report
		if err := json.Unmarshal(e.Data, &r); err != nil {
			return nil, fmt.Errorf("flow: decode report of state %q: %w", from, err)
		}
		if len(r.Output) == 0 {
			delete(c.Outputs, from)
		} else {
			if c.Outputs == nil {
				c.Outputs = make(map[string]json.RawMessage)
			}
			c.Outputs[from] = r.Output
		}
		return s.enter(c, to)
	}
}

// enter counts the entry to a state and requests its action.
func (s steps) enter(c *Data, state string) ([]engine.Action, error) {
	c.Step++
	if c.Visits == nil {
		c.Visits = make(map[string]int)
	}
	c.Visits[state]++

	st := s[state]
	if st.action == "" {
		return nil, nil
	}
	data, err := json.Marshal(Request{
		Name:     st.name,
		State:    state,
		Step:     c.Step,
		Outcomes: st.outcomes,
		Input:    c.Input,
		Outputs:  c.Outputs,
	})
	if err != nil {
		return nil, fmt.Errorf("flow: encode request of state %q: %w", state, err)
	}
	return []engine.Action{{Type: st.action, Data: data}}, nil
}

// cloneData copies the maps and every raw message.
func cloneData(d Data) Data {
	d.Visits = maps.Clone(d.Visits)
	d.Input = bytes.Clone(d.Input)
	d.Outputs = maps.Clone(d.Outputs)
	for k, v := range d.Outputs {
		d.Outputs[k] = bytes.Clone(v)
	}
	return d
}
