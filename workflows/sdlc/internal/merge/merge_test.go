//go:build unix

package merge

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/rustyeddy/agency/engine"
	"github.com/rustyeddy/agency/engine/durable"
)

var pins = Pins{Digest: "d", RunID: "run", Repo: "acme/tiny", Pull: 3, URL: "https://github.com/acme/tiny/pull/3",
	Commit: "candidate", BaseBranch: "main", Base: "base", Method: "merge", Cleanup: "c"}

// fake is GitHub with one pull request.
type fake struct {
	pull          Pull
	check, read   error
	ready, merge  func(*fake) error
	readies, puts int
}

func newFake(draft bool) *fake {
	return &fake{pull: Pull{Number: 3, Draft: draft, Head: "candidate", Base: "main"},
		ready: func(f *fake) error { f.pull.Draft = false; return nil },
		merge: func(f *fake) error { f.pull.Merged = true; return nil }}
}

func (f *fake) Check(context.Context, Pins) error { return f.check }
func (f *fake) Read(context.Context, Pins) (Pull, error) {
	return f.pull, f.read
}
func (f *fake) MarkReady(context.Context, Pins) error { f.readies++; return f.ready(f) }
func (f *fake) Merge(_ context.Context, p Pins) error {
	f.puts++
	if p.Commit != "candidate" {
		return errors.New("another commit")
	}
	return f.merge(f)
}

type rig struct {
	t     *testing.T
	store *durable.Store
	host  *fake
}

func newRig(t *testing.T, draft bool) rig {
	t.Helper()
	store, err := durable.OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return rig{t: t, store: store, host: newFake(draft)}
}

func (r rig) open() *Workflow {
	r.t.Helper()
	w, err := Open(Config{Store: r.store, Instance: "merge-1", Host: r.host})
	if err != nil {
		r.t.Fatal(err)
	}
	r.t.Cleanup(func() { w.Close() })
	return w
}

func (r rig) request() (Status, error) {
	r.t.Helper()
	w := r.open()
	defer w.Close()
	return w.Request(context.Background(), pins, r.host.pull.Draft)
}

// again takes up what is saved, as after a restart.
func (r rig) again() (Status, error) {
	r.t.Helper()
	w := r.open()
	defer w.Close()
	return w.Run(context.Background())
}

func (r rig) writes(readies, puts int) {
	r.t.Helper()
	if r.host.readies != readies || r.host.puts != puts {
		r.t.Errorf("%d ready, %d merge requests; want %d and %d", r.host.readies, r.host.puts, readies, puts)
	}
}

func TestMerge(t *testing.T) {
	for _, draft := range []bool{false, true} {
		r := newRig(t, draft)
		s, err := r.request()
		if err != nil || s.State != Merged || s.Evidence == nil || s.Evidence.Head != "candidate" || s.Evidence.Pull != 3 {
			t.Fatalf("draft %t: %+v, %v", draft, s, err)
		}
		readies := 0
		if draft {
			readies = 1
		}
		r.writes(readies, 1)
		if s, err := r.again(); err != nil || s.State != Merged {
			t.Errorf("again: %+v, %v", s, err)
		}
		if _, err := r.request(); err == nil {
			t.Error("another request was taken")
		}
		r.writes(readies, 1)
	}
}

// A request that was saved, and whose action did not begin, is carried out after
// the checks.
func TestReopenBeforeDispatch(t *testing.T) {
	for name, check := range map[string]error{"still eligible": nil, "no longer": errors.New("the base moved")} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t, false)
			w := r.open()
			if err := w.runner.Submit(t.Context(), engine.Event{ID: "e", Type: eventRequested, Target: "merge-1",
				Data: []byte(`{"pins":{"digest":"d","pull":3,"commit":"candidate","base_branch":"main","url":"u"}}`)}); err != nil {
				t.Fatal(err)
			}
			if _, err := w.runner.Step(t.Context()); err != nil {
				t.Fatal(err)
			}
			if a := w.runner.Status().Actions; len(a) != 1 || a[0].Started {
				t.Fatalf("%+v", a)
			}
			w.Close()
			r.writes(0, 0)
			r.host.check = check
			s, err := r.again()
			if check == nil {
				if err != nil || s.State != Merged {
					t.Fatalf("%+v, %v", s, err)
				}
				r.writes(0, 1)
				return
			}
			if err != nil || s.State != Approved || s.Refused != check.Error() {
				t.Fatalf("%+v, %v", s, err)
			}
			r.writes(0, 0)
		})
	}
}

func TestLostReadiness(t *testing.T) {
	lost := errors.New("lost")
	t.Run("it was marked", func(t *testing.T) {
		r := newRig(t, true)
		r.host.ready = func(f *fake) error { f.pull.Draft, f.read = false, lost; return lost }
		if _, err := r.request(); !errors.Is(err, lost) {
			t.Fatal(err)
		}
		r.writes(1, 0)
		r.host.read = nil
		if s, err := r.again(); err != nil || s.State != Merged {
			t.Fatalf("%+v, %v", s, err)
		}
		r.writes(1, 1)
	})
	t.Run("not seen", func(t *testing.T) {
		r := newRig(t, true)
		r.host.ready = func(*fake) error { return lost }
		if _, err := r.request(); !errors.Is(err, lost) {
			t.Fatal(err)
		}
		for range 2 {
			if _, err := r.again(); !errors.Is(err, durable.ErrAmbiguousOutcome) {
				t.Fatal(err)
			}
		}
		r.writes(1, 0)
	})
}

func TestChecksAfterReadiness(t *testing.T) {
	r := newRig(t, true)
	r.host.ready = func(f *fake) error { f.pull.Draft, f.check = false, errors.New("a check is pending"); return nil }
	s, err := r.request()
	if err != nil || s.State != Approved || s.Refused != "a check is pending" {
		t.Fatalf("%+v, %v", s, err)
	}
	r.writes(1, 0)
	r.host.check = nil
	if s, err := r.request(); err != nil || s.State != Merged {
		t.Fatalf("%+v, %v", s, err)
	}
	r.writes(1, 1)
}

func TestMergeThatReturnedAnError(t *testing.T) {
	r := newRig(t, false)
	r.host.merge = func(f *fake) error { f.pull.Merged = true; return errors.New("boom") }
	if s, err := r.request(); err != nil || s.State != Merged {
		t.Fatalf("%+v, %v", s, err)
	}
	r.writes(0, 1)
}

func TestAmbiguousMerge(t *testing.T) {
	boom := errors.New("boom")
	r := newRig(t, false)
	r.host.merge = func(*fake) error { return boom }
	if _, err := r.request(); !errors.Is(err, boom) || !strings.Contains(err.Error(), "is not merged") {
		t.Fatal(err)
	}
	// Still open: neither a restart nor another request sends it again.
	if _, err := r.again(); !errors.Is(err, durable.ErrAmbiguousOutcome) {
		t.Fatal(err)
	}
	if _, err := r.request(); !errors.Is(err, durable.ErrAmbiguousOutcome) {
		t.Fatal(err)
	}
	r.host.read = boom
	if _, err := r.again(); !errors.Is(err, boom) {
		t.Fatal(err)
	}
	r.writes(0, 1)
	r.host.read, r.host.pull.Merged = nil, true
	if s, err := r.again(); err != nil || s.State != Merged {
		t.Fatalf("%+v, %v", s, err)
	}
	r.writes(0, 1)
}

func TestMergedOtherwise(t *testing.T) {
	for name, change := range map[string]func(*Pull){
		"another head": func(p *Pull) { p.Head = "other" },
		"another base": func(p *Pull) { p.Base = "trunk" },
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t, false)
			r.host.merge = func(f *fake) error { f.pull.Merged = true; change(&f.pull); return nil }
			s, err := r.request()
			if err != nil || s.State != Diverged || s.Evidence != nil || s.Divergence == nil {
				t.Fatalf("%+v, %v", s, err)
			}
			r.writes(0, 1)
		})
	}
}

func TestAnotherPullRequest(t *testing.T) {
	r := newRig(t, false)
	r.host.pull.Number = 4
	if s, err := r.request(); err != nil || s.State != Approved || !strings.Contains(s.Refused, "#4") {
		t.Fatalf("%+v, %v", s, err)
	}
	r.writes(0, 0)
}

func TestMergeVerifiedAfterCancel(t *testing.T) {
	r := newRig(t, false)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r.host.merge = func(f *fake) error { f.pull.Merged = true; cancel(); return ctx.Err() }
	w := r.open()
	if s, err := w.Request(ctx, pins, false); err != nil || s.State != Merged {
		t.Fatalf("%+v, %v", s, err)
	}
}
