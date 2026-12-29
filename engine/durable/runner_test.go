package durable

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/rustyeddy/agency/engine"
	"github.com/rustyeddy/agency/engine/enginetest"
)

// host owns one instance, and can restart it on the same directory.
type host struct {
	t       *testing.T
	dir     string
	version string
	clock   *enginetest.Clock
	pub     *publisher
	r       *Runner[document]
}

func newHost(t *testing.T) *host {
	t.Helper()
	h := &host{
		t:       t,
		dir:     t.TempDir(),
		version: "v1",
		clock:   enginetest.NewClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)),
		pub:     &publisher{dir: t.TempDir()},
	}
	h.open()
	t.Cleanup(func() { _ = h.r.Close() })
	return h
}

func (h *host) config() Config[document] {
	h.t.Helper()
	store, err := OpenStore(h.dir)
	if err != nil {
		h.t.Fatal(err)
	}
	def, err := reviewDefinition()
	if err != nil {
		h.t.Fatal(err)
	}
	return Config[document]{
		Store:      store,
		Instance:   "doc",
		Version:    h.version,
		Definition: def,
		Initial:    "draft",
		Adapters:   map[string]Adapter{"document.publish": h.pub},
		Clock:      h.clock,
	}
}

func (h *host) open() {
	h.t.Helper()
	r, err := Open(h.config())
	if err != nil {
		h.t.Fatal(err)
	}
	h.r = r
}

func (h *host) restart() {
	h.t.Helper()
	if err := h.r.Close(); err != nil {
		h.t.Fatal(err)
	}
	h.open()
}

func (h *host) event(id string, typ engine.EventType, data string) engine.Event {
	e := engine.Event{ID: id, Type: typ, Target: "doc", Timestamp: h.clock.Now()}
	if data != "" {
		e.Data = json.RawMessage(data)
	}
	return e
}

func (h *host) submit(id string, typ engine.EventType, data string) {
	h.t.Helper()
	if err := h.r.Submit(context.Background(), h.event(id, typ, data)); err != nil {
		h.t.Fatal(err)
	}
}

func (h *host) step(want bool) {
	h.t.Helper()
	got, err := h.r.Step(context.Background())
	if err != nil || got != want {
		h.t.Fatalf("Step = %v, %v; want %v, nil", got, err, want)
	}
}

func (h *host) stepPaused(cause error) {
	h.t.Helper()
	progressed, err := h.r.Step(context.Background())
	if progressed || !errors.Is(err, ErrPaused) || (cause != nil && !errors.Is(err, cause)) {
		h.t.Fatalf("Step = %v, %v; want paused by %v", progressed, err, cause)
	}
}

func (h *host) drain() {
	h.t.Helper()
	for range 100 {
		progressed, err := h.r.Step(context.Background())
		if err != nil {
			h.t.Fatal(err)
		}
		if !progressed {
			return
		}
	}
	h.t.Fatal("instance does not become idle")
}

func (h *host) crash() {
	h.t.Helper()
	defer func() {
		if recover() == nil {
			h.t.Fatal("Step did not panic")
		}
	}()
	_, _ = h.r.Step(context.Background())
}

func (h *host) check(state engine.State, revision uint64) {
	h.t.Helper()
	s := h.r.Status()
	if s.State != state || s.Revision != revision {
		h.t.Fatalf("state %q revision %d; want %q %d", s.State, s.Revision, state, revision)
	}
}

func (h *host) counts(executes, writes, reconciles int) {
	h.t.Helper()
	if p := h.pub; p.executes != executes || p.writes != writes || p.reconciles != reconciles {
		h.t.Fatalf("executes %d, writes %d, reconciles %d; want %d, %d, %d", p.executes, p.writes, p.reconciles, executes, writes, reconciles)
	}
}

func TestDuplicateDelivery(t *testing.T) {
	h := newHost(t)
	h.submit("e1", "note", "")
	committed := h.r.pos
	h.submit("e1", "note", "")
	h.restart()
	h.submit("e1", "note", "")
	if h.r.pos != committed {
		t.Fatalf("duplicate committed: %+v, was %+v", h.r.pos, committed)
	}
	h.step(true)
	h.submit("e1", "note", "")
	h.restart()
	h.submit("e1", "note", "")
	h.step(false)
	h.check("draft", 1)
}

func TestSubmissionOrderSurvivesRestart(t *testing.T) {
	h := newHost(t)
	h.submit("b", "note", "")
	h.submit("a", "note", "")
	h.restart()
	h.drain()
	if got := h.r.Status().Data.Notes; !slices.Equal(got, []string{"b", "a"}) {
		t.Fatalf("notes = %q", got)
	}
}

func TestSubmitRejects(t *testing.T) {
	h := newHost(t)
	other := h.event("e1", "note", "")
	other.Target = "other"
	for _, e := range []engine.Event{
		other,
		h.event("", "note", ""),
		h.event("e1", "", ""),
		h.event("doc/1/0/result", "note", ""),
	} {
		if err := h.r.Submit(context.Background(), e); err == nil {
			t.Errorf("Submit(%+v) succeeded", e)
		}
	}
}

func TestCrashAfterCommitBeforeDispatch(t *testing.T) {
	h := newHost(t)
	h.submit("e1", "approved", "")
	h.step(true)
	h.restart()
	h.counts(0, 0, 0)
	actions := h.r.Status().Actions
	if len(actions) != 1 || actions[0].ID != "doc/1/0" || actions[0].Started {
		t.Fatalf("actions = %+v", actions)
	}
	h.step(true)
	h.counts(1, 1, 0)
	if _, err := os.Stat(h.pub.path(actions[0].ScheduledAction)); err != nil {
		t.Fatal(err)
	}
}

func TestCrashAfterWriteBeforeRecording(t *testing.T) {
	h := newHost(t)
	h.submit("e1", "approved", "")
	h.step(true)
	h.pub.panicAfter = true
	h.crash()
	h.restart()
	h.pub.panicAfter = false
	h.step(true)
	h.counts(1, 1, 1)
	events := h.r.Status().Events
	if len(events) != 1 || events[0].ID != "doc/1/0/result" || events[0].CauseID != "doc/1/0" {
		t.Fatalf("events = %+v", events)
	}
	h.restart()
	h.drain()
	h.restart()
	h.drain()
	h.check("published", 2)
	if got := h.r.Status().Data.Published; got != 1 {
		t.Fatalf("result delivered %d times", got)
	}
	h.counts(1, 1, 1)
}

func TestInterruptedBeforeWrite(t *testing.T) {
	h := newHost(t)
	h.submit("e1", "approved", "")
	h.step(true)
	h.pub.panicBefore = true
	h.crash()
	h.restart()
	h.pub.panicBefore = false
	h.step(true)
	h.counts(2, 1, 1)
	h.drain()
	h.check("published", 2)
}

func TestAmbiguousOutcome(t *testing.T) {
	h := newHost(t)
	h.submit("e1", "approved", "")
	h.step(true)
	h.pub.panicAfter = true
	h.crash()
	h.pub.panicAfter, h.pub.ambiguous = false, true
	h.restart()
	h.stepPaused(ErrAmbiguousOutcome)
	h.submit("e2", "note", "")
	h.stepPaused(ErrAmbiguousOutcome)
	h.counts(1, 1, 1)
	h.restart()
	h.stepPaused(ErrAmbiguousOutcome)
	h.counts(1, 1, 2)
	h.pub.ambiguous = false
	h.restart()
	h.drain()
	h.check("published", 2)
	h.counts(1, 1, 3)
}

func TestExecuteErrorPauses(t *testing.T) {
	h := newHost(t)
	h.submit("e1", "approved", "")
	h.step(true)
	failure := errors.New("connection lost")
	h.pub.fail = failure
	h.stepPaused(failure)
	h.stepPaused(failure)
	h.counts(1, 0, 0)
	h.pub.fail = nil
	h.restart()
	h.step(true)
	h.counts(2, 1, 1)
}

func TestCancelledExecuteDoesNotPause(t *testing.T) {
	h := newHost(t)
	h.submit("e1", "approved", "")
	h.step(true)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h.pub.onExecute, h.pub.fail = cancel, context.Canceled
	if _, err := h.r.Step(ctx); !errors.Is(err, context.Canceled) || errors.Is(err, ErrPaused) {
		t.Fatalf("Step = %v", err)
	}
	if err := h.r.Status().Err; err != nil {
		t.Fatalf("paused: %v", err)
	}
	h.pub.onExecute, h.pub.fail = nil, nil
	h.step(true)
	h.counts(2, 1, 1)
}

func TestSubmitWhileActionRuns(t *testing.T) {
	h := newHost(t)
	h.submit("e1", "approved", "")
	h.step(true)
	h.pub.onExecute = func() { h.submit("e2", "note", "") }
	h.step(true)
	events := h.r.Status().Events
	if len(events) != 2 || events[0].ID != "e2" || events[1].ID != "doc/1/0/result" {
		t.Fatalf("events = %+v", events)
	}
}

func TestDefinitionVersionMismatch(t *testing.T) {
	h := newHost(t)
	h.submit("e1", "approved", "")
	h.step(true)
	saved := h.r.pos
	h.version = "v2"
	h.restart()
	if err := h.r.Status().Err; !errors.Is(err, ErrDefinitionUnavailable) {
		t.Fatalf("Err = %v", err)
	}
	h.stepPaused(ErrDefinitionUnavailable)
	if err := h.r.Run(context.Background()); !errors.Is(err, ErrPaused) {
		t.Fatalf("Run = %v", err)
	}
	h.counts(0, 0, 0)
	if h.r.pos != saved {
		t.Fatalf("stored state changed: %+v, was %+v", h.r.pos, saved)
	}
	h.version = "v1"
	h.restart()
	h.drain()
	h.check("published", 2)
}

func TestTimerSurvivesRestart(t *testing.T) {
	h := newHost(t)
	h.submit("e1", "review.requested", "")
	h.step(true)
	h.restart()
	h.clock.Advance(59 * time.Minute)
	h.step(false)
	h.clock.Advance(time.Minute)
	h.step(true) // expire
	h.step(true) // handle
	h.step(false)
	h.restart()
	h.clock.Advance(time.Hour)
	h.step(false)
	if got := h.r.Status().Data.Expired; got != 1 {
		t.Fatalf("expired %d times", got)
	}
}

func TestTimerDeadlinePassedWhileClosed(t *testing.T) {
	h := newHost(t)
	h.submit("e1", "review.requested", "")
	h.step(true)
	if err := h.r.Close(); err != nil {
		t.Fatal(err)
	}
	h.clock.Advance(2 * time.Hour)
	h.open()
	h.drain()
	if got := h.r.Status().Data.Expired; got != 1 {
		t.Fatalf("expired %d times", got)
	}
}

func TestCancelledAndOlderGenerationsDoNotFire(t *testing.T) {
	h := newHost(t)
	h.submit("e1", "review.requested", "")
	h.submit("cancel1", "timer.set", `{"cancel":1}`)
	h.drain()
	h.restart()
	h.clock.Advance(2 * time.Hour)
	h.step(false)

	h.submit("cancel5", "timer.set", `{"cancel":5}`)
	h.submit("start5", "timer.set", `{"start":5,"minutes":1}`)
	h.submit("start3", "timer.set", `{"start":3,"minutes":30}`)
	h.submit("start2", "timer.set", `{"start":2,"minutes":1}`)
	h.drain()
	h.restart()
	h.clock.Advance(time.Minute)
	h.step(false)
	h.clock.Advance(time.Hour)
	h.drain()
	if got := h.r.Status().Data.Expired; got != 1 {
		t.Fatalf("expired %d times", got)
	}
	if !h.r.snap.Seen["doc/timer/review/3"] {
		t.Fatal("generation 3 did not fire")
	}
}

func TestRejectedDecisions(t *testing.T) {
	for _, typ := range []engine.EventType{"bad.adapter", "bad.timer"} {
		t.Run(string(typ), func(t *testing.T) {
			h := newHost(t)
			h.submit("e1", typ, "")
			for range 2 {
				h.stepPaused(nil)
				h.check("draft", 0)
				s := h.r.Status()
				if len(s.Events) != 1 || len(s.Actions) != 0 || len(h.r.snap.Timers) != 0 {
					t.Fatalf("status = %+v, timers = %+v", s, h.r.snap.Timers)
				}
				h.restart()
			}
		})
	}
}

func TestOwnership(t *testing.T) {
	h := newHost(t)
	if _, err := Open(h.config()); !errors.Is(err, ErrLocked) {
		t.Fatalf("second Open = %v", err)
	}
	h.restart()
}

func TestStaleCommit(t *testing.T) {
	store, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	now := enginetest.NewClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)).Now()
	base, err := store.append("doc", position{}, []byte(`{"format":1}`), now)
	if err != nil {
		t.Fatal(err)
	}
	first, err := store.append("doc", base, []byte(`{"format":1,"revision":1}`), now)
	if err != nil {
		t.Fatal(err)
	}
	for _, payload := range []string{`{"format":1,"revision":1}`, `{"format":1,"revision":2}`} {
		if _, err := store.append("doc", base, []byte(payload), now); !errors.Is(err, engine.ErrStaleRevision) {
			t.Fatalf("append %s = %v", payload, err)
		}
	}
	payload, latest, found, err := store.load("doc")
	if err != nil || !found || latest != first {
		t.Fatalf("load = %+v, %v, %v", latest, found, err)
	}
	if s, err := decodeSnapshot(payload); err != nil || s.Revision != 1 {
		t.Fatalf("snapshot = %+v, %v", s, err)
	}
}

func TestStaleCommitPausesRunner(t *testing.T) {
	h := newHost(t)
	payload, base, _, err := h.r.store.load("doc")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.r.store.append("doc", base, payload, h.clock.Now()); err != nil {
		t.Fatal(err)
	}
	if err := h.r.Submit(context.Background(), h.event("e1", "note", "")); !errors.Is(err, engine.ErrStaleRevision) {
		t.Fatalf("Submit = %v", err)
	}
	h.stepPaused(engine.ErrStaleRevision)
}

func TestPayloadBytesSurviveRestart(t *testing.T) {
	h := newHost(t)
	data := "{ \n\t\"title\" :   \"<draft>\"  }  "
	h.submit("e1", "note", data)
	h.restart()
	events := h.r.Status().Events
	if len(events) != 1 || !bytes.Equal(events[0].Data, []byte(data)) {
		t.Fatalf("events = %q", events)
	}
}

func TestEmptyInitialState(t *testing.T) {
	h := newHost(t)
	cfg := h.config()
	cfg.Instance, cfg.Initial = "empty", ""
	for range 2 {
		r, err := Open(cfg)
		if err != nil {
			t.Fatal(err)
		}
		if got := r.Status().State; got != "" {
			t.Fatalf("state = %q", got)
		}
		if err := r.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestNonUTF8StringsSurviveRestart(t *testing.T) {
	h := newHost(t)
	cfg := h.config()
	cfg.Instance, cfg.Version, cfg.Initial = "doc\xff", "v\xfe", "state\xfd"
	r, err := Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	e := engine.Event{ID: "e\xff", Type: "note\xfe", Source: "s\xfd", Target: cfg.Instance, CauseID: "c\xfc"}
	if err := r.Submit(context.Background(), e); err != nil {
		t.Fatal(err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	if r, err = Open(cfg); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	if err := r.Submit(context.Background(), e); err != nil {
		t.Fatal(err)
	}
	s := r.Status()
	if s.Err != nil || s.State != cfg.Initial || len(s.Events) != 1 {
		t.Fatalf("status = %+v", s)
	}
	if got := s.Events[0]; got.ID != e.ID || got.Type != e.Type || got.Source != e.Source || got.Target != e.Target || got.CauseID != e.CauseID {
		t.Fatalf("event = %+v", got)
	}
}

func TestRunReturnsPauseWrappingCancellation(t *testing.T) {
	h := newHost(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// A callback that fails because ctx was cancelled pauses the runner.
	def, err := engine.NewDefinition(func(d document) document { return d }, []engine.Transition[document]{
		{From: "draft", Event: "note", To: "draft", Callback: func(*document, engine.Event) ([]engine.Action, error) {
			cancel()
			return nil, ctx.Err()
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	cfg := h.config()
	cfg.Instance, cfg.Definition = "other", def
	r, err := Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	if err := r.Submit(ctx, engine.Event{ID: "e1", Type: "note", Target: "other"}); err != nil {
		t.Fatal(err)
	}
	if err := r.Run(ctx); !errors.Is(err, ErrPaused) || !errors.Is(err, context.Canceled) {
		t.Fatalf("Run = %v", err)
	}
}

func TestRun(t *testing.T) {
	h := newHost(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	executed := make(chan struct{})
	h.pub.onExecute = func() { close(executed) }
	done := make(chan error, 1)
	go func() { done <- h.r.Run(ctx) }()

	h.submit("e1", "approved", "")
	select {
	case <-executed:
	case err := <-done:
		t.Fatalf("Run returned early: %v", err)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run = %v", err)
	}
	h.counts(1, 1, 0)
}
