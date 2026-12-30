//go:build unix

package internal

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/rustyeddy/agency/engine"
	"github.com/rustyeddy/agency/engine/durable"
)

var topicTestRequest = TopicRequest{Digest: "d", RunID: "run", Repo: "acme/tiny", BaseBranch: "main", Base: "b", Branch: "agency/x", Commit: "c"}

// topicTestHost is a fake remote: ref is the commit its branch is at, empty if none.
// head, base and baseBranch are what the local branch and the base have become;
// empty means as approved.
type topicTestHost struct {
	ref                    string
	head, base, baseBranch string
	unreadable, preflight  error
	push                   error
	lost                   bool // The push fails, but takes effect.
	pushes                 int
	pushWritesNothing      bool
	entered, release       chan struct{} // If set, Push waits between them.
}

func (h *topicTestHost) Topic(_ context.Context, r TopicRequest) (bool, error) {
	switch {
	case h.unreadable != nil:
		return false, h.unreadable
	case h.ref != "" && h.ref != r.Commit:
		return false, errors.New("GitHub already has the branch at another commit")
	}
	return h.ref != "", nil
}

func (h *topicTestHost) Preflight(_ context.Context, r TopicRequest) error {
	switch {
	case h.head != "" && h.head != r.Commit:
		return errors.New("the local branch moved")
	case h.base != "" && h.base != r.Base:
		return errors.New("the base moved")
	case h.baseBranch != "" && h.baseBranch != r.BaseBranch:
		return errors.New("the default branch changed")
	}
	return h.preflight
}

func (h *topicTestHost) Push(_ context.Context, r TopicRequest) error {
	h.pushes++
	if h.entered != nil {
		h.entered <- struct{}{}
		<-h.release
	}
	if h.lost {
		h.ref = r.Commit
		return errors.New("connection lost")
	}
	if h.push == nil && !h.pushWritesNothing {
		h.ref = r.Commit
	}
	return h.push
}

func topicTestNewStore(t *testing.T) *durable.Store {
	t.Helper()
	store, err := durable.OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return store
}

func topicTestOpen(t *testing.T, store *durable.Store, h TopicHost) *Topic {
	t.Helper()
	w, err := OpenTopic(TopicConfig{Store: store, Instance: "pub-1", Request: topicTestRequest, Host: h})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { w.Close() })
	return w
}

func TestPublish(t *testing.T) {
	for name, c := range map[string]struct {
		host    topicTestHost
		state   engine.State
		pushed  bool
		pushes  int
		refused string
	}{
		"absent":           {host: topicTestHost{}, state: TopicPublished, pushed: true, pushes: 1},
		"already there":    {host: topicTestHost{ref: "c"}, state: TopicPublished},
		"there, any base":  {host: topicTestHost{ref: "c", preflight: errors.New("stale")}, state: TopicPublished},
		"conflicting":      {host: topicTestHost{ref: "z"}, state: PublicationApproved, refused: "another commit"},
		"unreadable":       {host: topicTestHost{unreadable: errors.New("no answer")}, state: PublicationApproved, refused: "no answer"},
		"failed preflight": {host: topicTestHost{preflight: errors.New("base moved")}, state: PublicationApproved, refused: "base moved"},
		"local head moved": {host: topicTestHost{head: "e"}, state: PublicationApproved, refused: "local branch moved"},
		"base moved":       {host: topicTestHost{base: "e"}, state: PublicationApproved, refused: "base moved"},
		"other base ref":   {host: topicTestHost{baseBranch: "trunk"}, state: PublicationApproved, refused: "default branch changed"},
		"lost outcome":     {host: topicTestHost{lost: true}, state: TopicPublished, pushes: 1},
	} {
		t.Run(name, func(t *testing.T) {
			h := c.host
			out, err := topicTestOpen(t, topicTestNewStore(t), &h).Publish(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if out.State != c.state || out.Pushed != c.pushed || h.pushes != c.pushes || !strings.Contains(out.Refused, c.refused) {
				t.Errorf("%+v, %d pushes", out, h.pushes)
			}
		})
	}
}

// Another call's push is not this one's, and a refusal may be tried again.
func TestPublishAgain(t *testing.T) {
	store, h := topicTestNewStore(t), &topicTestHost{preflight: errors.New("base moved")}
	w := topicTestOpen(t, store, h)
	if out, err := w.Publish(t.Context()); err != nil || out.State != PublicationApproved {
		t.Fatalf("%+v, %v", out, err)
	}
	h.preflight = nil
	if out, err := w.Publish(t.Context()); err != nil || !out.Pushed || out.Refused != "" {
		t.Fatalf("%+v, %v", out, err)
	}
	w.Close()
	if out, err := topicTestOpen(t, store, h).Publish(t.Context()); err != nil || out.State != TopicPublished || out.Pushed || h.pushes != 1 {
		t.Errorf("%+v, %v, %d pushes", out, err, h.pushes)
	}
}

// pending saves a push that has not begun, and closes the publication.
func pending(t *testing.T, store *durable.Store, h *topicTestHost) {
	t.Helper()
	w := topicTestOpen(t, store, h)
	err := w.runner.Submit(t.Context(), engine.Event{ID: "1", Type: topicEventPublish, Source: "host", Target: "pub-1", Data: []byte("{}")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.runner.Step(t.Context()); err != nil {
		t.Fatal(err)
	}
	if a := w.runner.Status().Actions; len(a) != 1 || a[0].Started || h.pushes != 0 {
		t.Fatalf("%+v", a)
	}
	w.Close()
}

func TestReopenPending(t *testing.T) {
	store, h := topicTestNewStore(t), &topicTestHost{}
	pending(t, store, h)
	w := topicTestOpen(t, store, h)
	if h.pushes != 0 {
		t.Fatal("opening pushed")
	}
	if out, err := w.Publish(t.Context()); err != nil || !out.Pushed || h.pushes != 1 {
		t.Errorf("%+v, %v, %d pushes", out, err, h.pushes)
	}
}

// A saved push is checked again before it is made.
func TestReopenPendingMoved(t *testing.T) {
	for name, moved := range map[string]topicTestHost{
		"local head": {head: "e"},
		"base":       {base: "e"},
		"base ref":   {baseBranch: "trunk"},
	} {
		t.Run(name, func(t *testing.T) {
			store, h := topicTestNewStore(t), &topicTestHost{}
			pending(t, store, h)
			*h = moved
			out, err := topicTestOpen(t, store, h).Publish(t.Context())
			if err != nil || out.State != PublicationApproved || out.Refused == "" || out.Pushed || h.pushes != 0 {
				t.Errorf("%+v, %v, %d pushes", out, err, h.pushes)
			}
		})
	}
}

// Of overlapping calls, only one is credited with the one push.
func TestPublishOverlapping(t *testing.T) {
	h := &topicTestHost{entered: make(chan struct{}), release: make(chan struct{})}
	w := topicTestOpen(t, topicTestNewStore(t), h)
	pushed := make(chan bool)
	publish := func() {
		out, err := w.Publish(t.Context())
		if err != nil || out.State != TopicPublished {
			t.Errorf("%+v, %v", out, err)
		}
		pushed <- out.Pushed
	}
	go publish()
	<-h.entered
	go publish()
	// Time for the second call to get as far as it can.
	time.Sleep(50 * time.Millisecond)
	close(h.release)
	if a, b := <-pushed, <-pushed; a == b || h.pushes != 1 {
		t.Errorf("pushed %t and %t, %d pushes", a, b, h.pushes)
	}
}

// A started push is never made again: only the candidate on the remote ends it.
func TestReconcile(t *testing.T) {
	for name, after := range map[string]topicTestHost{
		"absent":      {},
		"conflicting": {ref: "z"},
		"unreadable":  {unreadable: errors.New("no answer")},
	} {
		t.Run(name, func(t *testing.T) {
			store, h := topicTestNewStore(t), &topicTestHost{push: errors.New("the push failed")}
			w := topicTestOpen(t, store, h)
			if _, err := w.Publish(t.Context()); err == nil || !strings.Contains(err.Error(), "the push failed") {
				t.Fatal(err)
			}
			w.Close()
			*h = after
			w = topicTestOpen(t, store, h)
			if _, err := w.Publish(t.Context()); !errors.Is(err, durable.ErrAmbiguousOutcome) || h.pushes != 0 {
				t.Fatalf("%v, %d pushes", err, h.pushes)
			}
			w.Close()
			// It appears after all.
			*h = topicTestHost{ref: "c"}
			if out, err := topicTestOpen(t, store, h).Publish(t.Context()); err != nil || out.State != TopicPublished || out.Pushed || h.pushes != 0 {
				t.Errorf("%+v, %v, %d pushes", out, err, h.pushes)
			}
		})
	}
}

// A push that says it succeeded is not believed without the readback.
func TestUnverifiedSuccess(t *testing.T) {
	h := &topicTestHost{pushWritesNothing: true}
	if out, err := topicTestOpen(t, topicTestNewStore(t), h).Publish(t.Context()); err == nil || out.Pushed || h.pushes != 1 {
		t.Errorf("%+v, %v", out, err)
	}
}

func TestOtherPins(t *testing.T) {
	store, h := topicTestNewStore(t), &topicTestHost{}
	topicTestOpen(t, store, h).Close()
	for name, change := range map[string]func(*TopicRequest){
		"digest": func(r *TopicRequest) { r.Digest = "e" },
		"run":    func(r *TopicRequest) { r.RunID = "other" },
		"repo":   func(r *TopicRequest) { r.Repo = "acme/other" },
		"base":   func(r *TopicRequest) { r.Base = "e" },
		"ref":    func(r *TopicRequest) { r.BaseBranch = "trunk" },
		"topic":  func(r *TopicRequest) { r.Branch = "agency/y" },
		"commit": func(r *TopicRequest) { r.Commit = "e" },
	} {
		other := topicTestRequest
		change(&other)
		if w, err := OpenTopic(TopicConfig{Store: store, Instance: "pub-1", Request: other, Host: h}); err == nil {
			w.Close()
			t.Errorf("%s: opened", name)
		}
	}
	if h.pushes != 0 {
		t.Error("pushed")
	}
}
