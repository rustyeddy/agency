package durable

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/rustyeddy/agency/engine"
)

// publisher is a fake publication adapter. It "publishes" by creating a file
// named after the action ID.
type publisher struct {
	dir string

	executes, writes, reconciles int

	ambiguous   bool
	fail        error // returned by Execute before writing
	panicBefore bool  // panic before writing
	panicAfter  bool  // panic after writing
	onExecute   func()
}

func (p *publisher) path(a engine.ScheduledAction) string {
	return filepath.Join(p.dir, url.PathEscape(a.ID))
}

func (p *publisher) completion(a engine.ScheduledAction) Completion {
	return Completion{
		Result:   engine.Result{Type: "document.published"},
		Evidence: json.RawMessage(`{"file":"` + url.PathEscape(a.ID) + `"}`),
	}
}

func (p *publisher) Execute(_ context.Context, a engine.ScheduledAction) (Completion, error) {
	p.executes++
	if p.onExecute != nil {
		p.onExecute()
	}
	if p.fail != nil {
		return Completion{}, p.fail
	}
	if p.panicBefore {
		panic("interrupted before the write")
	}
	f, err := os.OpenFile(p.path(a), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return Completion{}, err
	}
	if err := f.Close(); err != nil {
		return Completion{}, err
	}
	p.writes++
	if p.panicAfter {
		panic("interrupted after the write")
	}
	return p.completion(a), nil
}

func (p *publisher) Reconcile(_ context.Context, a engine.ScheduledAction) (Reconciliation, error) {
	p.reconciles++
	if p.ambiguous {
		return Reconciliation{}, nil
	}
	_, err := os.Stat(p.path(a))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return Reconciliation{Outcome: NotDone}, nil
	case err != nil:
		return Reconciliation{}, err
	}
	return Reconciliation{Outcome: Done, Completion: p.completion(a)}, nil
}

// document is the data of a neutral document-review workflow.
type document struct {
	Notes     []string `json:"notes"`
	Expired   int      `json:"expired"`
	Published int      `json:"published"`
}

type timerRequest struct {
	Start   uint64 `json:"start"`
	Cancel  uint64 `json:"cancel"`
	Minutes int    `json:"minutes"`
}

func reviewDefinition() (*engine.Definition[document], error) {
	clone := func(d document) document {
		d.Notes = slices.Clone(d.Notes)
		return d
	}
	return engine.NewDefinition(clone, []engine.Transition[document]{
		{From: "draft", Event: "note", To: "draft", Callback: func(d *document, e engine.Event) ([]engine.Action, error) {
			d.Notes = append(d.Notes, e.ID)
			return nil, nil
		}},
		{From: "draft", Event: "approved", To: "publishing", Callback: func(_ *document, e engine.Event) ([]engine.Action, error) {
			return []engine.Action{{Type: "document.publish", Data: e.Data}}, nil
		}},
		{From: "publishing", Event: "document.published", To: "published", Callback: func(d *document, _ engine.Event) ([]engine.Action, error) {
			d.Published++
			return nil, nil
		}},
		{From: "draft", Event: "review.requested", To: "reviewing", Callback: func(_ *document, e engine.Event) ([]engine.Action, error) {
			return []engine.Action{engine.StartTimer("review", 1, e.Timestamp.Add(time.Hour))}, nil
		}},
		{From: "reviewing", Event: engine.TimerExpired, To: "reviewing", Callback: func(d *document, _ engine.Event) ([]engine.Action, error) {
			d.Expired++
			return nil, nil
		}},
		{From: "reviewing", Event: "timer.set", To: "reviewing", Callback: func(_ *document, e engine.Event) ([]engine.Action, error) {
			var req timerRequest
			if err := json.Unmarshal(e.Data, &req); err != nil {
				return nil, err
			}
			if req.Cancel > 0 {
				return []engine.Action{engine.CancelTimer("review", req.Cancel)}, nil
			}
			deadline := e.Timestamp.Add(time.Duration(req.Minutes) * time.Minute)
			return []engine.Action{engine.StartTimer("review", req.Start, deadline)}, nil
		}},
		{From: "draft", Event: "bad.adapter", To: "rejected", Callback: func(_ *document, e engine.Event) ([]engine.Action, error) {
			return []engine.Action{engine.StartTimer("review", 1, e.Timestamp.Add(time.Hour)), {Type: "unknown.type"}}, nil
		}},
		{From: "draft", Event: "bad.timer", To: "rejected", Callback: func(*document, engine.Event) ([]engine.Action, error) {
			return []engine.Action{{Type: engine.ActionStartTimer, Data: json.RawMessage(`{}`)}}, nil
		}},
	})
}
