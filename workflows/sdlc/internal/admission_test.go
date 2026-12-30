package internal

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

// admissionTestHost counts the calls and gives the answers it was set up with.
type admissionTestHost struct {
	creates, looks     int
	result             AdmissionResult
	found              *AdmissionResult
	createErr, lookErr error
}

func (h *admissionTestHost) Create(context.Context, AdmissionPins) (AdmissionResult, error) {
	h.creates++
	return h.result, h.createErr
}

func (h *admissionTestHost) Look(context.Context, AdmissionPins) (*AdmissionResult, error) {
	h.looks++
	return h.found, h.lookErr
}

const admissionTestInstance = "adm-1"

func admissionTestPins() AdmissionPins {
	return AdmissionPins{RunID: "run", Repo: "acme/tiny", Issue: 7, PlanDigest: "digest", Approver: "someone", Base: "base",
		Checkout: []byte("/checkout"), Branch: "agency/issue-7", Path: []byte("/worktree"), Token: "token"}
}

func admissionTestNewStore(t *testing.T, dir string) *durable.Store {
	t.Helper()
	store, err := durable.OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	return store
}

func admissionTestOpen(t *testing.T, store *durable.Store, h AdmissionHost) *Admission {
	t.Helper()
	w, err := OpenAdmission(AdmissionConfig{Store: store, Instance: admissionTestInstance, Host: h})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = w.Close() })
	return w
}

func submit(t *testing.T, w *Admission) {
	t.Helper()
	encoded, err := json.Marshal(admissionRequest{Pins: admissionTestPins()})
	if err != nil {
		t.Fatal(err)
	}
	if err := w.runner.Submit(t.Context(), engine.Event{ID: "admission:test", Type: admissionEventRequested, Source: "host",
		Target: admissionTestInstance, Timestamp: time.Now(), Data: encoded}); err != nil {
		t.Fatal(err)
	}
}

func TestPendingCreationIsDoneOnce(t *testing.T) {
	store := admissionTestNewStore(t, t.TempDir())
	h := &admissionTestHost{}
	w := admissionTestOpen(t, store, h)
	submit(t, w)
	// The event is handled, and the action is left pending.
	if _, err := w.runner.Step(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}

	w = admissionTestOpen(t, store, h)
	for range 2 {
		s, err := w.Request(t.Context(), admissionTestPins())
		if err != nil || s.State != AdmissionCreated {
			t.Fatalf("%+v: %v", s, err)
		}
	}
	if h.creates != 1 || h.looks != 0 {
		t.Errorf("%d creates, %d looks", h.creates, h.looks)
	}
}

func TestStartedCreationIsReconciled(t *testing.T) {
	for name, tc := range map[string]struct {
		host    admissionTestHost
		creates int
		state   engine.State
		fails   bool
	}{
		"done":      {admissionTestHost{found: &AdmissionResult{}}, 0, AdmissionCreated, false},
		"nothing":   {admissionTestHost{}, 1, AdmissionCreated, false},
		"uncertain": {admissionTestHost{lookErr: errors.New("half")}, 0, AdmissionCreating, true},
	} {
		t.Run(name, func(t *testing.T) {
			store := admissionTestNewStore(t, t.TempDir())
			w := admissionTestOpen(t, store, &admissionTestHost{createErr: errors.New("cut off")})
			if _, err := w.Request(t.Context(), admissionTestPins()); err == nil {
				t.Fatal("no error")
			}
			if err := w.Close(); err != nil {
				t.Fatal(err)
			}

			h := tc.host
			s, err := admissionTestOpen(t, store, &h).Request(t.Context(), admissionTestPins())
			if (err != nil) != tc.fails || tc.fails && !errors.Is(err, durable.ErrAmbiguousOutcome) {
				t.Fatalf("%v", err)
			}
			if s.State != tc.state || h.creates != tc.creates || h.looks != 1 {
				t.Errorf("%s, %d creates, %d looks", s.State, h.creates, h.looks)
			}
		})
	}
}

func TestAdmissionOtherPinsAreRefused(t *testing.T) {
	store := admissionTestNewStore(t, t.TempDir())
	h := &admissionTestHost{createErr: errors.New("cut off")}
	w := admissionTestOpen(t, store, h)
	if _, err := w.Request(t.Context(), admissionTestPins()); err == nil {
		t.Fatal("no error")
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	h = &admissionTestHost{}
	w = admissionTestOpen(t, store, h)
	other := admissionTestPins()
	other.Token = "another"
	s, err := w.Request(t.Context(), other)
	if err == nil || !s.Pins.Equal(admissionTestPins()) || h.creates != 0 || h.looks != 0 {
		t.Errorf("%+v, %d creates, %d looks: %v", s, h.creates, h.looks, err)
	}
}

func TestReturnedPinsAreACopy(t *testing.T) {
	w := admissionTestOpen(t, admissionTestNewStore(t, t.TempDir()), &admissionTestHost{})
	s, err := w.Request(t.Context(), admissionTestPins())
	if err != nil {
		t.Fatal(err)
	}
	s.Pins.Checkout[0], s.Pins.Path[0] = 'x', 'x'
	s, err = w.Request(t.Context(), admissionTestPins())
	if err != nil || !s.Pins.Equal(admissionTestPins()) {
		t.Errorf("%+v: %v", s, err)
	}
}

func TestRefusalIsFinal(t *testing.T) {
	h := &admissionTestHost{result: AdmissionResult{Refused: "no"}}
	w := admissionTestOpen(t, admissionTestNewStore(t, t.TempDir()), h)
	for range 2 {
		s, err := w.Request(t.Context(), admissionTestPins())
		if err != nil || s.State != AdmissionFailed || s.Refused != "no" {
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
			h := &admissionTestHost{}
			w := admissionTestOpen(t, admissionTestNewStore(t, dir), h)
			if err := w.runner.Submit(t.Context(), engine.Event{ID: "admission:test", Type: admissionEventRequested, Source: "host",
				Target: admissionTestInstance, Timestamp: time.Now(), Data: json.RawMessage(data)}); err != nil {
				t.Fatal(err)
			}
			before := files(t, dir)
			if _, err := w.Request(t.Context(), admissionTestPins()); err == nil {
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
	h := &admissionTestHost{}
	w := admissionTestOpen(t, admissionTestNewStore(t, dir), h)
	p := admissionTestPins()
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
	if _, found, err := PeekAdmission(dir, admissionTestInstance); found || err != nil {
		t.Fatal(found, err)
	}
	if _, err := os.Lstat(dir); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Peek made the store: %v", err)
	}
	w := admissionTestOpen(t, admissionTestNewStore(t, dir), &admissionTestHost{})
	submit(t, w)
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	before := files(t, dir)
	s, found, err := PeekAdmission(dir, admissionTestInstance)
	if err != nil || !found || s.State != AdmissionApproved || !s.Pins.Equal(admissionTestPins()) {
		t.Errorf("%+v, %v: %v", s, found, err)
	}
	if after := files(t, dir); !maps.Equal(before, after) {
		t.Error("Peek wrote")
	}
}
