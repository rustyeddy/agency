//go:build unix

package flowrun

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rustyeddy/agency/engine/durable"
	"github.com/rustyeddy/agency/internal/catalog"
	"github.com/rustyeddy/agency/internal/content"
	"github.com/rustyeddy/agency/internal/journal"
	"github.com/rustyeddy/agency/internal/model"
)

// of is the n-th request the models got.
func (m *models) of(n int) sent {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.sent[n]
}

// with counts the requests of runs with this input.
func (m *models) with(input string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, s := range m.sent {
		if hasInput(s, input) {
			n++
		}
	}
	return n
}

func hasInput(s sent, input string) bool {
	return strings.Contains(s.prompt, "Workflow input:\n"+input+"\n")
}

// byAgent is the answer that takes a run to its approval.
func byAgent(s sent) string {
	if strings.Contains(s.system, "REVIEWER-INSTRUCTIONS") {
		return answer("passed", "r", "")
	}
	return answer("ready", "r", "DRAFT-ONE")
}

// hosting are the options of a host with a new journal, and its models, whose
// answers depend on the request. A nil reply is byAgent.
func hosting(t *testing.T, c catalog.Catalog, reply func(sent, *http.Request) string) (*models, HostOptions) {
	t.Helper()
	m := newModels(t, "")
	m.reply = func(n int, r *http.Request) string {
		if reply == nil {
			return byAgent(m.of(n))
		}
		return reply(m.of(n), r)
	}
	return m, HostOptions{Catalog: c, Journal: filepath.Join(t.TempDir(), "journal"), onRuntime: m.hook}
}

func openHost(t *testing.T, o HostOptions) *Host {
	t.Helper()
	h, err := OpenHost(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close() })
	return h
}

func closeHost(t *testing.T, h *Host) {
	t.Helper()
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
}

// start starts a run whose input is the text.
func start(t *testing.T, h *Host, input string) string {
	t.Helper()
	data, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	id, err := h.Start(context.Background(), "w", data)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func summary(t *testing.T, h *Host, id string) HostedRun {
	t.Helper()
	for _, r := range h.Runs() {
		if r.RunID == id {
			return r
		}
	}
	t.Fatalf("no run %s", id)
	return HostedRun{}
}

// await waits, with a Watch, until the run is as wanted.
func await(t *testing.T, h *Host, id string, want func(HostedRun) bool) HostedRun {
	t.Helper()
	w := h.Watch()
	defer w.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	for {
		r := summary(t, h, id)
		if want(r) {
			return r
		}
		if _, err := w.Next(ctx); err != nil {
			t.Fatalf("%v: %+v", err, r)
		}
	}
}

func until(t *testing.T, h *Host, id, status string) HostedRun {
	t.Helper()
	return await(t, h, id, func(r HostedRun) bool { return r.Status == status })
}

func granted(reason string) Decision { return Decision{Outcome: "granted", Reason: reason} }

// grant decides the approval of a run at step 3, and waits for its end.
func grant(t *testing.T, h *Host, id string) {
	t.Helper()
	if err := h.Decide(context.Background(), id, 3, granted("ok")); err != nil {
		t.Fatal(err)
	}
	until(t, h, id, statusFinished)
}

func TestHostManyRuns(t *testing.T) {
	for name, limit := range map[string]int{"default": 0, "one": 1} {
		t.Run(name, func(t *testing.T) {
			var under, most atomic.Int32
			m, o := hosting(t, load(t, spec{}), func(s sent, _ *http.Request) string {
				n := under.Add(1)
				defer under.Add(-1)
				for old := most.Load(); n > old && !most.CompareAndSwap(old, n); old = most.Load() {
				}
				time.Sleep(time.Millisecond) // Gives other calls a chance to overlap.
				return byAgent(s)
			})
			o.MaxAgents = limit
			h := openHost(t, o)
			ids := make([]string, 20)
			var wg sync.WaitGroup
			for i := range ids {
				wg.Go(func() {
					id, err := h.Start(context.Background(), "w", nil)
					if err != nil {
						t.Error(err)
					}
					ids[i] = id
				})
			}
			wg.Wait()
			for _, id := range ids {
				until(t, h, id, statusWaiting)
			}
			// Those that wait hold no slot.
			another := start(t, h, "another")
			if r := until(t, h, another, statusWaiting); r.State != "approval" || r.Step != 3 || r.Workflow != "w" || r.Version != "7" {
				t.Errorf("run = %+v", r)
			}
			for _, id := range append(ids, another) {
				wg.Go(func() {
					if err := h.Decide(context.Background(), id, 3, granted("ok")); err != nil {
						t.Error(err)
					}
				})
			}
			wg.Wait()
			for _, id := range append(ids, another) {
				if r := until(t, h, id, statusFinished); r.State != "done" || r.Step != 4 || r.Error != "" {
					t.Errorf("run = %+v", r)
				}
			}
			allowed := limit
			if allowed == 0 {
				allowed = DefaultMaxAgents
			}
			if int(most.Load()) > allowed {
				t.Errorf("%d calls at once", most.Load())
			}
			if m.calls() != 42 {
				t.Errorf("%d calls", m.calls())
			}
			if list := h.Runs(); len(list) != 21 || !slices.IsSortedFunc(list, func(a, b HostedRun) int { return a.StartedAt.Compare(b.StartedAt) }) {
				t.Errorf("runs = %+v", list)
			}
		})
	}
}

// noGoroutines checks that no goroutine of a host is left.
func noGoroutines(t *testing.T) {
	t.Helper()
	buf := make([]byte, 1<<22)
	deadline := time.Now().Add(10 * time.Second)
	for {
		stacks := string(buf[:runtime.Stack(buf, true)])
		if !strings.Contains(stacks, "flowrun.(*Host).carry") {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("goroutines are left: %s", stacks)
		}
		runtime.Gosched()
	}
}

func TestHostClosedAndReopened(t *testing.T) {
	var reopened atomic.Bool
	inCall := make(chan struct{}, 10)
	m, o := hosting(t, load(t, spec{extra: `, "limits": {"max_calls_per_run": 2}`}), func(s sent, r *http.Request) string {
		if !reopened.Load() && hasInput(s, "cut") {
			inCall <- struct{}{}
			<-r.Context().Done()
			return ""
		}
		return byAgent(s)
	})
	o.MaxAgents = 1
	h := openHost(t, o)
	waiting := start(t, h, "waiting")
	until(t, h, waiting, statusWaiting)
	cut := start(t, h, "cut")
	<-inCall // It holds the only slot.
	queued := start(t, h, "queued")
	await(t, h, queued, func(r HostedRun) bool { return r.State == "drafting" && r.Status == statusRunning })
	closeHost(t, h)
	closeHost(t, h)
	noGoroutines(t)

	ctx := context.Background()
	if _, err := h.Start(ctx, "w", nil); !errors.Is(err, ErrHostClosed) {
		t.Errorf("Start: %v", err)
	}
	if err := h.Decide(ctx, waiting, 3, granted("")); !errors.Is(err, ErrHostClosed) {
		t.Errorf("Decide: %v", err)
	}
	if err := h.Resume(ctx, waiting); !errors.Is(err, ErrHostClosed) {
		t.Errorf("Resume: %v", err)
	}
	if _, err := h.Inspect(waiting); !errors.Is(err, ErrHostClosed) {
		t.Errorf("Inspect: %v", err)
	}
	w := h.Watch()
	defer w.Close()
	if _, err := w.Next(ctx); !errors.Is(err, ErrHostClosed) {
		t.Errorf("Next: %v", err)
	}
	for _, id := range []string{waiting, cut, queued} {
		if p := payload(t, o.Journal, "run", id, 1); p["status"] != "running" || p["mode"] != "hosted" {
			t.Errorf("run = %v", p)
		}
		if n := revisions(t, o.Journal, "run", id); n != 1 {
			t.Errorf("run has %d revisions", n)
		}
	}
	want := []string{waiting + "/step-1", waiting + "/step-2", cut + "/step-1"}
	slices.Sort(want)
	if got := records(t, o.Journal, "step"); !slices.Equal(got, want) {
		t.Fatalf("steps = %v, want %v", got, want)
	}
	if p := payload(t, o.Journal, "step", cut+"/step-1", 1); p["status"] != "canceled" {
		t.Errorf("step = %v", p)
	}

	reopened.Store(true)
	h = openHost(t, o)
	if r := summary(t, h, waiting); r.Status != statusWaiting || r.State != "approval" || r.Step != 3 {
		t.Errorf("run = %+v", r)
	}
	// The call that was cut off counts, so the limit is reached at the reviewer.
	if r := until(t, h, cut, statusFailed); !strings.Contains(r.Error, model.ErrBudgetExceeded.Error()) {
		t.Errorf("run = %+v", r)
	}
	until(t, h, queued, statusWaiting)
	grant(t, h, waiting)
	grant(t, h, queued)
	if m.with("waiting") != 2 || m.with("cut") != 2 || m.with("queued") != 2 {
		t.Errorf("calls = %d, %d, %d", m.with("waiting"), m.with("cut"), m.with("queued"))
	}
	for _, step := range []string{waiting + "/step-1", waiting + "/step-2", queued + "/step-1"} {
		if n := revisions(t, o.Journal, "step", step); n != 1 {
			t.Errorf("%s has %d revisions", step, n)
		}
	}
	if n := revisions(t, o.Journal, "step", cut+"/step-1"); n != 2 {
		t.Errorf("the cut step has %d revisions", n)
	}
	for revision, status := range []string{"running", "running", "finished"} {
		if p := payload(t, o.Journal, "run", waiting, revision+1); p["status"] != status || p["mode"] != "hosted" {
			t.Errorf("revision %d = %v", revision+1, p)
		}
	}
}

func TestHostKilledBetweenTheDecisionAndTheCommit(t *testing.T) {
	m, o := hosting(t, load(t, spec{}), nil)
	dir := filepath.Join(t.TempDir(), "copy")
	o.wrapJournal = func(j journal.Journal) journal.Journal {
		return copying{Journal: j, do: func() { copyDir(t, o.Journal, dir) }, when: func(r journal.Record) bool {
			return r.Kind == "step" && strings.HasSuffix(r.ID, "/step-3")
		}}
	}
	h := openHost(t, o)
	id := start(t, h, "x")
	until(t, h, id, statusWaiting)
	grant(t, h, id)
	closeHost(t, h)

	calls := m.calls()
	o.Journal, o.wrapJournal = dir, nil
	h = openHost(t, o)
	if r := summary(t, h, id); r.Status == statusWaiting {
		t.Errorf("run = %+v", r)
	}
	until(t, h, id, statusFinished)
	if m.calls() != calls {
		t.Errorf("%d calls", m.calls()-calls)
	}
	if n := revisions(t, dir, "step", id+"/step-3"); n != 1 {
		t.Errorf("step has %d revisions", n)
	}
	if err := h.Decide(context.Background(), id, 3, granted("ok")); err != nil {
		t.Error(err)
	}
}

func TestHostKilledBeforeTheInstanceExists(t *testing.T) {
	_, o := hosting(t, load(t, spec{}), nil)
	dir := filepath.Join(t.TempDir(), "copy")
	o.wrapJournal = func(j journal.Journal) journal.Journal {
		return copying{Journal: j, do: func() { copyDir(t, o.Journal, dir) },
			when: func(r journal.Record) bool { return r.Kind == "run" && r.Revision == 1 }}
	}
	h := openHost(t, o)
	id := start(t, h, "x")
	closeHost(t, h)

	o.Journal, o.wrapJournal = dir, nil
	h = openHost(t, o)
	until(t, h, id, statusWaiting)
	grant(t, h, id)
	if n := revisions(t, dir, "run", id); n != 3 {
		t.Errorf("run has %d revisions", n)
	}
}

// publishStates has an agent's step after the approval.
const publishStates = `{
 "drafting": {"do": {"agent": "writer"}, "on": {"ready": "reviewing"}, "max_visits": 3, "exhausted": "gave-up"},
 "reviewing": {"do": {"agent": "reviewer"}, "on": {"passed": "approval", "rejected": "drafting"}},
 "approval": {"do": {"approval": "publish"}, "on": {"changes": "drafting", "granted": "publishing"}},
 "publishing": {"do": {"agent": "writer"}, "on": {"ready": "done"}},
 "done": {"end": true},
 "gave-up": {"end": true}
}`

func TestHostDecide(t *testing.T) {
	var hold atomic.Bool
	release := make(chan struct{})
	_, o := hosting(t, load(t, spec{states: publishStates}), func(s sent, r *http.Request) string {
		if hold.Load() {
			select {
			case <-release:
			case <-r.Context().Done():
			}
		}
		return byAgent(s)
	})
	h := openHost(t, o)
	ctx := context.Background()
	id := start(t, h, "x")
	until(t, h, id, statusWaiting)

	before := files(t, o.Journal)
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	for name, tc := range map[string]struct {
		ctx     context.Context
		run     string
		step    uint64
		outcome string
		want    error
	}{
		"unknown run":      {ctx, "nope", 3, "granted", ErrNoRun},
		"unknown step":     {ctx, id, 9, "granted", ErrNotWaiting},
		"step of an agent": {ctx, id, 1, "granted", ErrNotWaiting},
		"unknown outcome":  {ctx, id, 3, "passed", ErrBadOutcome},
		"canceled caller":  {canceled, id, 3, "granted", context.Canceled},
	} {
		if err := h.Decide(tc.ctx, tc.run, tc.step, Decision{Outcome: tc.outcome}); !errors.Is(err, tc.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if !reflect.DeepEqual(files(t, o.Journal), before) {
		t.Error("something was written")
	}

	check := func() {
		t.Helper()
		if err := h.Decide(ctx, id, 3, granted("ok")); err != nil {
			t.Errorf("the same again: %v", err)
		}
		for _, other := range []Decision{granted("else"), {Outcome: "changes", Reason: "ok"}} {
			if err := h.Decide(ctx, id, 3, other); !errors.Is(err, ErrDecided) {
				t.Errorf("another: %v", err)
			}
		}
	}
	// The run cannot finish before it is released.
	hold.Store(true)
	if err := h.Decide(ctx, id, 3, granted("ok")); err != nil {
		t.Fatal(err)
	}
	check()
	if r := summary(t, h, id); r.Status != statusRunning {
		t.Errorf("run = %+v", r)
	}
	close(release)
	until(t, h, id, statusFinished)
	check()
	closeHost(t, h)
	h = openHost(t, o)
	check()
	if n := revisions(t, o.Journal, "step", id+"/step-3"); n != 1 {
		t.Errorf("step has %d revisions", n)
	}
}

func TestHostTwoDecisionsAtOnce(t *testing.T) {
	_, o := hosting(t, load(t, spec{}), nil)
	h := openHost(t, o)
	for range 5 {
		id := start(t, h, "x")
		until(t, h, id, statusWaiting)
		var errs [2]error
		var wg sync.WaitGroup
		for i, outcome := range []string{"granted", "changes"} {
			wg.Go(func() { errs[i] = h.Decide(context.Background(), id, 3, Decision{Outcome: outcome}) })
		}
		wg.Wait()
		accepted := 0
		for _, err := range errs {
			switch {
			case err == nil:
				accepted++
			case !errors.Is(err, ErrDecided):
				t.Error(err)
			}
		}
		if accepted != 1 {
			t.Errorf("%d accepted: %v", accepted, errs)
		}
	}
}

func TestHostFailedRunAndResume(t *testing.T) {
	var valid atomic.Bool
	m, o := hosting(t, load(t, spec{}), func(s sent, _ *http.Request) string {
		if !valid.Load() && hasInput(s, "bad") && strings.Contains(s.system, "REVIEWER-INSTRUCTIONS") {
			return "not an answer"
		}
		return byAgent(s)
	})
	h := openHost(t, o)
	ctx := context.Background()
	bad, good := start(t, h, "bad"), start(t, h, "good")
	r := until(t, h, bad, statusFailed)
	if !strings.Contains(r.Error, model.ErrInvalidAnswer.Error()) || r.State != "reviewing" || r.Step != 2 {
		t.Errorf("run = %+v", r)
	}
	until(t, h, good, statusWaiting)
	if err := h.Resume(ctx, good); err == nil {
		t.Error("a waiting run was resumed")
	}
	if err := h.Resume(ctx, "nope"); !errors.Is(err, ErrNoRun) {
		t.Error(err)
	}
	grant(t, h, good)
	closeHost(t, h)

	calls := m.calls()
	h = openHost(t, o)
	if got := summary(t, h, bad); got.Status != statusFailed || got.Error != r.Error || got.State != "reviewing" {
		t.Errorf("run = %+v", got)
	}
	closeHost(t, h) // No goroutine of it could still call.
	if m.calls() != calls {
		t.Errorf("%d calls", m.calls()-calls)
	}

	valid.Store(true)
	h = openHost(t, o)
	var errs [2]error
	var wg sync.WaitGroup
	for i := range errs {
		wg.Go(func() { errs[i] = h.Resume(ctx, bad) })
	}
	wg.Wait()
	if (errs[0] == nil) == (errs[1] == nil) {
		t.Fatalf("Resume: %v", errs)
	}
	if r := until(t, h, bad, statusWaiting); r.Error != "" {
		t.Errorf("run = %+v", r)
	}
	grant(t, h, bad)
	for revision, status := range []string{"running", "failed", "running", "finished"} {
		if p := payload(t, o.Journal, "run", bad, revision+1); p["status"] != status || p["mode"] != "hosted" {
			t.Errorf("revision %d = %v", revision+1, p)
		}
	}
}

// flaky refuses the record of step 3 while fail is set.
type flaky struct {
	journal.Journal
	fail *atomic.Bool
}

func (f flaky) Append(r journal.Record) error {
	if f.fail.Load() && r.Kind == "step" && strings.HasSuffix(r.ID, "/step-3") {
		return errors.New("disk full")
	}
	return f.Journal.Append(r)
}

// failsAtTheDecision checks that the decision fails the run, and that the run
// can be resumed after mend.
func failsAtTheDecision(t *testing.T, h *Host, id string, mend func(), check func(error) bool) {
	t.Helper()
	ctx := context.Background()
	err := h.Decide(ctx, id, 3, granted("ok"))
	if err == nil || !check(err) {
		t.Fatalf("Decide: %v", err)
	}
	until(t, h, id, statusFailed)
	if err := h.Decide(ctx, id, 3, granted("ok")); !errors.Is(err, ErrNotWaiting) {
		t.Errorf("Decide of a failed run: %v", err)
	}
	mend()
	if err := h.Resume(ctx, id); err != nil {
		t.Fatal(err)
	}
	until(t, h, id, statusWaiting)
	grant(t, h, id)
}

func TestHostJournalThatFailsAtADecision(t *testing.T) {
	_, o := hosting(t, load(t, spec{}), nil)
	fail := new(atomic.Bool)
	o.wrapJournal = func(j journal.Journal) journal.Journal { return flaky{j, fail} }
	h := openHost(t, o)
	id := start(t, h, "x")
	until(t, h, id, statusWaiting)
	fail.Store(true)
	failsAtTheDecision(t, h, id, func() { fail.Store(false) },
		func(err error) bool { return strings.Contains(err.Error(), "disk full") })
}

func TestHostContentMissingAtADecision(t *testing.T) {
	_, o := hosting(t, load(t, spec{}), func(s sent, _ *http.Request) string {
		if strings.Contains(s.system, "REVIEWER-INSTRUCTIONS") {
			return answer("passed", "r", "")
		}
		return answer("ready", "r", largeDraft)
	})
	h := openHost(t, o)
	id := start(t, h, "x")
	until(t, h, id, statusWaiting)
	restore := damage(t, contentFile(t, o.Journal, "DRAFT-ONE-"), true)
	failsAtTheDecision(t, h, id, restore, func(err error) bool { return errors.Is(err, content.ErrMissing) })
}

func TestHostWorkflowRemovedFromTheCatalog(t *testing.T) {
	c := load(t, spec{})
	other := c.Bundles[0]
	other.Workflow.ID = "v"
	c.Bundles = append(c.Bundles, other)
	m, o := hosting(t, c, nil)
	h := openHost(t, o)
	ctx := context.Background()
	gone := start(t, h, "gone")
	stays, err := h.Start(ctx, "v", nil)
	if err != nil {
		t.Fatal(err)
	}
	until(t, h, gone, statusWaiting)
	until(t, h, stays, statusWaiting)
	closeHost(t, h)

	without := o
	without.Catalog.Bundles = []catalog.Bundle{other}
	h = openHost(t, without)
	r := summary(t, h, gone)
	if r.Status != statusFailed || !strings.Contains(r.Error, "not in the catalog any more") || r.State != "approval" {
		t.Errorf("run = %+v", r)
	}
	if err := h.Decide(ctx, gone, 3, granted("ok")); !errors.Is(err, ErrNotWaiting) {
		t.Errorf("Decide: %v", err)
	}
	if err := h.Resume(ctx, gone); err == nil || summary(t, h, gone).Status != statusFailed {
		t.Errorf("Resume: %v", err)
	}
	grant(t, h, stays)
	closeHost(t, h)
	if n := revisions(t, o.Journal, "run", gone); n != 1 {
		t.Errorf("run has %d revisions", n)
	}

	h = openHost(t, o)
	if r := summary(t, h, gone); r.Status != statusWaiting || r.Error != "" {
		t.Errorf("run = %+v", r)
	}
	grant(t, h, gone)
	if m.calls() != 4 {
		t.Errorf("%d calls", m.calls())
	}
}

func TestHostSecondOnTheSameJournal(t *testing.T) {
	_, o := hosting(t, load(t, spec{}), nil)
	h := openHost(t, o)
	id := start(t, h, "x")
	until(t, h, id, statusWaiting)
	before := files(t, o.Journal)
	if second, err := OpenHost(context.Background(), o); !errors.Is(err, durable.ErrLocked) {
		t.Fatalf("OpenHost = %v, %v", second, err)
	}
	if !reflect.DeepEqual(files(t, o.Journal), before) {
		t.Error("something was written")
	}
	grant(t, h, id)
}

// A run that cannot be prepared is still another host's.
func TestHostSecondWithoutTheWorkflow(t *testing.T) {
	c := load(t, spec{})
	other := c.Bundles[0]
	other.Workflow.ID = "v"
	_, o := hosting(t, c, nil)
	h := openHost(t, o)
	id := start(t, h, "x")
	until(t, h, id, statusWaiting)
	before := files(t, o.Journal)
	without := o
	without.Catalog.Bundles = []catalog.Bundle{other}
	if second, err := OpenHost(context.Background(), without); !errors.Is(err, durable.ErrLocked) {
		t.Fatalf("OpenHost = %v, %v", second, err)
	}
	if !reflect.DeepEqual(files(t, o.Journal), before) {
		t.Error("something was written")
	}
	grant(t, h, id)
}

// The owner of a run may fail it between the reading of its record and the
// taking of its instance.
func TestHostRunThatFailedBeforeItWasTaken(t *testing.T) {
	m, o := hosting(t, load(t, spec{}), nil)
	h := openHost(t, o)
	id := start(t, h, "x")
	until(t, h, id, statusWaiting)
	closeHost(t, h)

	calls := m.calls()
	o.onRuntime = func(r *model.Runtime) {
		m.hook(r)
		j, err := journal.Open(o.Journal)
		if err != nil {
			t.Error(err)
			return
		}
		latest, revision, err := latestRun(j, id)
		if err != nil {
			t.Error(err)
			return
		}
		latest.Status, latest.Error = statusFailed, "failed meanwhile"
		if err := (&runner{journal: &watched{Journal: j}}).append("run", id, revision+1, latest.StartedAt, latest); err != nil {
			t.Error(err)
		}
	}
	h = openHost(t, o)
	if r := summary(t, h, id); r.Status != statusFailed || r.Error != "failed meanwhile" {
		t.Errorf("run = %+v", r)
	}
	closeHost(t, h)
	if n := revisions(t, o.Journal, "run", id); n != 2 || m.calls() != calls {
		t.Errorf("%d revisions, %d calls", n, m.calls()-calls)
	}
}

// A run that failed before Close has its final record.
func TestHostClosedAfterAFailedDecision(t *testing.T) {
	_, o := hosting(t, load(t, spec{}), nil)
	fail := new(atomic.Bool)
	o.wrapJournal = func(j journal.Journal) journal.Journal { return flaky{j, fail} }
	h := openHost(t, o)
	id := start(t, h, "x")
	until(t, h, id, statusWaiting)
	fail.Store(true)
	if err := h.Decide(context.Background(), id, 3, granted("ok")); err == nil {
		t.Fatal("no error")
	}
	closeHost(t, h)
	if n := revisions(t, o.Journal, "run", id); n != 2 {
		t.Fatalf("run has %d revisions", n)
	}
	if p := payload(t, o.Journal, "run", id, 2); p["status"] != "failed" {
		t.Errorf("run = %v", p)
	}
}

// A recorded decision that cannot be recovered has failed the run by the time
// OpenHost returns.
func TestHostDecisionThatCannotBeRecovered(t *testing.T) {
	_, o := hosting(t, load(t, spec{}), nil)
	dir := filepath.Join(t.TempDir(), "copy")
	o.wrapJournal = func(j journal.Journal) journal.Journal {
		return copying{Journal: j, do: func() { copyDir(t, o.Journal, dir) }, when: func(r journal.Record) bool {
			return r.Kind == "step" && strings.HasSuffix(r.ID, "/step-3")
		}}
	}
	h := openHost(t, o)
	id := start(t, h, "x")
	until(t, h, id, statusWaiting)
	grant(t, h, id)
	closeHost(t, h)

	fail := new(atomic.Bool)
	fail.Store(true)
	o.Journal = dir
	o.wrapJournal = func(j journal.Journal) journal.Journal { return unreadable{j, fail} }
	h = openHost(t, o)
	if r := summary(t, h, id); r.Status != statusFailed || !strings.Contains(r.Error, "bad sector") {
		t.Errorf("run = %+v", r)
	}
}

// unreadable fails to read the record of step 3, once, when fail is set.
type unreadable struct {
	journal.Journal
	fail *atomic.Bool
}

func (u unreadable) Latest(kind, id string) (journal.Record, error) {
	if kind == "step" && strings.HasSuffix(id, "/step-3") && u.fail.CompareAndSwap(true, false) {
		return journal.Record{}, errors.New("bad sector")
	}
	return u.Journal.Latest(kind, id)
}

func TestHostJournalThatCannotBeReadAtADecision(t *testing.T) {
	_, o := hosting(t, load(t, spec{}), nil)
	fail := new(atomic.Bool)
	o.wrapJournal = func(j journal.Journal) journal.Journal { return unreadable{j, fail} }
	h := openHost(t, o)
	id := start(t, h, "x")
	until(t, h, id, statusWaiting)
	fail.Store(true)
	failsAtTheDecision(t, h, id, func() { fail.Store(false) },
		func(err error) bool { return strings.Contains(err.Error(), "bad sector") })
}

func TestHostClosedWhilePreparing(t *testing.T) {
	m, o := hosting(t, load(t, spec{}), nil)
	var h *Host
	var closing atomic.Bool
	closed := make(chan error, 1)
	o.onRuntime = func(r *model.Runtime) {
		m.hook(r)
		if closing.Load() {
			go func() { closed <- h.Close() }()
			<-h.ctx.Done()
		}
	}
	h = openHost(t, o)
	closing.Store(true)
	if id, err := h.Start(context.Background(), "w", nil); id != "" || !errors.Is(err, ErrHostClosed) {
		t.Errorf("Start = %q, %v", id, err)
	}
	if err := <-closed; err != nil {
		t.Fatal(err)
	}
	if got := records(t, o.Journal, "run"); len(got) != 0 {
		t.Errorf("runs = %v", got)
	}
}

func TestHostWatch(t *testing.T) {
	release := make(chan struct{})
	_, o := hosting(t, load(t, spec{}), func(s sent, r *http.Request) string {
		if hasInput(s, "bad") {
			return "not an answer"
		}
		select {
		case <-release:
		case <-r.Context().Done():
		}
		return byAgent(s)
	})
	h := openHost(t, o)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	unread := h.Watch()
	defer unread.Close()
	w := h.Watch()
	defer w.Close()
	// told reads the watch until it told of the run with this status.
	told := func(id, status string) {
		t.Helper()
		for {
			ids, err := w.Next(ctx)
			if err != nil {
				t.Fatalf("%s: %v", status, err)
			}
			if !slices.IsSorted(ids) {
				t.Errorf("IDs = %v", ids)
			}
			if slices.Contains(ids, id) && summary(t, h, id).Status == status {
				return
			}
		}
	}
	id := start(t, h, "x")
	told(id, statusRunning)
	close(release)
	told(id, statusWaiting)
	if err := h.Decide(ctx, id, 3, granted("ok")); err != nil {
		t.Fatal(err)
	}
	told(id, statusFinished)
	told(start(t, h, "bad"), statusFailed)

	canceled, stop := context.WithCancel(ctx)
	stop()
	idle := h.Watch()
	if _, err := idle.Next(canceled); !errors.Is(err, context.Canceled) {
		t.Errorf("Next: %v", err)
	}
	next := func(w *Watch) <-chan error {
		done := make(chan error, 1)
		go func() {
			_, err := w.Next(ctx)
			done <- err
		}()
		return done
	}
	done := next(idle)
	idle.Close()
	idle.Close()
	if err := <-done; err == nil || errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Next of a closed watch: %v", err)
	}
	open := h.Watch()
	defer open.Close()
	done = next(open)
	closeHost(t, h)
	if err := <-done; !errors.Is(err, ErrHostClosed) {
		t.Errorf("Next of a closed host: %v", err)
	}
}

func TestHostInspect(t *testing.T) {
	large := func(s sent, _ *http.Request) string {
		switch {
		case !strings.Contains(s.system, "REVIEWER-INSTRUCTIONS"):
			return answer("ready", "r", largeDraft)
		case strings.Contains(s.prompt, "BAD-"):
			return "not an answer"
		}
		return answer("passed", "r", largeNotes)
	}
	_, o := hosting(t, load(t, spec{}), large)
	h := openHost(t, o)
	good, bad := start(t, h, largeInput), start(t, h, "BAD-"+largeInput)

	check := func(id, status, input string, outputs int) RunDetail {
		t.Helper()
		until(t, h, id, status)
		d, err := h.Inspect(id)
		if err != nil {
			t.Fatal(err)
		}
		var got string
		if err := json.Unmarshal(d.Input, &got); err != nil || got != input {
			t.Errorf("input = %.80s, %v", d.Input, err)
		}
		if d.Status != status || len(d.Outputs) != outputs || !strings.Contains(string(d.Outputs["drafting"]), largeDraft) {
			t.Errorf("%+v, %d outputs", d.HostedRun, len(d.Outputs))
		}
		if (d.Approval != nil) != (status == statusWaiting) {
			t.Errorf("approval = %v", d.Approval != nil)
		}
		return d
	}
	a := check(good, statusWaiting, largeInput, 2).Approval
	if a == nil || a.Name != "publish" || a.State != "approval" || a.Step != 3 || !slices.Equal(a.Outcomes, []string{"changes", "granted"}) ||
		!strings.Contains(string(a.Input), largeInput) || !strings.Contains(string(a.Outputs["reviewing"]), largeNotes) {
		t.Errorf("approval is not as wanted")
	}
	check(bad, statusFailed, "BAD-"+largeInput, 1)
	grant(t, h, good)
	check(good, statusFinished, largeInput, 3)
	if _, err := h.Inspect("nope"); !errors.Is(err, ErrNoRun) {
		t.Error(err)
	}
}

func TestHostRunsAreNotThoseOfTheCatalog(t *testing.T) {
	c := load(t, spec{})
	m, o := hosting(t, c, nil)
	h := openHost(t, o)
	id := start(t, h, "x")
	until(t, h, id, statusWaiting)
	closeHost(t, h)

	run := options(t, c, m)
	run.Journal = o.Journal
	res, err := Run(context.Background(), run)
	finished(t, res, err)
	list, err := List(o.Journal)
	if err != nil || len(list) != 1 || list[0].RunID != res.RunID {
		t.Errorf("List = %+v, %v", list, err)
	}
	const want = "belongs to the workflow host: it cannot be resumed here"
	if _, err := Load(o.Journal, id); err == nil || err.Error() != fmt.Sprintf("run %s %s", id, want) {
		t.Errorf("Load: %v", err)
	}
	notResumed(t, id, again(run, o.Journal), m, want)

	h = openHost(t, o)
	if list := h.Runs(); len(list) != 1 || list[0].RunID != id {
		t.Errorf("Runs = %+v", list)
	}
}

func TestHostRefusals(t *testing.T) {
	m, o := hosting(t, load(t, spec{}), nil)
	h := openHost(t, o)
	for name, tc := range map[string]struct {
		workflow, input, want string
	}{
		"unknown workflow": {"nope", "", `no workflow "nope"`},
		"bad input":        {"w", "{", "not valid JSON"},
	} {
		id, err := h.Start(context.Background(), tc.workflow, json.RawMessage(tc.input))
		if id != "" || err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %q, %v", name, id, err)
		}
	}
	if len(h.Runs()) != 0 || len(records(t, o.Journal, "run")) != 0 || m.calls() != 0 {
		t.Error("a refused run began")
	}
	o.Journal = ""
	if _, err := OpenHost(context.Background(), o); err == nil {
		t.Error("no journal was accepted")
	}
}
