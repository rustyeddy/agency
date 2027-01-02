package durable

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rustyeddy/agency/engine"
)

const claimed = "doc/1/0"

func (h *host) claim(id string, d time.Duration) Claim {
	h.t.Helper()
	c, err := h.r.Claim(context.Background(), id, "worker", d)
	if err != nil {
		h.t.Fatal(err)
	}
	return c
}

func (h *host) completeClaim(id, token string, c Completion) {
	h.t.Helper()
	if err := h.r.CompleteClaim(context.Background(), id, token, c); err != nil {
		h.t.Fatal(err)
	}
}

func (h *host) action(id string) PendingAction {
	h.t.Helper()
	for _, a := range h.r.Status().Actions {
		if a.ID == id {
			return a
		}
	}
	h.t.Fatalf("no unfinished action %q", id)
	return PendingAction{}
}

// refused checks that err matches want and that nothing was saved since before.
func (h *host) refused(before position, err, want error) {
	h.t.Helper()
	if !errors.Is(err, want) {
		h.t.Fatalf("error = %v, want %v", err, want)
	}
	if h.r.pos != before {
		h.t.Fatalf("refusal committed: %v", err)
	}
}

// checkEnded checks that token can no longer be used.
func (h *host) checkEnded(id, token string) {
	h.t.Helper()
	ctx := context.Background()
	before := h.r.pos
	_, err := h.r.Renew(ctx, id, token, 0)
	h.refused(before, err, ErrClaimEnded)
	h.refused(before, h.r.CompleteClaim(ctx, id, token, review()), ErrClaimEnded)
}

func withAttempts(h *host, n int) Config[document] {
	h.t.Helper()
	cfg := externalConfig(h)
	cfg.Attempts = func(engine.ScheduledAction) int { return n }
	return cfg
}

func TestClaim(t *testing.T) {
	h := newWaiting(t)
	c := h.claim(claimed, 0)
	if c.Token == "" || c.Worker != "worker" || c.Attempt != 1 || !c.Expires.Equal(h.clock.Now().Add(DefaultClaim)) {
		t.Fatalf("claim = %+v", c)
	}
	a := h.action(claimed)
	if !a.Waiting || a.Lost || a.Claim == nil || a.Claim.Worker != "worker" || a.Claim.Attempt != 1 || !a.Claim.Expires.Equal(c.Expires) {
		t.Fatalf("action = %+v, claim = %+v", a, a.Claim)
	}
}

func TestClaimedActionHoldsUpNothing(t *testing.T) {
	h := newWaiting(t)
	h.submit("remind", "remind", "")
	h.drain()
	h.clock.Advance(30 * time.Minute)
	h.claim(claimed, MaxClaim)
	h.submit("e2", "note", "")
	h.submit("publish", "publish", "")
	h.drain()
	h.clock.Advance(30 * time.Minute)
	h.drain()
	h.counts(1, 1, 0)
	s := h.r.Status()
	if s.Err != nil || s.Data.Expired != 1 || s.Data.Published != 1 || !slices.Equal(s.Data.Notes, []string{"e2"}) {
		t.Fatalf("status = %+v", s)
	}
	if a := h.action(claimed); !a.Waiting || a.Claim == nil {
		t.Fatalf("action = %+v", a)
	}
}

func TestTimerBeforeExpiredClaim(t *testing.T) {
	h := newWaiting(t)
	h.submit("remind", "remind", "")
	h.drain()
	h.claim(claimed, time.Minute)
	h.clock.Advance(time.Hour)
	h.step(true)
	if s := h.r.Status(); s.Err != nil || len(s.Events) != 1 {
		t.Fatalf("status = %+v", s)
	}
	h.step(true) // the claim, before the event
	if s := h.r.Status(); !errors.Is(s.Err, ErrLost) || len(s.Events) != 1 {
		t.Fatalf("status = %+v", s)
	}
}

func TestEarliestExpiryFirst(t *testing.T) {
	for name, test := range map[string]struct {
		first, second time.Duration
		lost          string
	}{
		"earlier":       {2 * time.Minute, time.Minute, "doc/2/0"},
		"same, ordered": {time.Minute, time.Minute, claimed},
	} {
		t.Run(name, func(t *testing.T) {
			h := newWaiting(t)
			h.submit("ask2", "ask", "")
			h.drain()
			h.claim(claimed, test.first)
			h.claim("doc/2/0", test.second)
			h.clock.Advance(time.Hour)
			h.step(true)
			if a := h.action(test.lost); !a.Lost {
				t.Fatalf("action = %+v", a)
			}
		})
	}
}

func TestClaimRenewComplete(t *testing.T) {
	h := newWaiting(t)
	c := h.claim(claimed, time.Minute)
	h.clock.Advance(30 * time.Second)
	renewed, err := h.r.Renew(context.Background(), claimed, c.Token, 10*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if renewed.Token != c.Token || renewed.Attempt != 1 || !renewed.Expires.Equal(h.clock.Now().Add(10*time.Minute)) {
		t.Fatalf("renewed = %+v", renewed)
	}
	h.clock.Advance(5 * time.Minute)
	h.step(false)
	result := review()
	h.completeClaim(claimed, c.Token, result)

	s := h.r.Status()
	if len(s.Actions) != 0 || len(s.Events) != 1 {
		t.Fatalf("status = %+v", s)
	}
	e := s.Events[0]
	if e.ID != claimed+"/result" || e.Type != "reviewed" || e.Source != reviewAction || e.Target != "doc" ||
		e.CauseID != claimed || !e.Timestamp.Equal(h.clock.Now()) || !bytes.Equal(e.Data, result.Result.Data) {
		t.Fatalf("event = %+v", e)
	}
	h.drain()
}

func TestRenewShortens(t *testing.T) {
	h := newWaiting(t)
	c := h.claim(claimed, MaxClaim)
	if _, err := h.r.Renew(context.Background(), claimed, c.Token, time.Minute); err != nil {
		t.Fatal(err)
	}
	h.clock.Advance(time.Minute)
	h.step(true)
	if a := h.action(claimed); !a.Lost {
		t.Fatalf("action = %+v", a)
	}
}

func TestClaimSurvivesRestart(t *testing.T) {
	h := newWaiting(t)
	c := h.claim(claimed, time.Minute)
	reopen(h, externalConfig(h))
	got := h.r.snap.Actions[0]
	if got.Claim == nil || got.Claim.Token != c.Token || !got.Claim.Expires.Equal(c.Expires) || got.Attempts != 1 {
		t.Fatalf("action = %+v", got)
	}
	renewed, err := h.r.Renew(context.Background(), claimed, c.Token, time.Minute)
	if err != nil || renewed.Attempt != 1 {
		t.Fatalf("Renew = %+v, %v", renewed, err)
	}
	if err := h.r.Close(); err != nil {
		t.Fatal(err)
	}
	h.clock.Advance(time.Hour)
	r, err := Open(externalConfig(h))
	if err != nil {
		t.Fatal(err)
	}
	h.r = r
	h.step(true)
	if a := h.action(claimed); !a.Lost {
		t.Fatalf("action = %+v", a)
	}
}

func TestClaimAtExactExpiry(t *testing.T) {
	for name, attempts := range map[string]int{"lost": 1, "offered again": 2} {
		t.Run(name, func(t *testing.T) {
			h := newWaiting(t)
			reopen(h, withAttempts(h, attempts))
			c := h.claim(claimed, time.Minute)
			h.clock.Advance(time.Minute)
			h.checkEnded(claimed, c.Token)
			h.step(true)
			h.checkEnded(claimed, c.Token)
		})
	}
}

func TestSecondAttempt(t *testing.T) {
	h := newWaiting(t)
	cfg := externalConfig(h)
	var asked []string
	cfg.Attempts = func(a engine.ScheduledAction) int {
		asked = append(asked, a.ID)
		return 2
	}
	reopen(h, cfg)
	first := h.claim(claimed, time.Minute)
	h.clock.Advance(time.Minute)
	h.step(true)
	if a := h.action(claimed); !a.Waiting || a.Lost || a.Claim != nil {
		t.Fatalf("action = %+v", a)
	}
	h.step(false)
	second := h.claim(claimed, time.Minute)
	if second.Attempt != 2 || second.Token == first.Token {
		t.Fatalf("claim = %+v", second)
	}
	h.checkEnded(claimed, first.Token)
	h.completeClaim(claimed, second.Token, review())
	h.checkEnded(claimed, first.Token)
	if !slices.Equal(asked, []string{claimed}) {
		t.Fatalf("asked = %q", asked)
	}
}

func TestLostAfterLastAttempt(t *testing.T) {
	h := newWaiting(t)
	reopen(h, withAttempts(h, 2))
	for range 2 {
		h.claim(claimed, time.Minute)
		h.clock.Advance(time.Minute)
		h.step(true)
	}
	if a := h.action(claimed); !a.Lost || a.Waiting || a.Claim == nil || a.Claim.Attempt != 2 {
		t.Fatalf("action = %+v", a)
	}
	h.stepPaused(ErrLost)
}

func TestLostWithoutSecondAttempt(t *testing.T) {
	for name, attempts := range map[string]func(engine.ScheduledAction) int{
		"nil":      nil,
		"zero":     func(engine.ScheduledAction) int { return 0 },
		"negative": func(engine.ScheduledAction) int { return -1 },
	} {
		t.Run(name, func(t *testing.T) {
			h := newWaiting(t)
			cfg := externalConfig(h)
			cfg.Attempts = attempts
			reopen(h, cfg)
			h.claim(claimed, time.Minute)
			h.clock.Advance(time.Minute)
			h.step(true)
			if a := h.action(claimed); !a.Lost {
				t.Fatalf("action = %+v", a)
			}
		})
	}
}

func TestLostAction(t *testing.T) {
	h := newWaiting(t)
	h.submit("ask2", "ask", "")
	h.drain()
	first := h.claim(claimed, time.Minute)
	second := h.claim("doc/2/0", MaxClaim)
	h.clock.Advance(time.Minute)
	h.step(true)

	ctx := context.Background()
	check := func() {
		t.Helper()
		before := h.r.pos
		lost := func(err error) {
			t.Helper()
			h.refused(before, err, ErrLost)
			if !errors.Is(err, ErrPaused) || !strings.Contains(err.Error(), claimed) || !strings.Contains(err.Error(), "worker") {
				t.Fatalf("error = %v", err)
			}
		}
		_, err := h.r.Step(ctx)
		lost(err)
		lost(h.r.Run(ctx))
		_, err = h.r.Claim(ctx, claimed, "other", 0)
		lost(err)
		_, err = h.r.Claim(ctx, "doc/2/0", "other", 0)
		lost(err)
		lost(h.r.Status().Err)
		h.refused(before, h.r.Complete(ctx, claimed, review()), ErrLost)
		h.checkEnded(claimed, first.Token)
	}
	check()
	reopen(h, externalConfig(h))
	check()

	saved, found, err := Peek[document](h.dir, "doc")
	if err != nil || !found || !saved.Actions[0].Lost || saved.Actions[0].Waiting ||
		saved.Actions[0].Claim == nil || saved.Actions[0].Claim.Token != "" {
		t.Fatalf("Peek = %+v, %v, %v", saved, found, err)
	}

	h.submit("e2", "note", "")
	if _, err := h.r.Renew(ctx, "doc/2/0", second.Token, MaxClaim); err != nil {
		t.Fatal(err)
	}
	h.completeClaim("doc/2/0", second.Token, review())
	if s := h.r.Status(); len(s.Actions) != 1 || len(s.Events) != 2 {
		t.Fatalf("status = %+v", s)
	}
}

func TestCompleteClaimAgain(t *testing.T) {
	h := newWaiting(t)
	c := h.claim(claimed, time.Minute)
	h.completeClaim(claimed, c.Token, review())
	before := h.r.pos
	h.clock.Advance(time.Hour)
	h.completeClaim(claimed, c.Token, review())
	reopen(h, externalConfig(h))
	h.completeClaim(claimed, c.Token, review())
	h.refused(before, h.r.CompleteClaim(context.Background(), claimed, c.Token, Completion{}), ErrFinished)
}

func TestConcurrentClaim(t *testing.T) {
	h := newWaiting(t)
	start := make(chan struct{})
	results := make(chan error, 2)
	for _, worker := range []string{"a", "b"} {
		go func() {
			<-start
			_, err := h.r.Claim(context.Background(), claimed, worker, 0)
			results <- err
		}()
	}
	close(start)
	first, second := <-results, <-results
	if first != nil {
		first, second = second, first
	}
	if first != nil || !errors.Is(second, ErrClaimed) {
		t.Fatalf("Claim = %v and %v", first, second)
	}
}

// startRun returns a host whose Run is waiting for a timer due in an hour. It
// reports each further wait on set.
func startRun(t *testing.T) (h *host, set chan struct{}, done chan error) {
	t.Helper()
	h = newWaiting(t)
	h.submit("remind", "remind", "")
	h.drain()
	clock := alarmClock{Clock: h.clock, set: make(chan struct{}, 1)}
	cfg := externalConfig(h)
	cfg.Clock = clock
	reopen(h, cfg)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	done = make(chan error, 1)
	go func() { done <- h.r.Run(ctx) }()
	<-clock.set
	return h, clock.set, done
}

func TestRunWakesAtExpiry(t *testing.T) {
	for name, shorten := range map[string]bool{"claimed": false, "shortened": true} {
		t.Run(name, func(t *testing.T) {
			h, set, done := startRun(t)
			d := time.Minute
			if shorten {
				d = 30 * time.Minute
			}
			c := h.claim(claimed, d)
			<-set
			if shorten {
				if _, err := h.r.Renew(context.Background(), claimed, c.Token, time.Minute); err != nil {
					t.Fatal(err)
				}
				<-set
			}
			h.clock.Advance(time.Minute)
			select {
			case err := <-done:
				if !errors.Is(err, ErrLost) {
					t.Fatalf("Run = %v", err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("Run was not woken")
			}
		})
	}
}

func TestClaimWhileActionRuns(t *testing.T) {
	h := newWaiting(t)
	h.submit("publish", "publish", "")
	h.step(true)
	h.pub.onExecute = func() {
		c := h.claim(claimed, 0)
		if _, err := h.r.Renew(context.Background(), claimed, c.Token, 0); err != nil {
			t.Error(err)
		}
		h.completeClaim(claimed, c.Token, review())
	}
	h.step(true)
	if s := h.r.Status(); len(s.Actions) != 0 || len(s.Events) != 2 {
		t.Fatalf("status = %+v", s)
	}
}

func TestClaimWhilePaused(t *testing.T) {
	h := newWaiting(t)
	h.submit("ask2", "ask", "")
	h.drain()
	c := h.claim(claimed, 0)
	h.submit("publish", "publish", "")
	h.step(true)
	h.pub.fail = errors.New("connection lost")
	h.stepPaused(h.pub.fail)

	before := h.r.pos
	_, err := h.r.Claim(context.Background(), "doc/2/0", "worker", 0)
	h.refused(before, err, ErrPaused)
	h.refused(before, err, h.pub.fail)
	if _, err := h.r.Renew(context.Background(), claimed, c.Token, 0); err != nil {
		t.Fatal(err)
	}
	h.completeClaim(claimed, c.Token, review())
}

func TestClaimRejects(t *testing.T) {
	h := newWaiting(t)
	h.submit("publish", "publish", "")
	h.step(true)
	adapted := h.r.Status().Actions[1].ID
	ctx := context.Background()

	// all calls Claim, Renew and CompleteClaim, and checks each refusal.
	all := func(ctx context.Context, id string, check func(error)) {
		t.Helper()
		before := h.r.pos
		_, claimErr := h.r.Claim(ctx, id, "worker", 0)
		_, renewErr := h.r.Renew(ctx, id, "token", 0)
		for _, err := range []error{claimErr, renewErr, h.r.CompleteClaim(ctx, id, "token", review())} {
			check(err)
		}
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
	all(ctx, "doc/9/0", matches(ErrUnknownAction))
	all(ctx, adapted, notOutside) // pending
	h.step(true)
	all(ctx, adapted, notOutside) // finished

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	all(canceled, claimed, matches(context.Canceled))

	before := h.r.pos
	for _, d := range []time.Duration{-1, MaxClaim + 1} {
		if _, err := h.r.Claim(ctx, claimed, "worker", d); err == nil || h.r.pos != before {
			t.Fatalf("Claim(%v) = %v", d, err)
		}
	}
	if _, err := h.r.Claim(ctx, claimed, "", 0); err == nil || h.r.pos != before {
		t.Fatalf("Claim without a worker = %v", err)
	}
	h.checkEnded(claimed, "") // not claimed

	c := h.claim(claimed, 0)
	before = h.r.pos
	_, err := h.r.Claim(ctx, claimed, "worker", 0)
	h.refused(before, err, ErrClaimed)
	h.refused(before, h.r.Complete(ctx, claimed, review()), ErrClaimed)
	h.checkEnded(claimed, "other")
	for _, d := range []time.Duration{-1, MaxClaim + 1} {
		if _, err := h.r.Renew(ctx, claimed, c.Token, d); err == nil || h.r.pos != before {
			t.Fatalf("Renew(%v) = %v", d, err)
		}
	}

	h.completeClaim(claimed, c.Token, review())
	before = h.r.pos
	_, err = h.r.Claim(ctx, claimed, "worker", 0)
	if want := `durable: action "` + claimed + `" is not waiting`; err == nil || err.Error() != want || h.r.pos != before {
		t.Fatalf("Claim = %v, want %s", err, want)
	}
	h.checkEnded(claimed, "other")

	if err := h.r.Close(); err != nil {
		t.Fatal(err)
	}
	all(ctx, claimed, matches(ErrClosed))
}

// cancelledOnceLocked is a context that is cancelled as soon as the runner's
// lock is taken, as by a caller that gives up while waiting for it.
type cancelledOnceLocked struct {
	context.Context
	r *Runner[document]
}

func (c cancelledOnceLocked) Err() error {
	if c.r.mu.TryLock() {
		c.r.mu.Unlock()
		return nil
	}
	return context.Canceled
}

func TestClaimCancelledWaitingForLock(t *testing.T) {
	h := newWaiting(t)
	ctx := cancelledOnceLocked{context.Background(), h.r}
	before := h.r.pos
	_, err := h.r.Claim(ctx, claimed, "worker", 0)
	h.refused(before, err, context.Canceled)

	c := h.claim(claimed, 0)
	before = h.r.pos
	_, err = h.r.Renew(ctx, claimed, c.Token, 0)
	h.refused(before, err, context.Canceled)
	h.refused(before, h.r.CompleteClaim(ctx, claimed, c.Token, review()), context.Canceled)
}

// passingClock runs pass after each reading of the time.
type passingClock struct {
	engine.Clock
	pass func()
}

func (c passingClock) Now() time.Time {
	now := c.Clock.Now()
	c.pass()
	return now
}

func TestRenewReadsTheTimeOnce(t *testing.T) {
	h := newWaiting(t)
	passing := false
	cfg := externalConfig(h)
	cfg.Clock = passingClock{Clock: h.clock, pass: func() {
		if passing {
			h.clock.Advance(time.Minute)
		}
	}}
	reopen(h, cfg)
	c := h.claim(claimed, time.Minute)
	now := h.clock.Now()
	passing = true
	renewed, err := h.r.Renew(context.Background(), claimed, c.Token, 10*time.Minute)
	if err != nil || !renewed.Expires.Equal(now.Add(10*time.Minute)) {
		t.Fatalf("Renew = %+v, %v; want expiry %v", renewed, err, now.Add(10*time.Minute))
	}
}

func TestStatusAndPeekHaveNoToken(t *testing.T) {
	h := newWaiting(t)
	c := h.claim(claimed, 0)
	saved, found, err := Peek[document](h.dir, "doc")
	if err != nil || !found {
		t.Fatalf("Peek = %v, %v", found, err)
	}
	status := h.r.Status()
	for _, actions := range [][]PendingAction{status.Actions, saved.Actions} {
		if len(actions) != 1 || actions[0].Claim == nil || actions[0].Claim.Token != "" || actions[0].Claim.Attempt != 1 {
			t.Fatalf("actions = %+v", actions)
		}
		encoded, err := json.Marshal(actions)
		if err != nil || bytes.Contains(encoded, []byte(c.Token)) {
			t.Fatalf("actions = %s, %v", encoded, err)
		}
	}
}

func TestSnapshotWithoutClaimsHasNoClaimKeys(t *testing.T) {
	h := newWaiting(t)
	h.complete(claimed, review())
	h.drain()
	payload, _, _, err := h.r.store.load("doc")
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(payload, []byte(`"claim"`)) || bytes.Contains(payload, []byte(`"attempts"`)) {
		t.Fatalf("snapshot = %s", payload)
	}
}
