package internal

import (
	"encoding/json"
	"slices"

	"github.com/rustyeddy/agency/engine"
)

// revisionVersion names the definition. Change it if the states, the saved data or the
// meaning of the events change.
const revisionVersion = "sdlc-revision/1"

// The states of a revision.
const (
	RevisionApproved   engine.State = "approved" // Approved, and not begun.
	RevisionRevising   engine.State = "revising"
	RevisionReady      engine.State = "ready"    // A local commit that may be published.
	RevisionRejected   engine.State = "rejected" // Final: nothing to publish.
	RevisionPublishing engine.State = "publishing"
	RevisionPublished  engine.State = "published"
)

const (
	eventBegin            engine.EventType = "revision.begin"
	revisionEventFinished engine.EventType = "revision.finished"
	revisionEventPublish  engine.EventType = "publish.requested"
	eventPublished        engine.EventType = "publish.completed"
	eventPublishFailed    engine.EventType = "publish.failed"

	actionRevise  = "sdlc.revise"
	actionPublish = "sdlc.publish"
)

// publishing is the data of the publish action.
type publishing struct {
	Request     RevisionRequest `json:"request"`
	Publication Publication     `json:"publication"`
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

// revisionData is the saved data of an instance. Request is saved when the instance is
// made, before any effect.
type revisionData struct {
	Request     RevisionRequest `json:"request"`
	Result      *RevisionResult `json:"result,omitempty"`
	Failure     string          `json:"failure,omitempty"`
	Publication *Publication    `json:"publication,omitempty"` // The last approved one.
	Pushed      bool            `json:"pushed,omitempty"`
}

func revisionCloneData(d revisionData) revisionData {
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

func action(typ string, payload any) ([]engine.Action, error) {
	encoded, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	return []engine.Action{{Type: typ, Data: encoded}}, nil
}

func begin(d *revisionData, _ engine.Event) ([]engine.Action, error) {
	return action(actionRevise, d.Request)
}

func accepted(d revisionData, e engine.Event) bool {
	r, err := decodeEvent[RevisionResult](e)
	return err == nil && accept(d.Request, r) == nil
}

func revisionRefused(d revisionData, e engine.Event) bool { return !accepted(d, e) }

func finished(d *revisionData, e engine.Event) ([]engine.Action, error) {
	r, err := decodeEvent[RevisionResult](e)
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
func pinned(d revisionData, e engine.Event) bool {
	p, err := decodeEvent[Publication](e)
	return err == nil && approves(d.Request, d.Result, p) == nil
}

func published(d *revisionData, e engine.Event) ([]engine.Action, error) {
	done, err := decodeEvent[publishDone](e)
	if err != nil {
		return nil, err
	}
	d.Pushed = done.Pushed
	return nil, nil
}

func startPublish(d *revisionData, e engine.Event) ([]engine.Action, error) {
	p, err := decodeEvent[Publication](e)
	if err != nil {
		return nil, err
	}
	d.Publication, d.Failure = &p, ""
	return action(actionPublish, publishing{Request: d.Request, Publication: p})
}

func unpublished(d *revisionData, e engine.Event) ([]engine.Action, error) {
	f, err := decodeEvent[publishFailed](e)
	if err != nil {
		return nil, err
	}
	d.Failure = f.Reason
	return nil, nil
}

func revisionDefinition() (*engine.Definition[revisionData], error) {
	return engine.NewDefinition(revisionCloneData, []engine.Transition[revisionData]{
		{From: RevisionApproved, Event: eventBegin, To: RevisionRevising, Callback: begin},
		{From: RevisionRevising, Event: revisionEventFinished, Guard: accepted, To: RevisionReady, Callback: finished},
		{From: RevisionRevising, Event: revisionEventFinished, Guard: revisionRefused, To: RevisionRejected, Callback: finished},
		{From: RevisionReady, Event: revisionEventPublish, Guard: pinned, To: RevisionPublishing, Callback: startPublish},
		{From: RevisionPublishing, Event: eventPublished, To: RevisionPublished, Callback: published},
		{From: RevisionPublishing, Event: eventPublishFailed, To: RevisionReady, Callback: unpublished},
	})
}
