// Command statemachine drives a document review with the machine package. It
// only prints the actions; nothing executes them.
package main

import (
	"fmt"
	"os"
	"slices"

	"github.com/rustyeddy/agency/action"
	"github.com/rustyeddy/agency/event"
	"github.com/rustyeddy/agency/machine"
)

type document struct {
	History []event.Type
}

func clone(d document) document {
	d.History = slices.Clone(d.History)
	return d
}

// then returns a callback that records the event and requests one action.
func then(actionType string) machine.Callback[document] {
	return func(d *document, e event.Event) ([]action.Action, error) {
		d.History = append(d.History, e.Type)
		return []action.Action{{Type: actionType}}, nil
	}
}

func run() error {
	def, err := machine.NewDefinition(clone, []machine.Transition[document]{
		{From: "draft", Event: "submit", To: "review", Callback: then("notify")},
		{From: "review", Event: "approve", To: "approved", Callback: then("archive")},
	})
	if err != nil {
		return err
	}
	m := def.New("draft", document{})

	for _, typ := range []event.Type{"submit", "approve"} {
		snapshot := m.Snapshot()
		d, err := m.Decide(event.Event{Type: typ}, snapshot.Revision)
		if err != nil {
			return err
		}
		if !d.Handled {
			return fmt.Errorf("unhandled event %q in state %q", typ, d.From)
		}
		if err := m.Commit(d); err != nil {
			return err
		}
		for _, a := range d.Actions {
			fmt.Printf("%s -> %s: %s\n", d.From, d.To, a.Type)
		}
	}

	final := m.Snapshot()
	fmt.Printf("%s at revision %d\n", final.State, final.Revision)
	return nil
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
