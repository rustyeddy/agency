package revise

import (
	"encoding/json"
	"fmt"
	"slices"

	"github.com/rustyeddy/agency/engine"
)

// version names the definition. Change it if the states, the saved data or the
// meaning of the events change.
const version = "sdlc-revision/1"

// The states of a revision.
const (
	Approved   engine.State = "approved" // Approved, and not begun.
	Revising   engine.State = "revising"
	Ready      engine.State = "ready"    // A local commit that may be published.
	Rejected   engine.State = "rejected" // Final: nothing to publish.
	Publishing engine.State = "publishing"
	Published  engine.State = "published"
)

const (
	eventBegin         engine.EventType = "revision.begin"
	eventFinished      engine.EventType = "revision.finished"
	eventPublish       engine.EventType = "publish.requested"
	eventPublished     engine.EventType = "publish.completed"
	eventPublishFailed engine.EventType = "publish.failed"

	actionRevise  = "sdlc.revise"
	actionPublish = "sdlc.publish"
)

// publishing is the data of the publish action.
type publishing struct {
	Request     Request     `json:"request"`
	Publication Publication `json:"publication"`
}

// publishDone is the data of eventPublished. Pushed says that the workflow's own
// push moved the branch.
type publishDone struct {
	Pushed bool `json:"pushed"`
}

// publishFailed is the data of eventPublishFailed.
type publishFailed struct {
	Reason string `json:"reason"`
}

// data is the saved data of an instance. Request is saved when the instance is
// made, before any effect.
type data struct {
	Request     Request      `json:"request"`
	Result      *Result      `json:"result,omitempty"`
	Failure     string       `json:"failure,omitempty"`
	Publication *Publication `json:"publication,omitempty"` // The last approved one.
	Pushed      bool         `json:"pushed,omitempty"`
}

func cloneData(d data) data {
	d.Request.Comments = slices.Clone(d.Request.Comments)
	d.Request.Amendments = slices.Clone(d.Request.Amendments)
	d.Request.Required = slices.Clone(d.Request.Required)
	for i := range d.Request.Required {
		d.Request.Required[i] = slices.Clone(d.Request.Required[i])
	}
	if d.Result != nil {
		r := *d.Result
		r.Line = slices.Clone(r.Line)
		r.Checks = slices.Clone(r.Checks)
		for i := range r.Checks {
			r.Checks[i].Argv = slices.Clone(r.Checks[i].Argv)
		}
		if r.Verdict != nil {
			v := *r.Verdict
			v.Findings = slices.Clone(v.Findings)
			r.Verdict = &v
		}
		d.Result = &r
	}
	if d.Publication != nil {
		p := *d.Publication
		p.Update.Commits = slices.Clone(p.Update.Commits)
		p.Update.Files = slices.Clone(p.Update.Files)
		d.Publication = &p
	}
	return d
}

func decode[T any](e engine.Event) (T, error) {
	var v T
	if err := json.Unmarshal(e.Data, &v); err != nil {
		return v, fmt.Errorf("decode %s: %w", e.Type, err)
	}
	return v, nil
}

func action(typ string, payload any) ([]engine.Action, error) {
	encoded, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	return []engine.Action{{Type: typ, Data: encoded}}, nil
}

func begin(d *data, _ engine.Event) ([]engine.Action, error) { return action(actionRevise, d.Request) }

func accepted(d data, e engine.Event) bool {
	r, err := decode[Result](e)
	return err == nil && accept(d.Request, r) == nil
}

func refused(d data, e engine.Event) bool { return !accepted(d, e) }

func finished(d *data, e engine.Event) ([]engine.Action, error) {
	r, err := decode[Result](e)
	if err != nil {
		return nil, err
	}
	d.Result, d.Failure = &r, ""
	if err := accept(d.Request, r); err != nil {
		d.Failure = err.Error()
	}
	return nil, nil
}

// pinned guards a publish: see approves.
func pinned(d data, e engine.Event) bool {
	p, err := decode[Publication](e)
	return err == nil && approves(d.Request, d.Result, p) == nil
}

func published(d *data, e engine.Event) ([]engine.Action, error) {
	done, err := decode[publishDone](e)
	if err != nil {
		return nil, err
	}
	d.Pushed = done.Pushed
	return nil, nil
}

func startPublish(d *data, e engine.Event) ([]engine.Action, error) {
	p, err := decode[Publication](e)
	if err != nil {
		return nil, err
	}
	d.Publication, d.Failure = &p, ""
	return action(actionPublish, publishing{Request: d.Request, Publication: p})
}

func unpublished(d *data, e engine.Event) ([]engine.Action, error) {
	f, err := decode[publishFailed](e)
	if err != nil {
		return nil, err
	}
	d.Failure = f.Reason
	return nil, nil
}

func definition() (*engine.Definition[data], error) {
	return engine.NewDefinition(cloneData, []engine.Transition[data]{
		{From: Approved, Event: eventBegin, To: Revising, Callback: begin},
		{From: Revising, Event: eventFinished, Guard: accepted, To: Ready, Callback: finished},
		{From: Revising, Event: eventFinished, Guard: refused, To: Rejected, Callback: finished},
		{From: Ready, Event: eventPublish, Guard: pinned, To: Publishing, Callback: startPublish},
		{From: Publishing, Event: eventPublished, To: Published, Callback: published},
		{From: Publishing, Event: eventPublishFailed, To: Ready, Callback: unpublished},
	})
}
