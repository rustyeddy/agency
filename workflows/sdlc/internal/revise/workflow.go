package revise

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/rustyeddy/agency/engine"
	"github.com/rustyeddy/agency/engine/durable"
)

// Config describes one revision.
type Config struct {
	Store *durable.Store

	// Instance identifies the revision in the store; it is used for one only.
	Instance string

	// Request is saved when the instance is made. For one that exists, its
	// digest must be the saved one.
	Request Request

	Host Host

	// Clock stamps events. Nil means [engine.SystemClock].
	Clock engine.Clock
}

// Status describes a revision.
type Status struct {
	State   engine.State
	Request Request
	// Result is nil until the revision has finished.
	Result *Result
	// Failure is why the revision was rejected, or the last publish failed.
	Failure     string
	Publication *Publication
	// Unfinished says that an action is not recorded as finished, and Started
	// that it may have begun, so that it may have had effects.
	Unfinished, Started bool
	// Err is why the workflow is paused, or nil.
	Err error
}

// Workflow is one open revision. While it is open, no other can open it.
type Workflow struct {
	runner   *durable.Runner[data]
	instance string
	clock    engine.Clock
}

// Open opens the revision, saving the request if the store has none. It calls no
// host.
func Open(cfg Config) (*Workflow, error) {
	if cfg.Host == nil {
		return nil, errors.New("sdlc: nil host")
	}
	if err := cfg.Request.validate(); err != nil {
		return nil, err
	}
	if cfg.Clock == nil {
		cfg.Clock = engine.SystemClock{}
	}
	def, err := definition()
	if err != nil {
		return nil, err
	}
	runner, err := durable.Open(durable.Config[data]{
		Store:      cfg.Store,
		Instance:   cfg.Instance,
		Version:    version,
		Definition: def,
		Initial:    Approved,
		Data:       data{Request: cfg.Request},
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
	return &Workflow{runner: runner, instance: cfg.Instance, clock: cfg.Clock}, nil
}

// Run takes an approved revision as far as ready or rejected. It begins it if
// it was not begun, and else carries out or reconciles what is unfinished.
func (w *Workflow) Run(ctx context.Context) error {
	if w.Status().State == Approved {
		if err := w.submit(ctx, "begin", eventBegin, struct{}{}); err != nil {
			return err
		}
	}
	return w.drain(ctx)
}

// Publish publishes a ready revision as p approves. It first reconciles an
// unfinished publish; if that shows the revision is published, it does no more.
// How it ended is in the status: Published, or Ready with a Failure.
func (w *Workflow) Publish(ctx context.Context, p Publication) error {
	if err := w.drain(ctx); err != nil {
		return err
	}
	switch s := w.Status(); s.State {
	case Published:
		return nil
	case Ready:
		if s.Result == nil || p.Old != s.Request.Parent || p.New != s.Result.Candidate {
			return errors.New("sdlc: the publication is not of this revision's commits")
		}
	default:
		return fmt.Errorf("sdlc: the revision is %s, not ready to publish", s.State)
	}
	if err := w.submit(ctx, "publish:"+rand.Text(), eventPublish, p); err != nil {
		return err
	}
	return w.drain(ctx)
}

func (w *Workflow) drain(ctx context.Context) error {
	for {
		progressed, err := w.runner.Step(ctx)
		if err != nil || !progressed {
			return err
		}
	}
}

func (w *Workflow) submit(ctx context.Context, id string, typ engine.EventType, payload any) error {
	encoded, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("sdlc: encode %s: %w", typ, err)
	}
	return w.runner.Submit(ctx, engine.Event{ID: id, Type: typ, Source: "host", Target: w.instance,
		Timestamp: w.clock.Now(), Data: encoded})
}

// Status returns a copy of the current status.
func (w *Workflow) Status() Status {
	s := w.runner.Status()
	out := statusOf(s.State, s.Data, s.Actions)
	out.Err = s.Err
	return out
}

// Close waits for a step in progress and releases the instance.
func (w *Workflow) Close() error { return w.runner.Close() }

func statusOf(state engine.State, d data, actions []durable.PendingAction) Status {
	s := Status{State: state, Request: d.Request, Result: d.Result, Failure: d.Failure, Publication: d.Publication}
	if len(actions) > 0 {
		s.Unfinished, s.Started = true, actions[0].Started
	}
	return s
}

// Peek reads a saved revision without opening it, and whether there is one.
func Peek(dir, instance string) (Status, bool, error) {
	saved, found, err := durable.Peek[data](dir, instance)
	if err != nil || !found {
		return Status{}, false, err
	}
	if saved.Version != version {
		return Status{}, false, fmt.Errorf("sdlc: instance %q was saved as %q, and this build reads %q", instance, saved.Version, version)
	}
	return statusOf(saved.State, saved.Data, saved.Actions), true, nil
}

// Lock takes exclusive ownership of name in the store until release is called or
// the process ends. It fails with [durable.ErrLocked] if it is owned.
func Lock(store *durable.Store, name string) (release func() error, err error) {
	def, err := engine.NewDefinition(func(d struct{}) struct{} { return d }, nil)
	if err != nil {
		return nil, err
	}
	runner, err := durable.Open(durable.Config[struct{}]{Store: store, Instance: name, Version: "sdlc-lock/1",
		Definition: def, Initial: "held"})
	if err != nil {
		return nil, err
	}
	return runner.Close, nil
}
