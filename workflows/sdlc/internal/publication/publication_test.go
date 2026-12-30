//go:build unix

package publication

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/rustyeddy/agency/engine"
	"github.com/rustyeddy/agency/engine/durable"
)

var request = Request{Digest: "d", RunID: "run", Repo: "acme/tiny", BaseBranch: "main", Base: "b", Branch: "agency/x", Commit: "c"}

// host is a fake remote: ref is the commit its branch is at, empty if none.
// head, base and baseBranch are what the local branch and the base have become;
// empty means as approved.
type host struct {
	ref                    string
	head, base, baseBranch string
	unreadable, preflight  error
	push                   error
	lost                   bool // The push fails, but takes effect.
	pushes                 int
	pushWritesNothing      bool
	entered, release       chan struct{} // If set, Push waits between them.
}

func (h *host) Topic(_ context.Context, r Request) (bool, error) {
	switch {
	case h.unreadable != nil:
		return false, h.unreadable
	case h.ref != "" && h.ref != r.Commit:
		return false, errors.New("GitHub already has the branch at another commit")
	}
	return h.ref != "", nil
}

func (h *host) Preflight(_ context.Context, r Request) error {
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

func (h *host) Push(_ context.Context, r Request) error {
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

func newStore(t *testing.T) *durable.Store {
	t.Helper()
	store, err := durable.OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return store
}

func open(t *testing.T, store *durable.Store, h Host) *Workflow {
	t.Helper()
	w, err := Open(Config{Store: store, Instance: "pub-1", Request: request, Host: h})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { w.Close() })
	return w
}

func TestPublish(t *testing.T) {
	for name, c := range map[string]struct {
		host    host
		state   engine.State
		pushed  bool
		pushes  int
		refused string
	}{
		"absent":           {host: host{}, state: Published, pushed: true, pushes: 1},
		"already there":    {host: host{ref: "c"}, state: Published},
		"there, any base":  {host: host{ref: "c", preflight: errors.New("stale")}, state: Published},
		"conflicting":      {host: host{ref: "z"}, state: Approved, refused: "another commit"},
		"unreadable":       {host: host{unreadable: errors.New("no answer")}, state: Approved, refused: "no answer"},
		"failed preflight": {host: host{preflight: errors.New("base moved")}, state: Approved, refused: "base moved"},
		"local head moved": {host: host{head: "e"}, state: Approved, refused: "local branch moved"},
		"base moved":       {host: host{base: "e"}, state: Approved, refused: "base moved"},
		"other base ref":   {host: host{baseBranch: "trunk"}, state: Approved, refused: "default branch changed"},
		"lost outcome":     {host: host{lost: true}, state: Published, pushes: 1},
	} {
		t.Run(name, func(t *testing.T) {
			h := c.host
			out, err := open(t, newStore(t), &h).Publish(t.Context())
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
	store, h := newStore(t), &host{preflight: errors.New("base moved")}
	w := open(t, store, h)
	if out, err := w.Publish(t.Context()); err != nil || out.State != Approved {
		t.Fatalf("%+v, %v", out, err)
	}
	h.preflight = nil
	if out, err := w.Publish(t.Context()); err != nil || !out.Pushed || out.Refused != "" {
		t.Fatalf("%+v, %v", out, err)
	}
	w.Close()
	if out, err := open(t, store, h).Publish(t.Context()); err != nil || out.State != Published || out.Pushed || h.pushes != 1 {
		t.Errorf("%+v, %v, %d pushes", out, err, h.pushes)
	}
}

// pending saves a push that has not begun, and closes the publication.
func pending(t *testing.T, store *durable.Store, h *host) {
	t.Helper()
	w := open(t, store, h)
	err := w.runner.Submit(t.Context(), engine.Event{ID: "1", Type: eventPublish, Source: "host", Target: "pub-1", Data: []byte("{}")})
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
	store, h := newStore(t), &host{}
	pending(t, store, h)
	w := open(t, store, h)
	if h.pushes != 0 {
		t.Fatal("opening pushed")
	}
	if out, err := w.Publish(t.Context()); err != nil || !out.Pushed || h.pushes != 1 {
		t.Errorf("%+v, %v, %d pushes", out, err, h.pushes)
	}
}

// A saved push is checked again before it is made.
func TestReopenPendingMoved(t *testing.T) {
	for name, moved := range map[string]host{
		"local head": {head: "e"},
		"base":       {base: "e"},
		"base ref":   {baseBranch: "trunk"},
	} {
		t.Run(name, func(t *testing.T) {
			store, h := newStore(t), &host{}
			pending(t, store, h)
			*h = moved
			out, err := open(t, store, h).Publish(t.Context())
			if err != nil || out.State != Approved || out.Refused == "" || out.Pushed || h.pushes != 0 {
				t.Errorf("%+v, %v, %d pushes", out, err, h.pushes)
			}
		})
	}
}

// Of overlapping calls, only one is credited with the one push.
func TestPublishOverlapping(t *testing.T) {
	h := &host{entered: make(chan struct{}), release: make(chan struct{})}
	w := open(t, newStore(t), h)
	pushed := make(chan bool)
	publish := func() {
		out, err := w.Publish(t.Context())
		if err != nil || out.State != Published {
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
	for name, after := range map[string]host{
		"absent":      {},
		"conflicting": {ref: "z"},
		"unreadable":  {unreadable: errors.New("no answer")},
	} {
		t.Run(name, func(t *testing.T) {
			store, h := newStore(t), &host{push: errors.New("the push failed")}
			w := open(t, store, h)
			if _, err := w.Publish(t.Context()); err == nil || !strings.Contains(err.Error(), "the push failed") {
				t.Fatal(err)
			}
			w.Close()
			*h = after
			w = open(t, store, h)
			if _, err := w.Publish(t.Context()); !errors.Is(err, durable.ErrAmbiguousOutcome) || h.pushes != 0 {
				t.Fatalf("%v, %d pushes", err, h.pushes)
			}
			w.Close()
			// It appears after all.
			*h = host{ref: "c"}
			if out, err := open(t, store, h).Publish(t.Context()); err != nil || out.State != Published || out.Pushed || h.pushes != 0 {
				t.Errorf("%+v, %v, %d pushes", out, err, h.pushes)
			}
		})
	}
}

// A push that says it succeeded is not believed without the readback.
func TestUnverifiedSuccess(t *testing.T) {
	h := &host{pushWritesNothing: true}
	if out, err := open(t, newStore(t), h).Publish(t.Context()); err == nil || out.Pushed || h.pushes != 1 {
		t.Errorf("%+v, %v", out, err)
	}
}

func TestOtherPins(t *testing.T) {
	store, h := newStore(t), &host{}
	open(t, store, h).Close()
	for name, change := range map[string]func(*Request){
		"digest": func(r *Request) { r.Digest = "e" },
		"run":    func(r *Request) { r.RunID = "other" },
		"repo":   func(r *Request) { r.Repo = "acme/other" },
		"base":   func(r *Request) { r.Base = "e" },
		"ref":    func(r *Request) { r.BaseBranch = "trunk" },
		"topic":  func(r *Request) { r.Branch = "agency/y" },
		"commit": func(r *Request) { r.Commit = "e" },
	} {
		other := request
		change(&other)
		if w, err := Open(Config{Store: store, Instance: "pub-1", Request: other, Host: h}); err == nil {
			w.Close()
			t.Errorf("%s: opened", name)
		}
	}
	if h.pushes != 0 {
		t.Error("pushed")
	}
}
