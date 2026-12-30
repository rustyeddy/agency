//go:build unix

package internal

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/rustyeddy/agency/engine"
	"github.com/rustyeddy/agency/engine/durable"
)

var mergeTestPins = MergePins{Digest: "d", RunID: "run", Repo: "acme/tiny", Pull: 3, URL: "https://github.com/acme/tiny/pull/3",
	Commit: "candidate", BaseBranch: "main", Base: "base", Method: "merge", Cleanup: "c"}

// fake is GitHub with one pull request.
type fake struct {
	pull          MergePull
	check, read   error
	ready, merge  func(*fake) error
	readies, puts int
}

func newFake(draft bool) *fake {
	return &fake{pull: MergePull{Number: 3, Draft: draft, Head: "candidate", Base: "main"},
		ready: func(f *fake) error { f.pull.Draft = false; return nil },
		merge: func(f *fake) error { f.pull.Merged = true; return nil }}
}

// exact fails unless p is the approved tuple, whole.
func exact(p MergePins) error {
	if p != mergeTestPins {
		return errors.New("not the approved pins")
	}
	return nil
}

func (f *fake) Check(_ context.Context, p MergePins) (MergePull, error) {
	return f.pull, errors.Join(exact(p), f.check)
}
func (f *fake) Read(context.Context, MergePins) (MergePull, error) {
	return f.pull, f.read
}
func (f *fake) MarkReady(context.Context, MergePins) error { f.readies++; return f.ready(f) }
func (f *fake) Merge(_ context.Context, p MergePins) error {
	f.puts++
	if err := exact(p); err != nil {
		return err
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

func (r rig) open() *Merge {
	r.t.Helper()
	w, err := OpenMerge(MergeConfig{Store: r.store, Instance: "merge-1", Host: r.host})
	if err != nil {
		r.t.Fatal(err)
	}
	r.t.Cleanup(func() { w.Close() })
	return w
}

func (r rig) request() (MergeStatus, error) {
	r.t.Helper()
	w := r.open()
	defer w.Close()
	return w.Request(context.Background(), mergeTestPins, r.host.pull.Draft)
}

// again takes up what is saved, as after a restart.
func (r rig) again() (MergeStatus, error) {
	r.t.Helper()
	w := r.open()
	defer w.Close()
	return w.Run(context.Background(), mergeTestPins.Digest)
}

// queue saves the request as Request does, and stops before it is taken up.
func (r rig) queue(w *Merge, event engine.EventType) {
	r.t.Helper()
	encoded, err := json.Marshal(mergeRequest{Pins: mergeTestPins})
	if err != nil {
		r.t.Fatal(err)
	}
	if err := w.runner.Submit(r.t.Context(), engine.Event{ID: "e", Type: event, Target: "merge-1", Data: encoded}); err != nil {
		r.t.Fatal(err)
	}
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
		if err != nil || s.State != MergeMerged || s.Evidence == nil || s.Evidence.Head != "candidate" || s.Evidence.Pull != 3 {
			t.Fatalf("draft %t: %+v, %v", draft, s, err)
		}
		readies := 0
		if draft {
			readies = 1
		}
		r.writes(readies, 1)
		if s, err := r.again(); err != nil || s.State != MergeMerged {
			t.Errorf("again: %+v, %v", s, err)
		}
		if s, err := r.request(); err != nil || s.State != MergeMerged {
			t.Errorf("the same request: %+v, %v", s, err)
		}
		other := mergeTestPins
		other.Digest = "other"
		w := r.open()
		if _, err := w.Request(t.Context(), other, false); err == nil {
			t.Error("another request was taken")
		}
		if _, err := w.Run(t.Context(), other.Digest); err == nil {
			t.Error("taken up by another digest")
		}
		w.Close()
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
			r.queue(w, mergeEventRequested)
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
				if err != nil || s.State != MergeMerged {
					t.Fatalf("%+v, %v", s, err)
				}
				r.writes(0, 1)
				return
			}
			if err != nil || s.State != MergeApproved || s.Refused != check.Error() {
				t.Fatalf("%+v, %v", s, err)
			}
			r.writes(0, 0)
		})
	}
}

// A request that was saved and not yet taken up is seen as active, and only its
// own approval takes it up.
func TestReopenQueued(t *testing.T) {
	for name, takeUp := range map[string]func(rig) (MergeStatus, error){"run": rig.again, "request": rig.request} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t, true)
			dir := t.TempDir()
			store, err := durable.OpenStore(dir)
			if err != nil {
				t.Fatal(err)
			}
			r.store = store
			w := r.open()
			r.queue(w, eventRequestedDraft)
			w.Close()
			if s, found, err := PeekMerge(dir, "merge-1"); err != nil || !found || !s.Active || s.State != MergeApproved || s.Pins != mergeTestPins {
				t.Fatalf("%+v, %t, %v", s, found, err)
			}
			other := mergeTestPins
			other.Digest = "other"
			w = r.open()
			if _, err := w.Request(t.Context(), other, true); err == nil {
				t.Error("another request was taken")
			}
			if _, err := w.Run(t.Context(), other.Digest); err == nil {
				t.Error("taken up by another digest")
			}
			w.Close()
			r.writes(0, 0)
			if s, err := takeUp(r); err != nil || s.State != MergeMerged || s.Active {
				t.Fatalf("%+v, %v", s, err)
			}
			r.writes(1, 1)
		})
	}
}

// Another request does not advance one that is not finished.
func TestAnotherRequestWhileActive(t *testing.T) {
	r := newRig(t, true)
	r.host.ready = func(f *fake) error { f.read = errors.New("lost"); f.pull.Draft = false; return f.read }
	if _, err := r.request(); err == nil {
		t.Fatal("no error")
	}
	r.host.read = nil
	other := mergeTestPins
	other.Digest = "other"
	w := r.open()
	if s, err := w.Request(t.Context(), other, false); err == nil || s.State != MergeReadying {
		t.Fatalf("%+v, %v", s, err)
	}
	r.writes(1, 0)
}

// A pull request seen as merged while it is made ready is judged at once.
func TestMergedWhileReadying(t *testing.T) {
	for head, want := range map[string]engine.State{"candidate": MergeMerged, "other": MergeDiverged} {
		t.Run(head, func(t *testing.T) {
			r := newRig(t, true)
			r.host.ready = func(f *fake) error { f.pull.Draft, f.pull.Merged, f.pull.Head = false, true, head; return nil }
			if s, err := r.request(); err != nil || s.State != want {
				t.Fatalf("%+v, %v", s, err)
			}
			r.writes(1, 0)
		})
	}
}

// draftHost reads the pull request as ready, but the check finds a draft.
type draftHost struct{ *fake }

func (h draftHost) Check(ctx context.Context, p MergePins) (MergePull, error) {
	seen, err := h.fake.Check(ctx, p)
	seen.Draft = true
	return seen, err
}

func TestDraftAtTheLastCheck(t *testing.T) {
	r := newRig(t, false)
	w, err := OpenMerge(MergeConfig{Store: r.store, Instance: "merge-1", Host: draftHost{r.host}})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if s, err := w.Request(t.Context(), mergeTestPins, false); err != nil || s.State != MergeApproved || s.Refused == "" {
		t.Fatalf("%+v, %v", s, err)
	}
	r.writes(0, 0)
}

// The error of a pull request whose head is no longer the approved one does not
// invite a merge by hand.
func TestAdviceForAnotherHead(t *testing.T) {
	for _, draft := range []bool{false, true} {
		r := newRig(t, draft)
		r.host.ready = func(f *fake) error { f.pull.Head = "other"; return nil }
		r.host.merge = func(f *fake) error { f.pull.Head = "other"; return nil }
		for _, try := range []func() (MergeStatus, error){r.request, r.again} {
			if _, err := try(); err == nil || !strings.Contains(err.Error(), "do not") {
				t.Errorf("draft %t: %v", draft, err)
			}
		}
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
		if s, err := r.again(); err != nil || s.State != MergeMerged {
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
	if err != nil || s.State != MergeApproved || s.Refused != "a check is pending" {
		t.Fatalf("%+v, %v", s, err)
	}
	r.writes(1, 0)
	r.host.check = nil
	if s, err := r.request(); err != nil || s.State != MergeMerged {
		t.Fatalf("%+v, %v", s, err)
	}
	r.writes(1, 1)
}

// A check that fails only right after readiness keeps the merge from being
// scheduled.
func TestNoMergeScheduledAfterFailedCheck(t *testing.T) {
	r := newRig(t, true)
	host := &onceHost{fake: r.host}
	r.host.ready = func(f *fake) error { f.pull.Draft, host.fail = false, true; return nil }
	w, err := OpenMerge(MergeConfig{Store: r.store, Instance: "merge-1", Host: host})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if s, err := w.Request(t.Context(), mergeTestPins, true); err != nil || s.State != MergeApproved || s.Refused != "once" {
		t.Fatalf("%+v, %v", s, err)
	}
	r.writes(1, 0)
}

// onceHost fails one check.
type onceHost struct {
	*fake
	fail bool
}

func (h *onceHost) Check(ctx context.Context, p MergePins) (MergePull, error) {
	if h.fail {
		h.fail = false
		return MergePull{}, errors.New("once")
	}
	return h.fake.Check(ctx, p)
}

func TestMergeThatReturnedAnError(t *testing.T) {
	r := newRig(t, false)
	r.host.merge = func(f *fake) error { f.pull.Merged = true; return errors.New("boom") }
	if s, err := r.request(); err != nil || s.State != MergeMerged {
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
	if s, err := r.again(); err != nil || s.State != MergeMerged {
		t.Fatalf("%+v, %v", s, err)
	}
	r.writes(0, 1)
}

func TestMergedOtherwise(t *testing.T) {
	for name, change := range map[string]func(*MergePull){
		"another head": func(p *MergePull) { p.Head = "other" },
		"another base": func(p *MergePull) { p.Base = "trunk" },
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t, false)
			r.host.merge = func(f *fake) error { f.pull.Merged = true; change(&f.pull); return nil }
			s, err := r.request()
			if err != nil || s.State != MergeDiverged || s.Evidence != nil || s.Divergence == nil {
				t.Fatalf("%+v, %v", s, err)
			}
			r.writes(0, 1)
		})
	}
}

func TestAnotherPullRequest(t *testing.T) {
	r := newRig(t, false)
	r.host.pull.Number = 4
	if s, err := r.request(); err != nil || s.State != MergeApproved || !strings.Contains(s.Refused, "#4") {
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
	if s, err := w.Request(ctx, mergeTestPins, false); err != nil || s.State != MergeMerged {
		t.Fatalf("%+v, %v", s, err)
	}
}
