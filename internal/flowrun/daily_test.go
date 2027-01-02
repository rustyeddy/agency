//go:build unix

package flowrun

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rustyeddy/agency/accounting"
	"github.com/rustyeddy/agency/engine/durable"
	"github.com/rustyeddy/agency/internal/catalog"
	"github.com/rustyeddy/agency/internal/model"
)

// dayClock is the system's clocks, moved on by what a test says.
type dayClock struct {
	mu    sync.Mutex
	moved time.Duration
	reads int
}

func (c *dayClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.reads++
	return time.Now().Add(c.moved)
}

func (c *dayClock) Monotonic() time.Duration { return 0 }

func (c *dayClock) move(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.moved += d
}

func (c *dayClock) looks() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.reads
}

// noonZone is a zone where it is now between 12 and 13 o'clock, so that no day
// ends while a test runs. The sign of an Etc zone is the reverse of its offset.
func noonZone() string {
	offset := 12 - time.Now().UTC().Hour()
	if offset == 0 {
		return "Etc/GMT"
	}
	return fmt.Sprintf("Etc/GMT%+d", -offset)
}

// dailyCapped is the operator's field of a daily cap.
func dailyCapped(tokens int, usd float64) string {
	return fmt.Sprintf(`, "daily": {"max_tokens": %d, "max_cost_usd": %g, "time_zone": %q}`, tokens, usd, noonZone())
}

// cappedHost is hosting with a test clock that is looked at every millisecond.
// Each call of the models uses 2 tokens.
func cappedHost(t *testing.T, s spec, reply func(sent, *http.Request) string) (*models, HostOptions, *dayClock) {
	t.Helper()
	m, o := hosting(t, load(t, s), reply)
	clock := &dayClock{}
	o.clock, o.capPoll = clock, time.Millisecond
	return m, o, clock
}

// onCap waits until a run waits for the daily cap.
func onCap(t *testing.T, h *Host, id string) HostedRun {
	t.Helper()
	return await(t, h, id, func(r HostedRun) bool { return r.Status == statusWaiting && r.WaitingFor == "daily_cap" })
}

func onApproval(t *testing.T, h *Host, id string) {
	t.Helper()
	await(t, h, id, func(r HostedRun) bool { return r.Status == statusWaiting && r.WaitingFor == "approval" })
}

func today(t *testing.T, h *Host) DayUsage {
	t.Helper()
	u, ok := h.Today()
	if !ok {
		t.Fatal("no daily cap")
	}
	return u
}

// stillCalls checks, over many looks at the clock, that no model is called.
func stillCalls(t *testing.T, m *models, want int) {
	t.Helper()
	time.Sleep(20 * time.Millisecond)
	if n := m.calls(); n != want {
		t.Errorf("%d calls, want %d", n, want)
	}
}

// toldOfCap reads the watch until the run is at its agent step, lets the cap be
// reached, and reads until the watch tells of the run as waiting for it. The
// run must have no other change after reach than that wait.
func toldOfCap(t *testing.T, h *Host, w *Watch, id string, reach func()) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	told := func(want func(HostedRun) bool) {
		t.Helper()
		for {
			ids, err := w.Next(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if slices.Contains(ids, id) && want(summary(t, h, id)) {
				return
			}
		}
	}
	told(func(r HostedRun) bool { return r.Status == statusRunning && r.State == "drafting" })
	reach()
	told(func(r HostedRun) bool { return r.Status == statusWaiting && r.WaitingFor == "daily_cap" })
}

// The calls are added in another order after a restart.
func TestDailyCapSumInAnyOrder(t *testing.T) {
	for _, costs := range [][]float64{{0.7, 0.2, 0.1}, {0.1, 0.2, 0.7}} {
		var o HostOptions
		o.Catalog.Operator.Daily = &catalog.Daily{MaxTokens: 100, MaxCostUSD: 1, TimeZone: noonZone()}
		c, err := newDailyCap(o)
		if err != nil {
			t.Fatal(err)
		}
		for _, cost := range costs {
			c.add(time.Now(), accounting.Call{CostUSD: &cost})
		}
		if u := c.usage(); u.CostUSD != 1 || !u.Reached {
			t.Errorf("%v: today = %+v", costs, u)
		}
	}
}

// A record that does not say it is final does not let calls be passed over, and
// a call must be of the run it is kept under.
func TestDailyCapReplayChecksRecords(t *testing.T) {
	_, o, _ := cappedHost(t, spec{extra: dailyCapped(1000, 1000)}, nil)
	h := openHost(t, o)
	id := start(t, h, "x")
	onApproval(t, h, id)
	before := today(t, h)
	closeHost(t, h)

	// change rewrites the payload in the file of a record.
	change := func(kind, field string, value any) {
		t.Helper()
		files, err := filepath.Glob(filepath.Join(o.Journal, "records", kind, "*", "*.json"))
		if err != nil || len(files) == 0 {
			t.Fatal(files, err)
		}
		data, err := os.ReadFile(files[0])
		if err != nil {
			t.Fatal(err)
		}
		var rec, p map[string]any
		if err := json.Unmarshal(data, &rec); err != nil {
			t.Fatal(err)
		}
		p, ok := rec["payload"].(map[string]any)
		if !ok {
			t.Fatalf("record = %s", data)
		}
		p[field] = value
		if data, err = json.Marshal(rec); err == nil {
			err = os.WriteFile(files[0], data, 0o600)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	// A run record without a known status or an end.
	change("run", "status", "")
	h = openHost(t, o)
	if u := today(t, h); u != before {
		t.Errorf("today = %+v, want %+v", u, before)
	}
	closeHost(t, h)

	change("model_call", "run_id", "other")
	second, err := OpenHost(context.Background(), o)
	if err == nil {
		_ = second.Close()
		t.Fatal("the host opened")
	}
	if !strings.Contains(err.Error(), `belongs to run "other"`) {
		t.Error(err)
	}
}

func TestDailyCapReached(t *testing.T) {
	// Each call costs 2 dollars.
	const dear = `{"provider": "claude", "model": "m", "input_usd_per_mtok": 1000000, "output_usd_per_mtok": 1000000}`
	for name, tc := range map[string]struct {
		s    spec
		cost float64
	}{
		"tokens":  {spec{extra: dailyCapped(2, 1000)}, 0},
		"dollars": {spec{extra: dailyCapped(1000000, 2), llm: dear}, 2},
	} {
		t.Run(name, func(t *testing.T) {
			inCall, release := make(chan struct{}, 1), make(chan struct{})
			m, o, _ := cappedHost(t, tc.s, func(s sent, r *http.Request) string {
				inCall <- struct{}{}
				select {
				case <-release:
				case <-r.Context().Done():
				}
				return byAgent(s)
			})
			o.MaxAgents = 1
			h := openHost(t, o)
			id := start(t, h, "x")
			<-inCall // Its call holds the only slot, and will reach the cap.
			w := h.Watch()
			defer w.Close()
			second := start(t, h, "y")
			toldOfCap(t, h, w, second, func() { close(release) })
			if r := onCap(t, h, id); r.State != "reviewing" || r.Step != 2 || r.Error != "" {
				t.Errorf("run = %+v", r)
			}
			if d := inspect(t, h, id); d.Status != statusWaiting || d.WaitingFor != "daily_cap" || d.Approval != nil {
				t.Errorf("detail = %+v", d.HostedRun)
			}
			stillCalls(t, m, 1)
			u := today(t, h)
			if !u.Reached || u.Tokens != 2 || u.CostUSD != tc.cost || u.Day == "" {
				t.Errorf("today = %+v", u)
			}
		})
	}
}

func TestDailyCapCountsPlanTokens(t *testing.T) {
	fakeClaude(t, answer("ready", "r", "d"))
	_, o, _ := cappedHost(t, spec{states: oneAgent, llm: `{"provider": "claude-code", "model": "m"}`,
		extra: dailyCapped(2, 1000)}, nil)
	h := openHost(t, o)
	until(t, h, start(t, h, "x"), statusFinished)
	onCap(t, h, start(t, h, "y"))
	if u := today(t, h); u.Tokens != 2 || u.CostUSD != 0 || u.UnknownCost {
		t.Errorf("today = %+v", u)
	}
}

func TestDailyCapNextDay(t *testing.T) {
	m, o, clock := cappedHost(t, spec{extra: dailyCapped(2, 1000)}, nil)
	h := openHost(t, o)
	a := start(t, h, "a")
	onCap(t, h, a)
	b := start(t, h, "b")
	onCap(t, h, b)
	day := today(t, h).Day
	// The calls from here on end, by their records, on the day before.
	clock.move(24 * time.Hour)
	onApproval(t, h, a)
	onApproval(t, h, b)
	if u := today(t, h); u.Day <= day || u.Tokens != 0 || u.Reached {
		t.Errorf("today = %+v", u)
	}
	if m.calls() != 4 {
		t.Errorf("%d calls", m.calls())
	}
}

func TestDailyCapReachedWhileWaitingForASlot(t *testing.T) {
	inCall, release := make(chan struct{}, 1), make(chan struct{})
	m, o, clock := cappedHost(t, spec{extra: dailyCapped(2, 1000)}, func(s sent, r *http.Request) string {
		if hasInput(s, "first") {
			inCall <- struct{}{}
			select {
			case <-release:
			case <-r.Context().Done():
			}
		}
		return byAgent(s)
	})
	o.MaxAgents = 1
	h := openHost(t, o)
	first := start(t, h, "first")
	<-inCall // It holds the only slot.
	looked := clock.looks()
	second := start(t, h, "second")
	// Until the second has found the cap not reached, and so goes for the slot.
	for deadline := time.Now().Add(time.Minute); clock.looks() == looked; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the second run did not look at the cap")
		}
	}
	close(release)
	onCap(t, h, first)
	onCap(t, h, second)
	stillCalls(t, m, 1)
	if n := m.with("second"); n != 0 {
		t.Errorf("the second run made %d calls", n)
	}
}

func TestDailyCapHoldsOnlyAgents(t *testing.T) {
	_, o, _ := cappedHost(t, spec{states: workStates(""), extra: dailyCapped(4, 1000)}, nil)
	h := openHost(t, o)
	a, b := started(t, h, "a"), started(t, h, "b")
	capped := start(t, h, "c")
	onCap(t, h, capped)

	deliver(t, h, take(t, h, a, 2, time.Minute), built())
	onApproval(t, h, a)
	if err := h.Decide(context.Background(), a, 3, granted("ok")); err != nil {
		t.Fatal(err)
	}
	until(t, h, a, statusFinished)
	deliver(t, h, take(t, h, b, 2, time.Minute), built())
	onApproval(t, h, b)
	onCap(t, h, capped)
}

func TestDailyCapClosedAndReopened(t *testing.T) {
	m, o, _ := cappedHost(t, spec{extra: dailyCapped(2, 1000)}, nil)
	h := openHost(t, o)
	id := start(t, h, "x")
	onCap(t, h, id)
	before := today(t, h)
	closeHost(t, h)
	noGoroutines(t)
	// Only taking up the run writes a record, and that it is running.
	unchanged := func(want int) {
		t.Helper()
		if n := revisions(t, o.Journal, "run", id); n != want {
			t.Errorf("run has %d revisions, want %d", n, want)
		}
		if p := payload(t, o.Journal, "run", id, want); p["status"] != "running" {
			t.Errorf("run = %v", p)
		}
		if got := records(t, o.Journal, "step"); !slices.Equal(got, []string{id + "/step-1"}) {
			t.Errorf("steps = %v", got)
		}
	}
	unchanged(1)

	h = openHost(t, o)
	onCap(t, h, id)
	if u := today(t, h); u != before {
		t.Errorf("today = %+v, want %+v", u, before)
	}
	stillCalls(t, m, 1)
	closeHost(t, h)
	unchanged(2)

	higher := *o.Catalog.Operator.Daily
	higher.MaxTokens = 100
	o.Catalog.Operator.Daily = &higher
	h = openHost(t, o)
	onApproval(t, h, id)
	if m.calls() != 2 {
		t.Errorf("%d calls", m.calls())
	}
}

func TestDailyCapAfterRestart(t *testing.T) {
	c := load(t, spec{extra: dailyCapped(1000, 1000)})
	m, o := hosting(t, c, nil)
	// The calls of a run made while old is set ended two days ago.
	var old atomic.Bool
	o.onRuntime = func(r *model.Runtime) {
		m.hook(r)
		if old.Load() {
			past := &dayClock{}
			past.move(-48 * time.Hour)
			r.Clock = past
		}
	}
	h := openHost(t, o)
	old.Store(true)
	earlier := start(t, h, "earlier")
	onApproval(t, h, earlier)
	old.Store(false)
	done := start(t, h, "done")
	onApproval(t, h, done)
	grant(t, h, done)
	before := today(t, h)
	if before.Tokens != 4 {
		t.Errorf("today = %+v", before)
	}
	closeHost(t, h)

	run := options(t, c, m)
	run.Journal = o.Journal
	res, err := Run(context.Background(), run)
	finished(t, res, err)

	h = openHost(t, o)
	if u := today(t, h); u != before {
		t.Errorf("today = %+v, want %+v", u, before)
	}
}

func TestDailyCapUnreadableCall(t *testing.T) {
	_, o, _ := cappedHost(t, spec{extra: dailyCapped(1000, 1000)}, nil)
	h := openHost(t, o)
	id := start(t, h, "x")
	onApproval(t, h, id)
	closeHost(t, h)
	calls, err := filepath.Glob(filepath.Join(o.Journal, "records", "model_call", "*", "*.json"))
	if err != nil || len(calls) == 0 {
		t.Fatal(calls, err)
	}
	damage(t, calls[0], false)

	// Twice: the first one holds no instance.
	for range 2 {
		second, err := OpenHost(context.Background(), o)
		if err == nil {
			_ = second.Close()
			t.Fatal("the host opened")
		}
		if errors.Is(err, durable.ErrLocked) {
			t.Fatal(err)
		}
	}
	without := o
	without.Catalog.Operator.Daily = nil
	openHost(t, without)
}

func TestDailyCapDays(t *testing.T) {
	// 2027-03-14 has 23 hours in New York.
	zone := &catalog.Daily{MaxTokens: 100, MaxCostUSD: 100, TimeZone: "America/New_York"}
	loc, err := zone.Location()
	if err != nil {
		t.Fatal(err)
	}
	clock := &dayClock{}
	clock.move(time.Until(time.Date(2027, 3, 14, 12, 0, 0, 0, loc)))
	var o HostOptions
	o.Catalog.Operator.Daily, o.clock = zone, clock
	c, err := newDailyCap(o)
	if err != nil {
		t.Fatal(err)
	}
	tokens := 10
	call := accounting.Call{Usage: accounting.Usage{InputTokens: &tokens}}
	check := func(day string, want int) {
		t.Helper()
		if u := c.usage(); u.Day != day || u.Tokens != want {
			t.Errorf("today = %+v, want %s with %d tokens", u, day, want)
		}
	}
	c.add(time.Date(2027, 3, 14, 0, 30, 0, 0, loc), call)
	c.add(time.Date(2027, 3, 14, 23, 30, 0, 0, loc), call)
	c.add(time.Date(2027, 3, 13, 23, 30, 0, 0, loc), call) // Of the day before.
	check("2027-03-14", 20)
	// A call that ends after midnight, before the clock is looked at.
	c.add(time.Date(2027, 3, 15, 0, 1, 0, 0, loc), call)
	check("2027-03-15", 10)
	// The clock is set back: it still says the 14th.
	clock.move(-48 * time.Hour)
	check("2027-03-15", 10)
	c.add(time.Date(2027, 3, 14, 12, 0, 0, 0, loc), call)
	check("2027-03-15", 10)
}

func TestNoDailyCap(t *testing.T) {
	m, o := hosting(t, load(t, spec{}), nil)
	h := openHost(t, o)
	onApproval(t, h, start(t, h, "x"))
	if u, ok := h.Today(); ok || u != (DayUsage{}) {
		t.Errorf("today = %+v, %v", u, ok)
	}
	if m.calls() != 2 {
		t.Errorf("%d calls", m.calls())
	}
}
