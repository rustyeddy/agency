package internal

// Publication is the durable first publication of an approved run, in
// two separate workflows. The topic workflow is the first push of the run's
// branch: the branch is made on the remote, only if it is not there, and the
// push counts only once the remote is read back at the approved commit; it opens
// no pull request. The pull workflow then opens the draft pull request of that
// branch, sending the request at most once. The host does the git and GitHub
// work.

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"sync"

	"github.com/rustyeddy/agency/engine"
	"github.com/rustyeddy/agency/engine/durable"
)

// topicVersion names the definition. Change it if the states, the saved data or the
// meaning of the events change.
const topicVersion = "sdlc-topic/1"

// The states of a publication.
const (
	PublicationApproved engine.State = "approved" // Approved, and nothing is under way.
	TopicPushing        engine.State = "pushing"
	TopicPublished      engine.State = "published" // The remote was read at the commit.
)

const (
	topicEventPublish engine.EventType = "topic.requested"
	eventVerified     engine.EventType = "topic.verified"
	topicEventRefused engine.EventType = "topic.refused"

	actionPush = "sdlc.publish-topic"
)

// TopicRequest is what was approved. It is saved when the instance is made, before
// any effect, and an instance is of one Request only.
type TopicRequest struct {
	Digest     string `json:"digest"` // Of the approved proposal.
	RunID      string `json:"run_id"`
	Repo       string `json:"repo"`
	BaseBranch string `json:"base_branch"`
	Base       string `json:"base"`   // Its commit.
	Branch     string `json:"branch"` // The topic branch.
	Commit     string `json:"commit"` // The candidate.
}

func (r TopicRequest) validate() error {
	for _, v := range []string{r.Digest, r.RunID, r.Repo, r.BaseBranch, r.Base, r.Branch, r.Commit} {
		if v == "" {
			return errors.New("sdlc: the publication is not pinned: a field is empty")
		}
	}
	return nil
}

// TopicHost does the work of a publication.
type TopicHost interface {
	// Topic reports whether the remote has the branch at the commit. A branch
	// at another commit, or one that cannot be read, is an error.
	Topic(context.Context, TopicRequest) (bool, error)
	// Preflight fails unless the local branch is at the commit and the base is
	// where it was approved. It only reads.
	Preflight(context.Context, TopicRequest) error
	// Push makes the branch on the remote at the commit. It never changes an
	// existing one.
	Push(context.Context, TopicRequest) error
}

// verified is the data of eventVerified. Pushed says that the workflow's own
// push succeeded.
type verified struct {
	Pushed bool `json:"pushed"`
}

// publicationRefused is the data of topicEventRefused: why nothing was written.
type publicationRefused struct {
	Reason string `json:"reason"`
}

type topicData struct {
	Request TopicRequest `json:"request"`
	Failure string       `json:"failure,omitempty"`
	Pushed  bool         `json:"pushed,omitempty"`
}

type pusher struct{ host TopicHost }

var _ durable.Adapter = pusher{}

func publicationCompletion(event engine.EventType, payload any) (durable.Completion, error) {
	return newCompletion(event, string(event), payload)
}

// Execute pushes only a branch that is not there, once, and believes only what
// it reads back. A failure before the push is a result; an error means that
// what became of the push is unknown.
func (a pusher) Execute(ctx context.Context, scheduled engine.ScheduledAction) (durable.Completion, error) {
	var r TopicRequest
	if err := json.Unmarshal(scheduled.Action.Data, &r); err != nil {
		return durable.Completion{}, fmt.Errorf("decode push action: %w", err)
	}
	there, err := a.host.Topic(ctx, r)
	if err == nil && there {
		return publicationCompletion(eventVerified, verified{})
	}
	if err == nil {
		err = a.host.Preflight(ctx, r)
	}
	if err != nil {
		return publicationCompletion(topicEventRefused, publicationRefused{Reason: err.Error()})
	}
	pushErr := a.host.Push(ctx, r)
	there, err = a.host.Topic(ctx, r)
	if err == nil && there {
		return publicationCompletion(eventVerified, verified{Pushed: pushErr == nil})
	}
	if err == nil {
		err = fmt.Errorf("GitHub does not show branch %s at %s", r.Branch, r.Commit)
	}
	return durable.Completion{}, errors.Join(pushErr, err)
}

// Reconcile reads the remote. It never pushes: a branch that is not there may
// yet appear.
func (a pusher) Reconcile(ctx context.Context, scheduled engine.ScheduledAction) (durable.Reconciliation, error) {
	ambiguous := durable.Reconciliation{Outcome: durable.Ambiguous}
	var r TopicRequest
	if err := json.Unmarshal(scheduled.Action.Data, &r); err != nil {
		return ambiguous, fmt.Errorf("decode push action: %w", err)
	}
	there, err := a.host.Topic(ctx, r)
	if err == nil && !there {
		err = fmt.Errorf("GitHub does not show branch %s at %s: an earlier push is not repeated", r.Branch, r.Commit)
	}
	if err != nil {
		return ambiguous, err
	}
	c, err := publicationCompletion(eventVerified, verified{})
	if err != nil {
		return ambiguous, err
	}
	return durable.Reconciliation{Outcome: durable.Done, Completion: c}, nil
}

func topicDefinition() (*engine.Definition[topicData], error) {
	return engine.NewDefinition(func(d topicData) topicData { return d }, []engine.Transition[topicData]{
		{From: PublicationApproved, Event: topicEventPublish, To: TopicPushing, Callback: func(d *topicData, _ engine.Event) ([]engine.Action, error) {
			d.Failure = ""
			encoded, err := json.Marshal(d.Request)
			if err != nil {
				return nil, err
			}
			return []engine.Action{{Type: actionPush, Data: encoded}}, nil
		}},
		{From: TopicPushing, Event: eventVerified, To: TopicPublished, Callback: func(d *topicData, e engine.Event) ([]engine.Action, error) {
			v, err := decodeEvent[verified](e)
			d.Pushed = v.Pushed
			return nil, err
		}},
		{From: TopicPushing, Event: topicEventRefused, To: PublicationApproved, Callback: func(d *topicData, e engine.Event) ([]engine.Action, error) {
			f, err := decodeEvent[publicationRefused](e)
			d.Failure = f.Reason
			return nil, err
		}},
	})
}

// TopicConfig describes one publication.
type TopicConfig struct {
	Store *durable.Store

	// Instance identifies the publication in the store.
	Instance string

	// Request is saved when the instance is made. For one that exists, it must
	// be the saved one.
	Request TopicRequest

	Host TopicHost

	// Clock stamps events. Nil means [engine.SystemClock].
	Clock engine.Clock
}

// TopicOutcome is how a call of Publish ended, if the outcome is known.
type TopicOutcome struct {
	State engine.State // Published, or Approved if nothing was written.
	// Pushed says that this call's own push made the branch.
	Pushed  bool
	Refused string // Why nothing was written; empty if Published.
}

// Topic is one open publication. While it is open, no other can open it.
type Topic struct {
	runner   *durable.Runner[topicData]
	instance string
	clock    engine.Clock

	// mu serializes Publish, so that what a call reads before and after its
	// steps says what that call did.
	mu sync.Mutex
}

// OpenTopic opens the publication, saving the request if the store has none. It calls
// no host.
func OpenTopic(cfg TopicConfig) (*Topic, error) {
	if cfg.Host == nil {
		return nil, errors.New("sdlc: nil host")
	}
	if err := cfg.Request.validate(); err != nil {
		return nil, err
	}
	if cfg.Clock == nil {
		cfg.Clock = engine.SystemClock{}
	}
	def, err := topicDefinition()
	if err != nil {
		return nil, err
	}
	runner, err := durable.Open(durable.Config[topicData]{
		Store:      cfg.Store,
		Instance:   cfg.Instance,
		Version:    topicVersion,
		Definition: def,
		Initial:    PublicationApproved,
		Data:       topicData{Request: cfg.Request},
		Adapters:   map[string]durable.Adapter{actionPush: pusher{host: cfg.Host}},
		Clock:      cfg.Clock,
	})
	if err != nil {
		return nil, err
	}
	status := runner.Status()
	if err = status.Err; err == nil && status.Data.Request != cfg.Request {
		err = fmt.Errorf("sdlc: the saved publication of run %s is of another approval or other commits", cfg.Request.RunID)
	}
	if err != nil {
		return nil, errors.Join(err, runner.Close())
	}
	return &Topic{runner: runner, instance: cfg.Instance, clock: cfg.Clock}, nil
}

// Publish takes the publication to Published, or back to Approved if the push
// was refused before it began. A saved push that did not begin is carried out,
// and one that did is only reconciled from the remote. An error means that the
// outcome is not verified. Overlapping calls run one at a time.
func (w *Topic) Publish(ctx context.Context) (TopicOutcome, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	// Saved events first, up to an unfinished action.
	for len(w.runner.Status().Actions) == 0 {
		progressed, err := w.runner.Step(ctx)
		if err != nil {
			return TopicOutcome{}, err
		}
		if !progressed {
			break
		}
	}
	before := w.runner.Status()
	if before.State == PublicationApproved && len(before.Actions) == 0 {
		err := w.runner.Submit(ctx, engine.Event{ID: "publish:" + rand.Text(), Type: topicEventPublish, Source: "host",
			Target: w.instance, Timestamp: w.clock.Now(), Data: []byte("{}")})
		if err != nil {
			return TopicOutcome{}, err
		}
	}
	for {
		progressed, err := w.runner.Step(ctx)
		if err != nil {
			return TopicOutcome{}, err
		}
		if !progressed {
			break
		}
	}
	after := w.runner.Status()
	out := TopicOutcome{State: after.State, Refused: after.Data.Failure}
	// A push of an earlier call is not this one's.
	out.Pushed = before.State != TopicPublished && after.State == TopicPublished && after.Data.Pushed
	return out, nil
}

// Close waits for a step in progress and releases the instance.
func (w *Topic) Close() error { return w.runner.Close() }
