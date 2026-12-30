package internal

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/rustyeddy/agency/engine"
	"github.com/rustyeddy/agency/engine/durable"
)

// RevisionConfig describes one revision.
type RevisionConfig struct {
	Store *durable.Store

	// Instance identifies the revision in the store; it is used for one only.
	Instance string

	// Request is saved when the instance is made. For one that exists, its
	// digest must be the saved one.
	Request RevisionRequest

	Host RevisionHost

	// Clock stamps events. Nil means [engine.SystemClock].
	Clock engine.Clock
}

// RevisionStatus describes a revision.
type RevisionStatus struct {
	State   engine.State
	Request RevisionRequest
	// Result is nil until the revision has finished.
	Result *RevisionResult
	// Failure is why the revision was rejected, or the last publish failed.
	Failure     string
	Publication *Publication
	// Pushed says that the workflow's own push moved the branch.
	Pushed bool
	// Unfinished says that an action is not recorded as finished, and Started
	// that it may have begun, so that it may have had effects.
	Unfinished, Started bool
	// Err is why the workflow is paused, or nil.
	Err error
}

// Revision is one open revision. While it is open, no other can open it.
type Revision struct {
	runner   *durable.Runner[revisionData]
	instance string
	clock    engine.Clock
}

// OpenRevision opens the revision, saving the request if the store has none. It calls no
// host.
func OpenRevision(cfg RevisionConfig) (*Revision, error) {
	if cfg.Host == nil {
		return nil, errors.New("sdlc: nil host")
	}
	if err := cfg.Request.validate(); err != nil {
		return nil, err
	}
	if cfg.Clock == nil {
		cfg.Clock = engine.SystemClock{}
	}
	def, err := revisionDefinition()
	if err != nil {
		return nil, err
	}
	runner, err := durable.Open(durable.Config[revisionData]{
		Store:      cfg.Store,
		Instance:   cfg.Instance,
		Version:    revisionVersion,
		Definition: def,
		Initial:    RevisionApproved,
		Data:       revisionData{Request: cfg.Request},
		Adapters: map[string]durable.Adapter{
			actionRevise:  reviser{host: cfg.Host},
			actionPublish: publisher{host: cfg.Host},
		},
		Clock: cfg.Clock,
	})
	if err != nil {
		return nil, err
	}
	status := runner.Status()
	if err = status.Err; err == nil && status.Data.Request.Digest != cfg.Request.Digest {
		err = fmt.Errorf("sdlc: instance %q is of another approval", cfg.Instance)
	}
	if err != nil {
		return nil, errors.Join(err, runner.Close())
	}
	return &Revision{runner: runner, instance: cfg.Instance, clock: cfg.Clock}, nil
}

// Run takes an approved revision as far as ready or rejected. It begins it if
// it was not begun, and else carries out or reconciles what is unfinished of the
// revision. It never carries out a publish.
func (w *Revision) Run(ctx context.Context) error {
	if w.Status().State == RevisionApproved {
		if err := w.submit(ctx, "begin", eventBegin, struct{}{}); err != nil {
			return err
		}
	}
	if err := w.schedule(ctx); err != nil {
		return err
	}
	if actions := w.runner.Status().Actions; len(actions) > 0 && actions[0].Action.Type != actionRevise {
		return errors.New("sdlc: a publish is unfinished, which only Publish takes up")
	}
	return w.drain(ctx)
}

// Publish publishes a ready revision as p approves. p is checked before anything
// is done. A publish that is unfinished is taken up only with the approval it
// was saved with, and no other is then started. How it ended is in the status:
// Published, or Ready with a Failure.
func (w *Revision) Publish(ctx context.Context, p Publication) error {
	if err := w.schedule(ctx); err != nil {
		return err
	}
	saved := w.runner.Status()
	approved := func() error {
		if err := approves(saved.Data.Request, saved.Data.Result, p); err != nil {
			return err
		}
		if saved.State != RevisionReady && (saved.Data.Publication == nil || saved.Data.Publication.Digest != p.Digest) {
			return errors.New("sdlc: the saved publish was approved as another")
		}
		return nil
	}
	if len(saved.Actions) > 0 {
		if saved.Actions[0].Action.Type != actionPublish {
			return fmt.Errorf("sdlc: the revision is %s, not ready to publish", saved.State)
		}
		if err := approved(); err != nil {
			return err
		}
		return w.drain(ctx)
	}
	switch saved.State {
	case RevisionPublished:
		return approved()
	case RevisionReady:
		if err := approved(); err != nil {
			return err
		}
	case RevisionPublishing: // Its result is saved and was handled by schedule or drain.
		return w.drain(ctx)
	default:
		return fmt.Errorf("sdlc: the revision is %s, not ready to publish", saved.State)
	}
	if err := w.submit(ctx, "publish:"+rand.Text(), revisionEventPublish, p); err != nil {
		return err
	}
	return w.drain(ctx)
}

// schedule handles saved events until an action is unfinished or nothing is left.
// It calls no host.
func (w *Revision) schedule(ctx context.Context) error {
	for len(w.runner.Status().Actions) == 0 {
		progressed, err := w.runner.Step(ctx)
		if err != nil || !progressed {
			return err
		}
	}
	return nil
}

func (w *Revision) drain(ctx context.Context) error {
	for {
		progressed, err := w.runner.Step(ctx)
		if err != nil || !progressed {
			return err
		}
	}
}

func (w *Revision) submit(ctx context.Context, id string, typ engine.EventType, payload any) error {
	encoded, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("sdlc: encode %s: %w", typ, err)
	}
	return w.runner.Submit(ctx, engine.Event{ID: id, Type: typ, Source: "host", Target: w.instance,
		Timestamp: w.clock.Now(), Data: encoded})
}

// Status returns a copy of the current status.
func (w *Revision) Status() RevisionStatus {
	s := w.runner.Status()
	out := revisionStatusOf(s.State, s.Data, s.Actions)
	out.Err = s.Err
	return out
}

// Close waits for a step in progress and releases the instance.
func (w *Revision) Close() error { return w.runner.Close() }

func revisionStatusOf(state engine.State, d revisionData, actions []durable.PendingAction) RevisionStatus {
	s := RevisionStatus{State: state, Request: d.Request, Result: d.Result, Failure: d.Failure, Publication: d.Publication, Pushed: d.Pushed}
	if len(actions) > 0 {
		s.Unfinished, s.Started = true, actions[0].Started
	}
	return s
}

// PeekRevision reads a saved revision without opening it, and whether there is one.
func PeekRevision(dir, instance string) (RevisionStatus, bool, error) {
	saved, found, err := durable.Peek[revisionData](dir, instance)
	if err != nil || !found {
		return RevisionStatus{}, false, err
	}
	if saved.Version != revisionVersion {
		return RevisionStatus{}, false, fmt.Errorf("sdlc: instance %q was saved as %q, and this build reads %q", instance, saved.Version, revisionVersion)
	}
	return revisionStatusOf(saved.State, saved.Data, saved.Actions), true, nil
}
