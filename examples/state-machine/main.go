// Command statemachine drives a document review with the engine package.
package main

import (
	"fmt"
	"os"
	"slices"

	"github.com/rustyeddy/agency/engine"
)

type document struct {
	Title   string
	History []string
}

func clone(d document) document {
	d.History = slices.Clone(d.History)
	return d
}

// request records the event and asks for one action.
func request(action string) engine.Callback[document] {
	return func(d *document, e engine.Event) ([]engine.Action, error) {
		d.History = append(d.History, e.ID)
		return []engine.Action{{Type: action}}, nil
	}
}

func run() error {
	def, err := engine.NewDefinition(clone, []engine.Transition[document]{
		{From: "draft", Event: "submit", To: "review", Callback: request("notify")},
		{From: "review", Event: "approve", To: "approved", Callback: request("archive")},
	})
	if err != nil {
		return err
	}
	m := def.New("draft", document{Title: "Release notes"})

	events := []engine.Event{
		{ID: "1", Type: "submit"},
		{ID: "2", Type: "approve"},
	}
	for _, e := range events {
		d, err := m.Decide(e, m.Snapshot().Revision)
		if err != nil {
			return err
		}
		if !d.Handled {
			return fmt.Errorf("unhandled event %q in state %q", e.Type, d.From)
		}
		if err := m.Commit(d); err != nil {
			return err
		}
		// Actions are only printed; nothing executes them.
		for _, a := range d.Actions {
			if _, err := fmt.Printf("%s -> %s: %s\n", d.From, d.To, a.Type); err != nil {
				return err
			}
		}
	}

	s := m.Snapshot()
	_, err = fmt.Printf("%s at revision %d\n", s.State, s.Revision)
	return err
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
