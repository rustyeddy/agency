package admission

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/rustyeddy/agency/engine"
	"github.com/rustyeddy/agency/engine/durable"
)

// host counts the calls and gives the answers it was set up with.
type host struct {
	creates, looks     int
	result             Result
	found              *Result
	createErr, lookErr error
}

func (h *host) Create(context.Context, Pins) (Result, error) {
	h.creates++
	return h.result, h.createErr
}

func (h *host) Look(context.Context, Pins) (*Result, error) {
	h.looks++
	return h.found, h.lookErr
}

const instance = "adm-1"

func pins() Pins {
	return Pins{RunID: "run", Repo: "acme/tiny", Issue: 7, PlanDigest: "digest", Approver: "someone", Base: "base",
		Checkout: []byte("/checkout"), Branch: "agency/issue-7", Path: []byte("/worktree"), Token: "token"}
}

func newStore(t *testing.T, dir string) *durable.Store {
	t.Helper()
	store, err := durable.OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	return store
}

func open(t *testing.T, store *durable.Store, h Host) *Workflow {
	t.Helper()
	w, err := Open(Config{Store: store, Instance: instance, Host: h})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = w.Close() })
	return w
}

func submit(t *testing.T, w *Workflow) {
	t.Helper()
	encoded, err := json.Marshal(request{Pins: pins()})
	if err != nil {
		t.Fatal(err)
	}
	if err := w.runner.Submit(t.Context(), engine.Event{ID: "admission:test", Type: eventRequested, Source: "host",
		Target: instance, Timestamp: time.Now(), Data: encoded}); err != nil {
		t.Fatal(err)
	}
}

func TestPendingCreationIsDoneOnce(t *testing.T) {
	store := newStore(t, t.TempDir())
	h := &host{}
	w := open(t, store, h)
	submit(t, w)
	// The event is handled, and the action is left pending.
	if _, err := w.runner.Step(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}

	w = open(t, store, h)
	for range 2 {
		s, err := w.Request(t.Context(), pins())
		if err != nil || s.State != Created {
			t.Fatalf("%+v: %v", s, err)
		}
	}
	if h.creates != 1 || h.looks != 0 {
		t.Errorf("%d creates, %d looks", h.creates, h.looks)
	}
}

func TestStartedCreationIsReconciled(t *testing.T) {
	for name, tc := range map[string]struct {
		host    host
		creates int
		state   engine.State
		fails   bool
	}{
		"done":      {host{found: &Result{}}, 0, Created, false},
		"nothing":   {host{}, 1, Created, false},
		"uncertain": {host{lookErr: errors.New("half")}, 0, Creating, true},
	} {
		t.Run(name, func(t *testing.T) {
			store := newStore(t, t.TempDir())
			w := open(t, store, &host{createErr: errors.New("cut off")})
			if _, err := w.Request(t.Context(), pins()); err == nil {
				t.Fatal("no error")
			}
			if err := w.Close(); err != nil {
				t.Fatal(err)
			}

			h := tc.host
			s, err := open(t, store, &h).Request(t.Context(), pins())
			if (err != nil) != tc.fails || tc.fails && !errors.Is(err, durable.ErrAmbiguousOutcome) {
				t.Fatalf("%v", err)
			}
			if s.State != tc.state || h.creates != tc.creates || h.looks != 1 {
				t.Errorf("%s, %d creates, %d looks", s.State, h.creates, h.looks)
			}
		})
	}
}

func TestOtherPinsAreRefused(t *testing.T) {
	store := newStore(t, t.TempDir())
	h := &host{createErr: errors.New("cut off")}
	w := open(t, store, h)
	if _, err := w.Request(t.Context(), pins()); err == nil {
		t.Fatal("no error")
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	h = &host{}
	w = open(t, store, h)
	other := pins()
	other.Token = "another"
	s, err := w.Request(t.Context(), other)
	if err == nil || !s.Pins.Equal(pins()) || h.creates != 0 || h.looks != 0 {
		t.Errorf("%+v, %d creates, %d looks: %v", s, h.creates, h.looks, err)
	}
}

func TestReturnedPinsAreACopy(t *testing.T) {
	w := open(t, newStore(t, t.TempDir()), &host{})
	s, err := w.Request(t.Context(), pins())
	if err != nil {
		t.Fatal(err)
	}
	s.Pins.Checkout[0], s.Pins.Path[0] = 'x', 'x'
	s, err = w.Request(t.Context(), pins())
	if err != nil || !s.Pins.Equal(pins()) {
		t.Errorf("%+v: %v", s, err)
	}
}

func TestRefusalIsFinal(t *testing.T) {
	h := &host{result: Result{Refused: "no"}}
	w := open(t, newStore(t, t.TempDir()), h)
	for range 2 {
		s, err := w.Request(t.Context(), pins())
		if err != nil || s.State != Failed || s.Refused != "no" {
			t.Fatalf("%+v: %v", s, err)
		}
	}
	if h.creates != 1 {
		t.Errorf("%d creates", h.creates)
	}
}

func TestUnusableSavedRequestIsNotReplaced(t *testing.T) {
	for name, data := range map[string]string{"unreadable": `{"pins":1}`, "no run": `{"pins":{}}`} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			h := &host{}
			w := open(t, newStore(t, dir), h)
			if err := w.runner.Submit(t.Context(), engine.Event{ID: "admission:test", Type: eventRequested, Source: "host",
				Target: instance, Timestamp: time.Now(), Data: json.RawMessage(data)}); err != nil {
				t.Fatal(err)
			}
			before := files(t, dir)
			if _, err := w.Request(t.Context(), pins()); err == nil {
				t.Fatal("no error")
			}
			if !maps.Equal(before, files(t, dir)) || h.creates != 0 || h.looks != 0 {
				t.Errorf("something was done: %d creates, %d looks", h.creates, h.looks)
			}
		})
	}
}

func TestPinsThatCannotBeSavedAreRefused(t *testing.T) {
	dir := t.TempDir()
	h := &host{}
	w := open(t, newStore(t, dir), h)
	p := pins()
	p.Approver = "\xff"
	before := files(t, dir)
	if _, err := w.Request(t.Context(), p); err == nil || !maps.Equal(before, files(t, dir)) || h.creates != 0 {
		t.Errorf("%d creates: %v", h.creates, err)
	}
}

// files is every file under dir with its content.
func files(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := os.ReadFile(path)
		out[path] = string(data)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestPeekWritesNothing(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "store")
	if _, found, err := Peek(dir, instance); found || err != nil {
		t.Fatal(found, err)
	}
	if _, err := os.Lstat(dir); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Peek made the store: %v", err)
	}
	w := open(t, newStore(t, dir), &host{})
	submit(t, w)
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	before := files(t, dir)
	s, found, err := Peek(dir, instance)
	if err != nil || !found || s.State != Approved || !s.Pins.Equal(pins()) {
		t.Errorf("%+v, %v: %v", s, found, err)
	}
	if after := files(t, dir); !maps.Equal(before, after) {
		t.Error("Peek wrote")
	}
}
