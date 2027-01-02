package durable

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"testing"
	"time"
)

// lose claims an action and lets the claim expire, and returns the claim.
func (h *host) lose(id string) Claim {
	h.t.Helper()
	c := h.claim(id, time.Minute)
	h.clock.Advance(time.Minute)
	h.step(true)
	if a := h.action(id); !a.Lost {
		h.t.Fatalf("action = %+v", a)
	}
	return c
}

func (h *host) offer(id, by, reason string) {
	h.t.Helper()
	if err := h.r.Offer(context.Background(), id, by, reason); err != nil {
		h.t.Fatal(err)
	}
}

func (h *host) settle(id string, c Completion) {
	h.t.Helper()
	if err := h.r.Settle(context.Background(), id, "operator", "checked", c); err != nil {
		h.t.Fatal(err)
	}
}

// lapseNow handles the claim of action i as if it had expired. Step handles no
// claim while the runner is paused or an action is lost.
func (h *host) lapseNow(i int) {
	h.t.Helper()
	h.r.mu.Lock()
	defer h.r.mu.Unlock()
	if err := h.r.lapse(i); err != nil {
		h.t.Fatal(err)
	}
}

func sameSettlement(a, b Settlement) bool {
	return a.By == b.By && a.Reason == b.Reason && a.Offered == b.Offered && a.Time.Equal(b.Time)
}

var settlers = map[string]func(h *host){
	"offer":  func(h *host) { h.offer(claimed, "operator", "checked") },
	"settle": func(h *host) { h.settle(claimed, review()) },
}

func TestOffer(t *testing.T) {
	h := newWaiting(t)
	old := h.lose(claimed)
	h.offer(claimed, "operator", "worker crashed")

	if s := h.r.Status(); s.Err != nil {
		t.Fatalf("Err = %v", s.Err)
	}
	want := []Settlement{{By: "operator", Reason: "worker crashed", Time: h.clock.Now(), Offered: true}}
	if a := h.action(claimed); !a.Waiting || a.Lost || a.Claim != nil || !slices.EqualFunc(a.Settlements, want, sameSettlement) {
		t.Fatalf("action = %+v", a)
	}
	h.step(false)
	h.checkEnded(claimed, old.Token)
	c := h.claim(claimed, 0)
	if c.Attempt != 2 {
		t.Fatalf("claim = %+v", c)
	}
	h.checkEnded(claimed, old.Token)
	h.completeClaim(claimed, c.Token, review())
	h.drain()
}

func TestOfferAndLoseAgain(t *testing.T) {
	h := newWaiting(t)
	h.lose(claimed)
	first := Settlement{By: "a", Reason: "one", Time: h.clock.Now(), Offered: true}
	h.offer(claimed, first.By, first.Reason)
	h.lose(claimed)
	h.stepPaused(ErrLost)
	second := Settlement{By: "b", Reason: "two", Time: h.clock.Now(), Offered: true}
	h.offer(claimed, second.By, second.Reason)

	check := func(got []Settlement) {
		t.Helper()
		if !slices.EqualFunc(got, []Settlement{first, second}, sameSettlement) {
			t.Fatalf("settlements = %+v", got)
		}
	}
	check(h.action(claimed).Settlements)
	reopen(h, externalConfig(h))
	check(h.action(claimed).Settlements)
	saved, found, err := Peek[document](h.dir, "doc")
	if err != nil || !found || len(saved.Actions) != 1 {
		t.Fatalf("Peek = %+v, %v, %v", saved, found, err)
	}
	check(saved.Actions[0].Settlements)
}

func TestSettle(t *testing.T) {
	for name, c := range map[string]Completion{"with a result": review(), "without a result": {}} {
		t.Run(name, func(t *testing.T) {
			h := newWaiting(t)
			clock := alarmClock{Clock: h.clock, set: make(chan struct{}, 1)}
			cfg := externalConfig(h)
			cfg.Clock = clock
			reopen(h, cfg)
			h.lose(claimed)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if err := h.r.Run(ctx); !errors.Is(err, ErrLost) {
				t.Fatalf("Run = %v", err)
			}
			h.clock.Advance(time.Minute)
			h.settle(claimed, c)

			a := h.r.snap.Actions[0]
			if a.Status != statusDone || !bytes.Equal(a.Evidence, c.Evidence) || !bytes.Equal(a.Digest, completionDigest(c)) {
				t.Fatalf("action = %+v", a)
			}
			if got := a.Settlements; len(got) != 1 || got[0].By != "operator" || got[0].Reason != "checked" ||
				got[0].Offered || !got[0].Time.Equal(h.clock.Now()) {
				t.Fatalf("settlements = %+v", got)
			}
			s := h.r.Status()
			if s.Err != nil || len(s.Actions) != 0 {
				t.Fatalf("status = %+v", s)
			}
			var notes []string
			if c.Result.Type == "" {
				if len(s.Events) != 0 {
					t.Fatalf("events = %+v", s.Events)
				}
			} else {
				notes = []string{claimed + "/result"}
				if len(s.Events) != 1 {
					t.Fatalf("events = %+v", s.Events)
				}
				e := s.Events[0]
				if e.ID != claimed+"/result" || e.Type != "reviewed" || e.Source != reviewAction || e.Target != "doc" ||
					e.CauseID != claimed || !e.Timestamp.Equal(h.clock.Now()) || !bytes.Equal(e.Data, c.Result.Data) {
					t.Fatalf("event = %+v", e)
				}
			}

			h.submit("remind", "remind", "") // so that an idle Run sets an alarm
			done := make(chan error, 1)
			go func() { done <- h.r.Run(ctx) }()
			<-clock.set
			cancel()
			if err := <-done; err != nil {
				t.Fatalf("Run = %v", err)
			}
			if got := h.r.Status(); len(got.Events) != 0 || !slices.Equal(got.Data.Notes, notes) {
				t.Fatalf("status = %+v", got)
			}
		})
	}
}

func TestSettleAgain(t *testing.T) {
	h := newWaiting(t)
	old := h.lose(claimed)
	h.settle(claimed, review())
	before := h.r.pos
	ctx := context.Background()
	check := func() {
		t.Helper()
		if err := h.r.Settle(ctx, claimed, "someone else", "again", review()); err != nil || h.r.pos != before {
			t.Fatalf("Settle again = %v", err)
		}
		h.refused(before, h.r.Settle(ctx, claimed, "operator", "checked", Completion{}), ErrFinished)
		h.refused(before, h.r.Offer(ctx, claimed, "operator", "checked"), ErrNotLost)
		h.completeClaim(claimed, old.Token, review())
		h.refused(before, h.r.CompleteClaim(ctx, claimed, old.Token, Completion{}), ErrFinished)
	}
	check()
	reopen(h, externalConfig(h))
	check()
}

func TestSettleOneOfTwo(t *testing.T) {
	// two returns a host with a lost action and another claimed one.
	two := func(t *testing.T) *host {
		t.Helper()
		h := newWaiting(t)
		h.submit("ask2", "ask", "")
		h.drain()
		h.claim("doc/2/0", 2*time.Minute)
		h.lose(claimed)
		return h
	}
	// stopped checks that the other action still stops the instance.
	stopped := func(h *host) {
		h.t.Helper()
		h.stepPaused(ErrLost)
		if s := h.r.Status(); !errors.Is(s.Err, ErrLost) || !h.action("doc/2/0").Lost {
			h.t.Fatalf("status = %+v", s)
		}
	}
	for name, settle := range settlers {
		t.Run(name+", other lost", func(t *testing.T) {
			h := two(t)
			h.lapseNow(1)
			settle(h)
			stopped(h)
		})
		t.Run(name+", other expires meanwhile", func(t *testing.T) {
			h := two(t)
			h.clock.Advance(time.Minute)
			settle(h)
			h.step(true) // the other claim
			stopped(h)
		})
	}
}

func TestOfferAndSettleTogether(t *testing.T) {
	h := newWaiting(t)
	h.lose(claimed)
	ctx := context.Background()
	start := make(chan struct{})
	results := make(chan error, 2)
	go func() {
		<-start
		results <- h.r.Offer(ctx, claimed, "a", "offer")
	}()
	go func() {
		<-start
		results <- h.r.Settle(ctx, claimed, "b", "settle", review())
	}()
	close(start)
	first, second := <-results, <-results
	if first != nil {
		first, second = second, first
	}
	if first != nil || !errors.Is(second, ErrNotLost) {
		t.Fatalf("results = %v and %v", first, second)
	}
}

func TestSettleWhilePaused(t *testing.T) {
	for name, settle := range settlers {
		t.Run(name, func(t *testing.T) {
			h := newWaiting(t)
			h.claim(claimed, time.Minute)
			h.submit("publish", "publish", "")
			h.step(true)
			h.pub.fail = errors.New("connection lost")
			h.stepPaused(h.pub.fail)
			h.clock.Advance(time.Minute)
			h.lapseNow(0)
			settle(h)
			if s := h.r.Status(); !errors.Is(s.Err, h.pub.fail) || errors.Is(s.Err, ErrLost) {
				t.Fatalf("Err = %v", s.Err)
			}
			h.stepPaused(h.pub.fail)
		})
	}
}

func TestSettleWhileActionRuns(t *testing.T) {
	h := newWaiting(t)
	h.claim(claimed, time.Minute)
	h.submit("publish", "publish", "")
	h.step(true)
	h.pub.onExecute = func() {
		h.clock.Advance(time.Minute)
		h.lapseNow(0)
		h.settle(claimed, review())
	}
	h.step(true)
	if s := h.r.Status(); s.Err != nil || len(s.Actions) != 0 || len(s.Events) != 2 {
		t.Fatalf("status = %+v", s)
	}
}

func TestSettleRejects(t *testing.T) {
	h := newWaiting(t)
	h.submit("publish", "publish", "")
	h.step(true)
	adapted := h.r.Status().Actions[1].ID
	ctx := context.Background()

	// both calls Offer and Settle, and checks each refusal.
	both := func(ctx context.Context, id string, check func(error)) {
		t.Helper()
		before := h.r.pos
		check(h.r.Offer(ctx, id, "operator", "checked"))
		check(h.r.Settle(ctx, id, "operator", "checked", review()))
		if h.r.pos != before {
			t.Fatalf("refusal for %q committed", id)
		}
	}
	matches := func(want error) func(error) {
		return func(err error) {
			t.Helper()
			if !errors.Is(err, want) {
				t.Fatalf("error = %v, want %v", err, want)
			}
		}
	}
	notOutside := func(err error) {
		t.Helper()
		if want := `durable: action "` + adapted + `" is not finished from outside`; err == nil || err.Error() != want {
			t.Fatalf("error = %v, want %s", err, want)
		}
	}
	both(ctx, "doc/9/0", matches(ErrUnknownAction))
	both(ctx, adapted, notOutside) // pending
	h.step(true)
	both(ctx, adapted, notOutside) // finished

	// Waiting, then claimed, then finished by its worker.
	both(ctx, claimed, matches(ErrNotLost))
	c := h.claim(claimed, 0)
	both(ctx, claimed, matches(ErrNotLost))
	h.completeClaim(claimed, c.Token, review())
	both(ctx, claimed, matches(ErrNotLost))

	h.submit("ask2", "ask", "")
	h.drain()
	lost := h.r.Status().Actions[0].ID
	h.lose(lost)
	before := h.r.pos
	for _, decision := range [][2]string{{"", "checked"}, {"operator", ""}} {
		for _, err := range []error{
			h.r.Offer(ctx, lost, decision[0], decision[1]),
			h.r.Settle(ctx, lost, decision[0], decision[1], review()),
		} {
			if err == nil || h.r.pos != before {
				t.Fatalf("by %q, reason %q: %v", decision[0], decision[1], err)
			}
		}
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	both(canceled, lost, matches(context.Canceled))
	if err := h.r.Close(); err != nil {
		t.Fatal(err)
	}
	both(ctx, lost, matches(ErrClosed))
}

func TestSettlementsAreSavedOnlyWhenMade(t *testing.T) {
	h := newWaiting(t)
	h.lose(claimed)
	load := func() []byte {
		t.Helper()
		payload, _, _, err := h.r.store.load("doc")
		if err != nil {
			t.Fatal(err)
		}
		return payload
	}
	if payload := load(); bytes.Contains(payload, []byte(`"settlements"`)) {
		t.Fatalf("snapshot = %s", payload)
	}
	h.offer(claimed, "operator", "checked")
	if payload := load(); !bytes.Contains(payload, []byte(`"settlements"`)) {
		t.Fatalf("snapshot = %s", payload)
	}

	h.action(claimed).Settlements[0].By = "changed"
	saved, _, err := Peek[document](h.dir, "doc")
	if err != nil {
		t.Fatal(err)
	}
	saved.Actions[0].Settlements[0].Reason = "changed"
	if got := h.action(claimed).Settlements[0]; got.By != "operator" || got.Reason != "checked" {
		t.Fatalf("settlement = %+v", got)
	}
}
