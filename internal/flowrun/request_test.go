//go:build unix

package flowrun

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/rustyeddy/agency/engine/durable"
	"github.com/rustyeddy/agency/internal/catalog"
	"github.com/rustyeddy/agency/internal/journal"
)

func asked(id, input string) StartRequest {
	return StartRequest{ID: id, Workflow: WorkflowRef{ID: "w", Version: "7"}, Input: json.RawMessage(input)}
}

// once is StartOnce of a request that is taken.
func once(t *testing.T, h *Host, r StartRequest) (HostedRun, bool) {
	t.Helper()
	run, created, err := h.StartOnce(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	return run, created
}

func TestStartOnce(t *testing.T) {
	m, o := hosting(t, load(t, spec{states: oneAgent}), nil)
	h := openHost(t, o)
	r := asked("article-42", `{"a":1,"b":[2]}`)

	var created atomic.Int32
	ids := make([]string, 10)
	var wg sync.WaitGroup
	for i := range ids {
		wg.Go(func() {
			run, began, err := h.StartOnce(context.Background(), r)
			if err != nil {
				t.Error(err)
			}
			if began {
				created.Add(1)
			}
			ids[i] = run.RunID
		})
	}
	wg.Wait()
	id := ids[0]
	for _, other := range ids {
		if other != id {
			t.Fatalf("runs %v", ids)
		}
	}
	until(t, h, id, statusFinished)
	if created.Load() != 1 || m.calls() != 1 || len(h.Runs()) != 1 {
		t.Fatalf("%d created, %d calls, %d runs", created.Load(), m.calls(), len(h.Runs()))
	}
	q, ok := payload(t, o.Journal, "run", id, 1)["request"].(map[string]any)
	if !ok || q["id"] != "article-42" || len(q["sha256"].(string)) != 64 {
		t.Errorf("request = %v", q)
	}
	if p := payload(t, o.Journal, "run", id, revisions(t, o.Journal, "run", id)); p["request"] != nil {
		t.Errorf("last revision = %v", p)
	}

	again := func(r StartRequest) {
		t.Helper()
		run, began := once(t, h, r)
		if began || run.RunID != id {
			t.Errorf("run %+v, created %v", run, began)
		}
	}
	reused := func(r StartRequest) {
		t.Helper()
		if _, _, err := h.StartOnce(context.Background(), r); !errors.Is(err, ErrRequestReused) {
			t.Errorf("err = %v", err)
		}
	}
	spaced := asked("article-42", "{\n \"a\": 1,\t\"b\": [ 2 ] }")
	again(spaced)
	reused(asked("article-42", `{"a":2,"b":[2]}`))
	reused(asked("article-42", ""))
	otherVersion := r
	otherVersion.Workflow.Version = "8"
	reused(otherVersion)

	closeHost(t, h)
	h = openHost(t, o)
	again(r)
	again(spaced)
	reused(asked("article-42", `1`))

	// The workflow leaves the catalog.
	closeHost(t, h)
	gone := load(t, spec{states: oneAgent})
	gone.Bundles[0].Workflow.ID = "v"
	o.Catalog = gone
	h = openHost(t, o)
	again(r)
	if m.calls() != 1 {
		t.Errorf("%d calls", m.calls())
	}
}

func TestStartOnceRefusedLeavesNoTrace(t *testing.T) {
	m, o := hosting(t, load(t, spec{states: oneAgent}), nil)
	h := openHost(t, o)
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	otherVersion := asked("a", `1`)
	otherVersion.Workflow.Version = "8"
	unknown := asked("a", `1`)
	unknown.Workflow.ID = "none"
	for name, tc := range map[string]struct {
		ctx  context.Context
		r    StartRequest
		want error
	}{
		"no ID":           {context.Background(), asked("", `1`), ErrRefused},
		"ID with a slash": {context.Background(), asked("a/b", `1`), ErrRefused},
		"ID with a dot":   {context.Background(), asked(".a", `1`), ErrRefused},
		"bad input":       {context.Background(), asked("a", `{`), ErrRefused},
		"other version":   {context.Background(), otherVersion, ErrNoWorkflow},
		"no workflow":     {context.Background(), unknown, ErrNoWorkflow},
		"canceled":        {canceled, asked("a", `1`), context.Canceled},
	} {
		_, created, err := h.StartOnce(tc.ctx, tc.r)
		if created || !errors.Is(err, tc.want) {
			t.Errorf("%s: %v, %v", name, created, err)
		}
		if tc.want == context.Canceled && errors.Is(err, ErrRefused) {
			t.Errorf("%s: refused: %v", name, err)
		}
	}
	if len(h.Runs()) != 0 || len(records(t, o.Journal, "run")) != 0 || m.calls() != 0 {
		t.Fatal("a refused run began")
	}
	run, created := once(t, h, asked("a", `1`))
	if !created {
		t.Fatal("not created")
	}
	until(t, h, run.RunID, statusFinished)
}

// noWrites is a journal that cannot be written.
type noWrites struct{ journal.Journal }

func (noWrites) Append(journal.Record) error { return errors.New("the disk is full") }

func TestStartOnceJournalErrorIsNoRefusal(t *testing.T) {
	_, o := hosting(t, load(t, spec{states: oneAgent}), nil)
	o.wrapJournal = func(j journal.Journal) journal.Journal { return noWrites{j} }
	h := openHost(t, o)
	_, _, err := h.StartOnce(context.Background(), asked("a", `1`))
	if err == nil || errors.Is(err, ErrRefused) {
		t.Fatalf("err = %v", err)
	}
}

func TestStartOnceFailedAtOnce(t *testing.T) {
	m, o := hosting(t, load(t, spec{states: oneAgent}), nil)
	h := openHost(t, o)
	// No state can be saved.
	write(t, filepath.Join(o.Journal, hostedStoreDir), "no directory")
	run, created := once(t, h, asked("a", `1`))
	if !created || run.Status != statusFailed || run.Error == "" || m.calls() != 0 {
		t.Fatalf("%+v, %v", run, created)
	}
	if again, created := once(t, h, asked("a", `1`)); created || again.RunID != run.RunID {
		t.Errorf("%+v, %v", again, created)
	}
}

// movedOn is a journal in which a run has a record more than was written here, as
// if another process had resumed it.
type movedOn struct{ journal.Journal }

func (j movedOn) Latest(kind, id string) (journal.Record, error) {
	rec, err := j.Journal.Latest(kind, id)
	if kind == "run" {
		rec.Revision++
	}
	return rec, err
}

// A run that began and could not be opened is a run from the first answer on.
func TestStartOnceNotOpened(t *testing.T) {
	m, o := hosting(t, load(t, spec{states: oneAgent}), nil)
	o.wrapJournal = func(j journal.Journal) journal.Journal { return movedOn{j} }
	h := openHost(t, o)
	run, created := once(t, h, asked("a", `1`))
	if !created || run.RunID == "" || run.Status != statusFailed || run.Error == "" || m.calls() != 0 {
		t.Fatalf("%+v, %v", run, created)
	}
	if again, created := once(t, h, asked("a", `1`)); created || again.RunID != run.RunID {
		t.Errorf("%+v, %v", again, created)
	}
}

func TestStartOnceRegistered(t *testing.T) {
	_, o := hosting(t, elsewhere(t, leaveBoth), nil)
	h := openHost(t, o)
	ref := register(t, h, value(t, "w", "1", reviewStates))
	run, created := once(t, h, StartRequest{ID: "a", Workflow: ref})
	if !created || !run.Registered {
		t.Fatalf("%+v, %v", run, created)
	}
	until(t, h, run.RunID, statusWaiting)
}

func TestRegisterRefusals(t *testing.T) {
	_, o := hosting(t, load(t, spec{extra: leaveBoth}), nil)
	h := openHost(t, o)
	for name, tc := range map[string]struct {
		bundle []byte
		also   error
	}{
		"not a bundle": {[]byte(`{`), nil},
		"reserved":     {value(t, "w", "1", reviewStates), ErrReserved},
	} {
		_, _, err := h.Register(context.Background(), tc.bundle)
		if !errors.Is(err, ErrRefused) || tc.also != nil && !errors.Is(err, tc.also) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestHostOnePerJournal(t *testing.T) {
	_, o := hosting(t, load(t, spec{}), nil)
	h := openHost(t, o)
	second, err := OpenHost(context.Background(), o)
	if !errors.Is(err, durable.ErrLocked) {
		t.Fatalf("OpenHost = %v, %v", second, err)
	}
	// Also with another catalog.
	other := o
	other.Catalog = catalog.Catalog{}
	if second, err = OpenHost(context.Background(), other); !errors.Is(err, durable.ErrLocked) {
		t.Fatalf("OpenHost = %v, %v", second, err)
	}
	closeHost(t, h)
	openHost(t, o)
}
