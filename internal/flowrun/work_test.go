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
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rustyeddy/agency/engine/durable"
	"github.com/rustyeddy/agency/internal/content"
	"github.com/rustyeddy/agency/internal/journal"
)

// brief is the duration of a claim that a test lets expire.
const brief = 100 * time.Millisecond

// workStates has an agent's step, a worker's and an approval. more is added to
// the worker's do.
func workStates(more string) string {
	return `{
 "drafting": {"do": {"agent": "writer"}, "on": {"ready": "building"}},
 "building": {"do": {"worker": "build"` + more + `}, "on": {"broken": "gave-up", "built": "approval"}},
 "approval": {"do": {"approval": "publish"}, "on": {"granted": "done"}},
 "done": {"end": true},
 "gave-up": {"end": true}
}`
}

func working(t *testing.T, more string) (*models, HostOptions) {
	t.Helper()
	return hosting(t, load(t, spec{states: workStates(more)}), nil)
}

// offered waits until the step of a run waits for a worker.
func offered(t *testing.T, h *Host, id string, step uint64) {
	t.Helper()
	await(t, h, id, func(r HostedRun) bool {
		return r.Step == step && r.Status == statusWaiting && r.WaitingFor == "worker"
	})
}

// started starts a run and waits for its worker step.
func started(t *testing.T, h *Host, input string) string {
	t.Helper()
	id := start(t, h, input)
	offered(t, h, id, 2)
	return id
}

func take(t *testing.T, h *Host, id string, step uint64, d time.Duration) Assignment {
	t.Helper()
	a, err := h.Claim(context.Background(), id, step, "process-1", d)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func built() WorkerResult {
	return WorkerResult{Outcome: "built", Reason: "ok", Output: json.RawMessage(`{"n":1}`)}
}

func deliver(t *testing.T, h *Host, a Assignment, w WorkerResult) {
	t.Helper()
	if err := h.Report(context.Background(), a.RunID, a.Step, a.Token, w); err != nil {
		t.Fatal(err)
	}
}

func inspect(t *testing.T, h *Host, id string) RunDetail {
	t.Helper()
	d, err := h.Inspect(id)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestWorkToTheEnd(t *testing.T) {
	large := "BUILT-" + strings.Repeat("b", content.InlineBytes)
	m, o := working(t, "")
	m.reply = func(int, *http.Request) string { return answer("ready", "r", largeDraft) }
	h := openHost(t, o)
	id := started(t, h, largeInput)

	a := take(t, h, id, 2, time.Minute)
	want := Offer{RunID: id, Workflow: "w", Worker: "build", State: "building", Step: 2, Attempt: 1}
	if a.Offer != want || a.Version != "7" || a.Token == "" || !slices.Equal(a.Outcomes, []string{"broken", "built"}) {
		t.Errorf("assignment = %+v", a.Offer)
	}
	if !strings.Contains(string(a.Input), largeInput) || !strings.Contains(string(a.Outputs["drafting"]), largeDraft) {
		t.Error("the worker was not given the values")
	}
	if r := summary(t, h, id); r.Status != statusRunning || r.WaitingFor != "" {
		t.Errorf("run = %+v", r)
	}
	output, err := json.Marshal(large)
	if err != nil {
		t.Fatal(err)
	}
	deliver(t, h, a, WorkerResult{Outcome: "built", Reason: "ok", Output: output})
	if r := summary(t, h, id); r.Status == statusWaiting && r.WaitingFor == "worker" {
		t.Errorf("run = %+v", r)
	}

	r := until(t, h, id, statusWaiting)
	d := inspect(t, h, id)
	if r.WaitingFor != "approval" || d.Approval == nil || d.Work != nil ||
		!strings.Contains(string(d.Approval.Outputs["building"]), large) {
		t.Fatalf("run = %+v", r)
	}
	saved, _, err := h.peek(id)
	if err != nil {
		t.Fatal(err)
	}
	for _, state := range []string{"drafting", "building"} {
		if !content.IsReference(saved.Data.Outputs[state]) {
			t.Errorf("the state holds the output of %s", state)
		}
	}
	reference := func(v any) bool {
		m, ok := v.(map[string]any)
		return ok && m["$content"] != nil
	}
	if first := payload(t, o.Journal, "run", id, 1); !reference(first["input"]) || first["input_stored"] != true {
		t.Errorf("run record input = %.200v", first["input"])
	}
	if agent := payload(t, o.Journal, "step", id+"/step-1", 1); !reference(agent["output"]) {
		t.Errorf("agent record output = %.200v", agent["output"])
	}
	p := payload(t, o.Journal, "step", id+"/step-2", 1)
	if p["kind"] != "worker" || p["name"] != "build" || p["state"] != "building" || p["status"] != "succeeded" ||
		p["outcome"] != "built" || p["reason"] != "ok" || p["worker"] != "process-1" || p["attempt"] != float64(1) ||
		p["started_at"] == nil || p["finished_at"] == nil || p["elapsed_ns"] != nil || p["role"] != nil ||
		p["skills"] != nil || p["settlements"] != nil || p["error"] != nil {
		t.Errorf("record = %v", p)
	}
	if !reference(p["output"]) {
		t.Errorf("record output = %.200v", p["output"])
	}
	contentFile(t, o.Journal, "BUILT-")
	grant(t, h, id)
}

// A worker must never be able to give an approval.
func TestWorkAndApprovalsAreKeptApart(t *testing.T) {
	ctx := context.Background()
	refusedAll := func(h *Host, id string, step uint64) {
		t.Helper()
		_, claim := h.Claim(ctx, id, step, "process-1", 0)
		_, renew := h.Renew(ctx, id, step, "t", 0)
		for name, err := range map[string]error{
			"Claim":      claim,
			"Renew":      renew,
			"Report":     h.Report(ctx, id, step, "t", WorkerResult{Outcome: "granted"}),
			"OfferAgain": h.OfferAgain(ctx, id, step, "operator", "why"),
			"Settle":     h.Settle(ctx, id, step, "operator", "why", WorkerResult{Outcome: "granted"}),
		} {
			if !errors.Is(err, ErrNotOffered) {
				t.Errorf("%s of step %d: %v", name, step, err)
			}
		}
	}

	t.Run("approval", func(t *testing.T) {
		_, o := hosting(t, load(t, spec{}), nil)
		h := openHost(t, o)
		id := start(t, h, "x")
		if r := until(t, h, id, statusWaiting); r.WaitingFor != "approval" {
			t.Errorf("run = %+v", r)
		}
		before := files(t, o.Journal)
		for _, step := range []uint64{1, 3, 9} {
			refusedAll(h, id, step)
		}
		if got := h.Offers(""); len(got) != 0 {
			t.Errorf("offers = %+v", got)
		}
		if !reflect.DeepEqual(files(t, o.Journal), before) {
			t.Error("something was written")
		}
		grant(t, h, id)
	})
	t.Run("worker", func(t *testing.T) {
		_, o := working(t, "")
		h := openHost(t, o)
		id := started(t, h, "x")
		check := func() {
			t.Helper()
			before := files(t, o.Journal)
			for _, outcome := range []string{"built", "granted"} {
				if err := h.Decide(ctx, id, 2, Decision{Outcome: outcome}); !errors.Is(err, ErrNotWaiting) {
					t.Errorf("Decide: %v", err)
				}
			}
			if !reflect.DeepEqual(files(t, o.Journal), before) {
				t.Error("something was written")
			}
		}
		check()
		a := take(t, h, id, 2, time.Minute)
		check()
		deliver(t, h, a, built())
	})
}

func TestWorkClaimedAtOnceAndOffers(t *testing.T) {
	_, o := working(t, "")
	h := openHost(t, o)
	ids := []string{started(t, h, "a"), started(t, h, "b"), started(t, h, "c")}
	offers := func(ids ...string) []Offer {
		list := []Offer{}
		for _, id := range ids {
			list = append(list, Offer{RunID: id, Workflow: "w", Worker: "build", State: "building", Step: 2, Attempt: 1})
		}
		return list
	}
	for _, worker := range []string{"", "build"} {
		if got := h.Offers(worker); !slices.Equal(got, offers(ids...)) {
			t.Errorf("Offers(%q) = %+v", worker, got)
		}
	}
	if got := h.Offers("other"); len(got) != 0 {
		t.Errorf("offers = %+v", got)
	}

	var errs [2]error
	var wg sync.WaitGroup
	for i := range errs {
		wg.Go(func() { _, errs[i] = h.Claim(context.Background(), ids[1], 2, "process", time.Minute) })
	}
	wg.Wait()
	if (errs[0] == nil) == (errs[1] == nil) || !errors.Is(errors.Join(errs[:]...), durable.ErrClaimed) {
		t.Errorf("claims: %v", errs)
	}
	for _, worker := range []string{"", "build"} {
		if got := h.Offers(worker); !slices.Equal(got, offers(ids[0], ids[2])) {
			t.Errorf("Offers(%q) = %+v", worker, got)
		}
	}
	if _, err := h.Claim(context.Background(), ids[0], 2, "", 0); err == nil {
		t.Error("a claim without a name")
	}
	if _, err := h.Claim(context.Background(), ids[0], 2, "p", 2*durable.MaxClaim); err == nil {
		t.Error("a claim that is too long")
	}
	closeHost(t, h)
	if got := h.Offers(""); len(got) != 0 {
		t.Errorf("offers of a closed host = %+v", got)
	}
}

func TestWorkRenewed(t *testing.T) {
	_, o := working(t, "")
	h := openHost(t, o)
	ctx := context.Background()
	id, other := started(t, h, "x"), started(t, h, "other")
	const first = time.Second
	a := take(t, h, id, 2, first)
	expires, err := h.Renew(ctx, id, 2, a.Token, time.Minute)
	if err != nil || !expires.After(a.Expires) {
		t.Fatalf("Renew = %v, %v", expires, err)
	}
	// Claimed later and for as long, so the first expiry is past once it is lost.
	take(t, h, other, 2, first)
	until(t, h, other, statusLost)
	if r := summary(t, h, id); r.Status != statusRunning {
		t.Errorf("run = %+v", r)
	}
	deliver(t, h, a, built())
}

func TestWorkOfferedAgainByItself(t *testing.T) {
	_, o := working(t, `, "attempts": 2`)
	h := openHost(t, o)
	ctx := context.Background()
	id := started(t, h, "x")
	old := take(t, h, id, 2, brief)
	offered(t, h, id, 2)
	if got := h.Offers(""); len(got) != 1 || got[0].Attempt != 2 {
		t.Errorf("offers = %+v", got)
	}
	if _, err := h.Renew(ctx, id, 2, old.Token, 0); !errors.Is(err, durable.ErrClaimEnded) {
		t.Errorf("Renew: %v", err)
	}
	if err := h.Report(ctx, id, 2, old.Token, built()); !errors.Is(err, durable.ErrClaimEnded) {
		t.Errorf("Report: %v", err)
	}
	a := take(t, h, id, 2, time.Minute)
	if a.Attempt != 2 {
		t.Errorf("attempt = %d", a.Attempt)
	}
	deliver(t, h, a, built())
	until(t, h, id, statusWaiting)
	if p := payload(t, o.Journal, "step", id+"/step-2", 1); p["attempt"] != float64(2) || p["settlements"] != nil {
		t.Errorf("record = %v", p)
	}
	if n := revisions(t, o.Journal, "step", id+"/step-2"); n != 1 {
		t.Errorf("step has %d revisions", n)
	}
}

func TestWorkLostAndSettled(t *testing.T) {
	_, o := working(t, "")
	h := openHost(t, o)
	ctx := context.Background()
	id := started(t, h, "x")
	a := take(t, h, id, 2, brief)
	until(t, h, id, statusLost)

	// Another run goes on.
	other := started(t, h, "other")
	if err := h.OfferAgain(ctx, other, 2, "operator", "why"); !errors.Is(err, durable.ErrNotLost) {
		t.Errorf("OfferAgain of a step that is not lost: %v", err)
	}
	if err := h.Settle(ctx, other, 2, "operator", "why", built()); !errors.Is(err, durable.ErrNotLost) {
		t.Errorf("Settle of a step that is not lost: %v", err)
	}
	deliver(t, h, take(t, h, other, 2, time.Minute), built())
	until(t, h, other, statusWaiting)
	grant(t, h, other)

	lost := func() {
		t.Helper()
		if r := summary(t, h, id); r.Status != statusLost || r.WaitingFor != "" || r.Error != "" {
			t.Errorf("run = %+v", r)
		}
		if got := h.Offers(""); len(got) != 0 {
			t.Errorf("offers = %+v", got)
		}
		if _, err := h.Claim(ctx, id, 2, "p", 0); !errors.Is(err, durable.ErrLost) {
			t.Errorf("Claim: %v", err)
		}
		if err := h.Report(ctx, id, 2, a.Token, built()); !errors.Is(err, durable.ErrClaimEnded) {
			t.Errorf("Report: %v", err)
		}
		if err := h.Resume(ctx, id); err == nil {
			t.Error("a lost run was resumed")
		}
	}
	lost()
	closeHost(t, h)
	h = openHost(t, o)
	lost()

	if err := h.OfferAgain(ctx, id, 2, "operator", "restarted"); err != nil {
		t.Fatal(err)
	}
	if r := summary(t, h, id); r.Status != statusWaiting || r.WaitingFor != "worker" {
		t.Errorf("run = %+v", r)
	}
	if again := take(t, h, id, 2, brief); again.Attempt != 2 {
		t.Errorf("attempt = %d", again.Attempt)
	}
	until(t, h, id, statusLost)
	if err := h.Settle(ctx, id, 2, "operator", "done by hand", WorkerResult{Outcome: "granted"}); !errors.Is(err, ErrBadOutcome) {
		t.Errorf("Settle: %v", err)
	}
	if err := h.Settle(ctx, id, 2, "operator", "done by hand", built()); err != nil {
		t.Fatal(err)
	}
	if r := summary(t, h, id); r.Status == statusLost {
		t.Errorf("run = %+v", r)
	}
	until(t, h, id, statusWaiting)
	if err := h.Settle(ctx, id, 2, "operator", "done by hand", built()); err != nil {
		t.Errorf("the same again: %v", err)
	}
	if err := h.Settle(ctx, id, 2, "operator", "x", WorkerResult{Outcome: "broken"}); !errors.Is(err, durable.ErrFinished) {
		t.Errorf("another: %v", err)
	}
	grant(t, h, id)

	p := payload(t, o.Journal, "step", id+"/step-2", 1)
	list, ok := p["settlements"].([]any)
	if !ok || len(list) != 2 || p["outcome"] != "built" || p["attempt"] != float64(2) || p["worker"] != "process-1" {
		t.Fatalf("record = %v", p)
	}
	for i, want := range []struct {
		reason  string
		offered bool
	}{{"restarted", true}, {"done by hand", false}} {
		s := list[i].(map[string]any)
		if s["by"] != "operator" || s["reason"] != want.reason || s["offered"] != want.offered || s["time"] == nil {
			t.Errorf("settlement %d = %v", i, s)
		}
	}
	if n := revisions(t, o.Journal, "step", id+"/step-2"); n != 1 {
		t.Errorf("step has %d revisions", n)
	}
}

func TestWorkHeldWhileClosed(t *testing.T) {
	_, o := working(t, "")
	h := openHost(t, o)
	held, expired := started(t, h, "held"), started(t, h, "expired")
	a := take(t, h, held, 2, time.Minute)
	b := take(t, h, expired, 2, 500*time.Millisecond)
	closeHost(t, h)
	noGoroutines(t)
	time.Sleep(time.Until(b.Expires) + time.Millisecond) // No host could tell of it.

	h = openHost(t, o)
	until(t, h, expired, statusLost)
	if r := summary(t, h, held); r.Status != statusRunning {
		t.Errorf("run = %+v", r)
	}
	deliver(t, h, a, built())
	until(t, h, held, statusWaiting)
	grant(t, h, held)
}

func TestWorkReportedAgain(t *testing.T) {
	_, o := working(t, "")
	fail := new(atomic.Bool)
	o.wrapJournal = func(j journal.Journal) journal.Journal { return flaky{j, fail} }
	h := openHost(t, o)
	ctx := context.Background()

	// check reports the same and other things for a finished step.
	check := func(a Assignment) {
		t.Helper()
		spaced := built()
		spaced.Output = json.RawMessage(` { "n" : 1 } `)
		for _, same := range []WorkerResult{built(), spaced} {
			if err := h.Report(ctx, a.RunID, 2, a.Token, same); err != nil {
				t.Errorf("the same again: %v", err)
			}
		}
		for _, other := range []WorkerResult{
			{Outcome: "broken", Reason: "ok", Output: built().Output},
			{Outcome: "built", Reason: "else", Output: built().Output},
			{Outcome: "built", Reason: "ok"},
			{Outcome: "unknown"},
		} {
			if err := h.Report(ctx, a.RunID, 2, a.Token, other); !errors.Is(err, durable.ErrFinished) {
				t.Errorf("another, %+v: %v", other, err)
			}
		}
		for name, tc := range map[string]struct {
			run   string
			step  uint64
			token string
			want  error
		}{
			"unknown run":   {"nope", 2, a.Token, ErrNoRun},
			"unknown step":  {a.RunID, 9, a.Token, ErrNotOffered},
			"unknown token": {a.RunID, 2, "nope", durable.ErrClaimEnded},
		} {
			if err := h.Report(ctx, tc.run, tc.step, tc.token, built()); !errors.Is(err, tc.want) {
				t.Errorf("%s: %v", name, err)
			}
		}
	}

	id := started(t, h, "x")
	a := take(t, h, id, 2, time.Minute)
	if err := h.Report(ctx, id, 2, "nope", built()); !errors.Is(err, durable.ErrClaimEnded) {
		t.Errorf("unknown token of a held step: %v", err)
	}
	deliver(t, h, a, built())
	check(a)
	until(t, h, id, statusWaiting)
	check(a)
	grant(t, h, id)
	check(a)
	closeHost(t, h)
	h = openHost(t, o)
	check(a)

	failed := started(t, h, "y")
	b := take(t, h, failed, 2, time.Minute)
	deliver(t, h, b, built())
	until(t, h, failed, statusWaiting)
	fail.Store(true)
	if err := h.Decide(ctx, failed, 3, granted("ok")); err == nil {
		t.Fatal("no error")
	}
	until(t, h, failed, statusFailed)
	check(b)
	closeHost(t, h)
	h = openHost(t, o)
	check(b)
}

func TestWorkRefusedReports(t *testing.T) {
	_, o := working(t, "")
	h := openHost(t, o)
	ctx := context.Background()
	id := started(t, h, "x")
	a := take(t, h, id, 2, time.Minute)
	huge := json.RawMessage(`"` + strings.Repeat("x", content.MaxBytes) + `"`)
	for name, tc := range map[string]struct {
		result WorkerResult
		want   error
		text   string
	}{
		"undeclared outcome": {WorkerResult{Outcome: "granted"}, ErrBadOutcome, ""},
		"invalid JSON":       {WorkerResult{Outcome: "built", Output: json.RawMessage("{")}, nil, "not valid JSON"},
		"too large":          {WorkerResult{Outcome: "built", Output: huge}, content.ErrTooLarge, ""},
	} {
		err := h.Report(ctx, id, 2, a.Token, tc.result)
		if err == nil || tc.want != nil && !errors.Is(err, tc.want) || !strings.Contains(err.Error(), tc.text) {
			t.Errorf("%s: %.200v", name, err)
		}
	}
	if r := summary(t, h, id); r.Status != statusRunning || r.Error != "" {
		t.Errorf("run = %+v", r)
	}
	deliver(t, h, a, built())
	until(t, h, id, statusWaiting)
}

func TestWorkKilledBetweenTheCommitAndTheRecord(t *testing.T) {
	m, o := working(t, "")
	dir := filepath.Join(t.TempDir(), "copy")
	o.wrapJournal = func(j journal.Journal) journal.Journal {
		return copying{Journal: j, before: true, do: func() { copyDir(t, o.Journal, dir) }, when: func(r journal.Record) bool {
			return r.Kind == "step" && strings.HasSuffix(r.ID, "/step-2")
		}}
	}
	h := openHost(t, o)
	id := started(t, h, "x")
	deliver(t, h, take(t, h, id, 2, time.Minute), built())
	until(t, h, id, statusWaiting)
	closeHost(t, h)
	if got := records(t, dir, "step"); !slices.Equal(got, []string{id + "/step-1"}) {
		t.Fatalf("steps of the copy = %v", got)
	}

	calls := m.calls()
	o.Journal, o.wrapJournal = dir, nil
	h = openHost(t, o)
	until(t, h, id, statusWaiting)
	if p := payload(t, dir, "step", id+"/step-2", 1); p["kind"] != "worker" || p["outcome"] != "built" {
		t.Errorf("record = %v", p)
	}
	grant(t, h, id)
	if n := revisions(t, dir, "step", id+"/step-2"); n != 1 || m.calls() != calls {
		t.Errorf("%d revisions, %d calls", n, m.calls()-calls)
	}
}

// noWorkRecord refuses the record of step 2 while fail is set.
type noWorkRecord struct {
	journal.Journal
	fail *atomic.Bool
}

func (n noWorkRecord) Append(r journal.Record) error {
	if n.fail.Load() && r.Kind == "step" && strings.HasSuffix(r.ID, "/step-2") {
		return errors.New("disk full")
	}
	return n.Journal.Append(r)
}

func TestWorkRecordThatCannotBeWritten(t *testing.T) {
	_, o := working(t, "")
	fail := new(atomic.Bool)
	o.wrapJournal = func(j journal.Journal) journal.Journal { return noWorkRecord{j, fail} }
	h := openHost(t, o)
	id := started(t, h, "x")
	a := take(t, h, id, 2, time.Minute)
	fail.Store(true)
	deliver(t, h, a, built())
	if r := until(t, h, id, statusFailed); !strings.Contains(r.Error, "disk full") || r.State != "building" {
		t.Errorf("run = %+v", r)
	}
	deliver(t, h, a, built()) // The same again.
	fail.Store(false)
	if err := h.Resume(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	until(t, h, id, statusWaiting)
	if n := revisions(t, o.Journal, "step", id+"/step-2"); n != 1 {
		t.Errorf("step has %d revisions", n)
	}
	grant(t, h, id)
}

func TestWorkContentMissingAtAClaim(t *testing.T) {
	m, o := working(t, "")
	m.reply = func(int, *http.Request) string { return answer("ready", "r", largeDraft) }
	h := openHost(t, o)
	ctx := context.Background()
	id := started(t, h, "x")
	restore := damage(t, contentFile(t, o.Journal, "DRAFT-ONE-"), true)
	if _, err := h.Claim(ctx, id, 2, "p", 0); !errors.Is(err, content.ErrMissing) {
		t.Fatalf("Claim: %v", err)
	}
	// At once, without waiting.
	if r := summary(t, h, id); r.Status != statusFailed || r.WaitingFor != "" || r.Error == "" {
		t.Errorf("run = %+v", r)
	}
	restore()
	if d := inspect(t, h, id); d.Work == nil || d.Work.Attempts != 0 || d.Work.Worker != "" {
		t.Errorf("work = %+v", d.Work)
	}
	_, claim := h.Claim(ctx, id, 2, "p", 0)
	for name, err := range map[string]error{
		"Claim":  claim,
		"Report": h.Report(ctx, id, 2, "t", built()),
		"Settle": h.Settle(ctx, id, 2, "operator", "why", built()),
	} {
		if !errors.Is(err, ErrNotRunning) {
			t.Errorf("%s of a failed run: %v", name, err)
		}
	}
	if err := h.Resume(ctx, id); err != nil {
		t.Fatal(err)
	}
	offered(t, h, id, 2)
	if a := take(t, h, id, 2, time.Minute); a.Attempt != 1 {
		t.Errorf("attempt = %d", a.Attempt)
	}
}

func TestWorkInspected(t *testing.T) {
	_, o := working(t, "")
	fail := new(atomic.Bool)
	o.wrapJournal = func(j journal.Journal) journal.Journal { return flaky{j, fail} }
	h := openHost(t, o)
	ctx := context.Background()
	id := started(t, h, "x")

	var tokens []string
	var shown []any
	check := func(id, status, waitingFor string, work bool) *WorkDetail {
		t.Helper()
		d := inspect(t, h, id)
		if d.Status != status || d.WaitingFor != waitingFor || (d.Work != nil) != work ||
			(d.Approval != nil) != (waitingFor == "approval") {
			t.Fatalf("%s: %+v, %+v", status, d.HostedRun, d.Work)
		}
		shown = append(shown, d, summary(t, h, id), h.Offers(""))
		return d.Work
	}

	w := check(id, statusWaiting, "worker", true)
	if w.Name != "build" || w.State != "building" || w.Step != 2 || w.Attempts != 0 || w.Worker != "" ||
		!w.Expires.IsZero() || w.Lost || !slices.Equal(w.Outcomes, []string{"broken", "built"}) {
		t.Errorf("work = %+v", w)
	}
	a := take(t, h, id, 2, time.Minute)
	tokens = append(tokens, a.Token)
	if w = check(id, statusRunning, "", true); w.Attempts != 1 || w.Worker != "process-1" || !w.Expires.Equal(a.Expires) || w.Lost {
		t.Errorf("work = %+v", w)
	}
	if _, err := h.Renew(ctx, id, 2, a.Token, brief); err != nil {
		t.Fatal(err)
	}
	until(t, h, id, statusLost)
	if w = check(id, statusLost, "", true); !w.Lost || w.Worker != "process-1" || w.Attempts != 1 {
		t.Errorf("work = %+v", w)
	}
	if err := h.OfferAgain(ctx, id, 2, "operator", "why"); err != nil {
		t.Fatal(err)
	}
	if w = check(id, statusWaiting, "worker", true); len(w.Settlements) != 1 || w.Attempts != 1 {
		t.Errorf("work = %+v", w)
	}
	a = take(t, h, id, 2, time.Minute)
	tokens = append(tokens, a.Token)
	deliver(t, h, a, built())
	until(t, h, id, statusWaiting)
	check(id, statusWaiting, "approval", false)
	grant(t, h, id)
	check(id, statusFinished, "", false)

	failed := started(t, h, "y")
	b := take(t, h, failed, 2, time.Minute)
	tokens = append(tokens, b.Token)
	deliver(t, h, b, built())
	until(t, h, failed, statusWaiting)
	fail.Store(true)
	if err := h.Decide(ctx, failed, 3, granted("ok")); err == nil {
		t.Fatal("no error")
	}
	until(t, h, failed, statusFailed)
	check(failed, statusFailed, "", false)

	data, err := json.Marshal(shown)
	if err != nil {
		t.Fatal(err)
	}
	all := string(data) + fmt.Sprintf("%+v", shown)
	for _, token := range tokens {
		if strings.Contains(all, token) {
			t.Error("a token is shown")
		}
	}
}

func TestWorkInACycle(t *testing.T) {
	_, o := hosting(t, load(t, spec{states: `{
 "drafting": {"do": {"agent": "writer"}, "on": {"ready": "building"}},
 "building": {"do": {"worker": "build"}, "on": {"again": "building", "built": "done"}, "max_visits": 3, "exhausted": "done"},
 "done": {"end": true}
}`}), nil)
	h := openHost(t, o)
	id := started(t, h, "x")
	first := take(t, h, id, 2, time.Minute)
	deliver(t, h, first, WorkerResult{Outcome: "again"})
	offered(t, h, id, 3)
	if got := h.Offers(""); len(got) != 1 || got[0].Step != 3 || got[0].State != "building" || got[0].Attempt != 1 {
		t.Errorf("offers = %+v", got)
	}
	deliver(t, h, first, WorkerResult{Outcome: "again"}) // After the next step.
	second := take(t, h, id, 3, time.Minute)
	deliver(t, h, second, built())
	until(t, h, id, statusFinished)
	for step, outcome := range map[int]string{2: "again", 3: "built"} {
		p := payload(t, o.Journal, "step", fmt.Sprintf("%s/step-%d", id, step), 1)
		if p["kind"] != "worker" || p["state"] != "building" || p["outcome"] != outcome {
			t.Errorf("record = %v", p)
		}
	}
}

// Run, which is not hosted, refuses. The command itself is tested by
// TestCatalogRunRefusesAWorkerStep in cmd/agency.
func TestWorkIsRefusedByRun(t *testing.T) {
	m := newModels(t, "")
	o := options(t, load(t, spec{states: workStates("")}), m)
	refused(t, o, m, `state "building" needs worker "build"`)
}
