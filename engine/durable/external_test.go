package durable

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/rustyeddy/agency/engine"
)

const reviewAction = "human.review"

// externalDefinition has one state, in which actions of both kinds and timers can
// be requested. reviewed, if not nil, is called when a review result is handled.
func externalDefinition(t *testing.T, reviewed func()) *engine.Definition[document] {
	t.Helper()
	on := func(event engine.EventType, callback func(*document, engine.Event) ([]engine.Action, error)) engine.Transition[document] {
		return engine.Transition[document]{From: "draft", Event: event, To: "draft", Callback: callback}
	}
	request := func(actionType string) func(*document, engine.Event) ([]engine.Action, error) {
		return func(_ *document, e engine.Event) ([]engine.Action, error) {
			return []engine.Action{{Type: actionType, Data: e.Data}}, nil
		}
	}
	clone := func(d document) document {
		d.Notes = slices.Clone(d.Notes)
		return d
	}
	def, err := engine.NewDefinition(clone, []engine.Transition[document]{
		on("ask", request(reviewAction)),
		on("publish", request("document.publish")),
		on("note", func(d *document, e engine.Event) ([]engine.Action, error) {
			d.Notes = append(d.Notes, e.ID)
			return nil, nil
		}),
		on("document.published", func(d *document, _ engine.Event) ([]engine.Action, error) {
			d.Published++
			return nil, nil
		}),
		on("reviewed", func(d *document, e engine.Event) ([]engine.Action, error) {
			d.Notes = append(d.Notes, e.ID)
			if reviewed != nil {
				reviewed()
			}
			return nil, nil
		}),
		on("remind", func(_ *document, e engine.Event) ([]engine.Action, error) {
			return []engine.Action{engine.StartTimer("review", 1, e.Timestamp.Add(time.Hour))}, nil
		}),
		on(engine.TimerExpired, func(d *document, _ engine.Event) ([]engine.Action, error) {
			d.Expired++
			return nil, nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	return def
}

func externalConfig(h *host) Config[document] {
	h.t.Helper()
	cfg := h.config()
	cfg.Definition = externalDefinition(h.t, nil)
	cfg.External = []string{reviewAction}
	return cfg
}

// reopen closes the runner of h and opens the instance again with cfg.
func reopen(h *host, cfg Config[document]) {
	h.t.Helper()
	if err := h.r.Close(); err != nil {
		h.t.Fatal(err)
	}
	r, err := Open(cfg)
	if err != nil {
		h.t.Fatal(err)
	}
	h.r = r
}

// newWaiting returns a host whose action "doc/1/0" is waiting.
func newWaiting(t *testing.T) *host {
	t.Helper()
	h := newHost(t)
	reopen(h, externalConfig(h))
	h.submit("ask", "ask", "")
	h.drain()
	return h
}

func review() Completion {
	return Completion{
		Result:   engine.Result{Type: "reviewed", Data: json.RawMessage(`{ "ok" : true }`)},
		Evidence: json.RawMessage(`{"by":"someone"}`),
	}
}

func (h *host) complete(id string, c Completion) {
	h.t.Helper()
	if err := h.r.Complete(context.Background(), id, c); err != nil {
		h.t.Fatal(err)
	}
}

func TestWaitingActionHoldsUpNothing(t *testing.T) {
	h := newWaiting(t)
	h.submit("remind", "remind", "")
	h.submit("e2", "note", "")
	h.submit("publish", "publish", "")
	h.drain()
	h.clock.Advance(time.Hour)
	h.drain()
	h.counts(1, 1, 0)
	s := h.r.Status()
	if s.Err != nil || s.Data.Expired != 1 || s.Data.Published != 1 || !slices.Equal(s.Data.Notes, []string{"e2"}) {
		t.Fatalf("status = %+v", s)
	}
	if len(s.Actions) != 1 || s.Actions[0].ID != "doc/1/0" || !s.Actions[0].Waiting || s.Actions[0].Started {
		t.Fatalf("actions = %+v", s.Actions)
	}
}

func TestComplete(t *testing.T) {
	h := newWaiting(t)
	h.clock.Advance(time.Minute)
	c := review()
	h.complete("doc/1/0", c)

	a := h.r.snap.Actions[0]
	if a.Status != statusDone || !bytes.Equal(a.Evidence, c.Evidence) || len(a.Digest) != 32 {
		t.Fatalf("action = %+v", a)
	}
	s := h.r.Status()
	if len(s.Actions) != 0 || len(s.Events) != 1 {
		t.Fatalf("status = %+v", s)
	}
	e := s.Events[0]
	if e.ID != "doc/1/0/result" || e.Type != "reviewed" || e.Source != reviewAction || e.Target != "doc" ||
		e.CauseID != "doc/1/0" || !e.Timestamp.Equal(h.clock.Now()) || !bytes.Equal(e.Data, c.Result.Data) {
		t.Fatalf("event = %+v", e)
	}
	h.drain()
	if got := h.r.Status().Data.Notes; !slices.Equal(got, []string{"doc/1/0/result"}) {
		t.Fatalf("notes = %q", got)
	}
}

func TestCompleteWithoutResult(t *testing.T) {
	h := newWaiting(t)
	h.complete("doc/1/0", Completion{})
	if s := h.r.Status(); len(s.Actions) != 0 || len(s.Events) != 0 {
		t.Fatalf("status = %+v", s)
	}
	h.complete("doc/1/0", Completion{})
	h.step(false)
}

func TestWaitingActionSurvivesRestart(t *testing.T) {
	for name, external := range map[string][]string{"declared": {reviewAction}, "no longer declared": nil} {
		t.Run(name, func(t *testing.T) {
			h := newWaiting(t)
			cfg := externalConfig(h)
			cfg.External = external
			reopen(h, cfg)
			h.step(false)
			if s := h.r.Status(); s.Err != nil || len(s.Actions) != 1 || !s.Actions[0].Waiting {
				t.Fatalf("status = %+v", s)
			}
			saved, found, err := Peek[document](h.dir, "doc")
			if err != nil || !found || len(saved.Actions) != 1 || !saved.Actions[0].Waiting || saved.Actions[0].Started {
				t.Fatalf("Peek = %+v, %v, %v", saved, found, err)
			}
			h.complete("doc/1/0", review())
			h.drain()
			if got := h.r.Status().Data.Notes; len(got) != 1 {
				t.Fatalf("notes = %q", got)
			}
		})
	}
}

func TestCompleteAgain(t *testing.T) {
	h := newWaiting(t)
	h.complete("doc/1/0", review())
	committed := h.r.pos
	h.complete("doc/1/0", review())
	reopen(h, externalConfig(h))
	h.complete("doc/1/0", review())

	otherType, otherData, otherEvidence, moved := review(), review(), review(), review()
	otherType.Result.Type = "note"
	otherData.Result.Data = json.RawMessage(`{"ok":true}`)
	otherEvidence.Evidence = nil
	// The same bytes, divided differently between the data and the evidence.
	moved.Result.Data = append(slices.Clone(moved.Result.Data), moved.Evidence...)
	moved.Evidence = nil
	for _, c := range []Completion{otherType, otherData, otherEvidence, moved, {}} {
		if err := h.r.Complete(context.Background(), "doc/1/0", c); !errors.Is(err, ErrFinished) {
			t.Errorf("Complete(%+v) = %v", c, err)
		}
	}
	if h.r.pos != committed {
		t.Fatalf("committed: %+v, was %+v", h.r.pos, committed)
	}
}

func TestCompleteRejects(t *testing.T) {
	h := newWaiting(t)
	h.submit("publish", "publish", "")
	h.step(true)
	adapted := h.r.Status().Actions[1].ID
	refused := func(ctx context.Context, id string, want error) {
		t.Helper()
		committed := h.r.pos
		err := h.r.Complete(ctx, id, review())
		if err == nil || (want != nil && !errors.Is(err, want)) {
			t.Fatalf("Complete(%q) = %v, want %v", id, err, want)
		}
		if want == nil && err.Error() != `durable: action "`+id+`" is not finished from outside` {
			t.Fatalf("Complete(%q) = %v", id, err)
		}
		if h.r.pos != committed {
			t.Fatalf("Complete(%q) committed", id)
		}
	}
	ctx := context.Background()
	refused(ctx, "doc/9/0", ErrUnknownAction)
	refused(ctx, adapted, nil) // pending
	h.step(true)
	refused(ctx, adapted, nil) // finished

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	refused(canceled, "doc/1/0", context.Canceled)
	if err := h.r.Close(); err != nil {
		t.Fatal(err)
	}
	refused(ctx, "doc/1/0", ErrClosed)
}

func TestCompleteWhileActionRuns(t *testing.T) {
	h := newWaiting(t)
	h.submit("publish", "publish", "")
	h.step(true)
	h.pub.onExecute = func() { h.complete("doc/1/0", review()) }
	h.step(true)
	s := h.r.Status()
	if len(s.Actions) != 0 || len(s.Events) != 2 || s.Events[0].ID != "doc/1/0/result" {
		t.Fatalf("status = %+v", s)
	}
}

func TestCompleteWhilePaused(t *testing.T) {
	h := newWaiting(t)
	h.submit("publish", "publish", "")
	h.step(true)
	h.pub.fail = errors.New("connection lost")
	h.stepPaused(h.pub.fail)
	h.complete("doc/1/0", review())
	if s := h.r.Status(); len(s.Events) != 1 || len(s.Actions) != 1 {
		t.Fatalf("status = %+v", s)
	}
}

// alarmClock reports each alarm that is set.
type alarmClock struct {
	engine.Clock
	set chan struct{}
}

func (c alarmClock) Alarm(at time.Time) (<-chan time.Time, func()) {
	fired, stop := c.Clock.Alarm(at)
	select {
	case c.set <- struct{}{}:
	default:
	}
	return fired, stop
}

func TestCompleteWakesRun(t *testing.T) {
	h := newWaiting(t)
	h.submit("remind", "remind", "") // so that a waiting Run sets an alarm
	h.drain()
	handled := make(chan struct{})
	clock := alarmClock{Clock: h.clock, set: make(chan struct{}, 1)}
	cfg := externalConfig(h)
	cfg.Definition = externalDefinition(t, func() { close(handled) })
	cfg.Clock = clock
	reopen(h, cfg)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- h.r.Run(ctx) }()
	<-clock.set

	h.complete("doc/1/0", review())
	select {
	case <-handled:
	case err := <-done:
		t.Fatalf("Run returned early: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("Run was not woken")
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run = %v", err)
	}
}

func TestConcurrentComplete(t *testing.T) {
	h := newWaiting(t)
	start := make(chan struct{})
	results := make(chan error, 2)
	for _, evidence := range []string{`1`, `2`} {
		go func() {
			<-start
			results <- h.r.Complete(context.Background(), "doc/1/0",
				Completion{Result: engine.Result{Type: "reviewed"}, Evidence: json.RawMessage(evidence)})
		}()
	}
	close(start)
	first, second := <-results, <-results
	if first != nil {
		first, second = second, first
	}
	if first != nil || !errors.Is(second, ErrFinished) {
		t.Fatalf("Complete = %v and %v", first, second)
	}
	if got := h.r.Status().Events; len(got) != 1 {
		t.Fatalf("events = %+v", got)
	}
}

func TestOpenRejectsExternal(t *testing.T) {
	h := newHost(t)
	for _, external := range [][]string{
		{""},
		{engine.ActionStartTimer},
		{engine.ActionCancelTimer},
		{reviewAction, reviewAction},
		{"document.publish"},
	} {
		cfg := h.config()
		cfg.Instance, cfg.External = "other", external
		if r, err := Open(cfg); err == nil {
			_ = r.Close()
			t.Errorf("Open with External %q succeeded", external)
		}
	}
}

func TestSnapshotWithoutExternalActionsHasNoDigest(t *testing.T) {
	h := newHost(t)
	h.submit("e1", "approved", "")
	h.drain()
	payload, _, _, err := h.r.store.load("doc")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(payload, []byte(`"evidence"`)) || bytes.Contains(payload, []byte(`"digest"`)) {
		t.Fatalf("snapshot = %s", payload)
	}
}
