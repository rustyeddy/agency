package durable

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rustyeddy/agency/engine"
)

// countedAlarms counts the alarms a runner sets.
type countedAlarms struct {
	engine.Clock
	set *atomic.Int32
}

func (c countedAlarms) Alarm(at time.Time) (<-chan time.Time, func()) {
	c.set.Add(1)
	return c.Clock.Alarm(at)
}

// staysUntil checks that Wait sets no alarm and returns only once wake is
// called.
func staysUntil(t *testing.T, h *host, set *atomic.Int32, wake func(context.CancelFunc)) {
	t.Helper()
	select { // Of an earlier change.
	case <-h.r.wake:
	default:
	}
	set.Store(0)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.r.Wait(ctx)
	}()
	select {
	case <-done:
		t.Fatal("Wait returned without a change")
	case <-time.After(20 * time.Millisecond):
	}
	wake(cancel)
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Wait did not return")
	}
	if n := set.Load(); n != 0 {
		t.Errorf("%d alarms", n)
	}
}

// counted is a runner with two waiting actions and an armed timer.
func counted(t *testing.T) (*host, *atomic.Int32) {
	t.Helper()
	h := newWaiting(t)
	set := new(atomic.Int32)
	cfg := externalConfig(h)
	cfg.Clock = countedAlarms{h.clock, set}
	reopen(h, cfg)
	h.submit("ask2", "ask", "")
	h.submit("remind", "remind", "")
	h.drain()
	return h, set
}

func TestWaitWhilePaused(t *testing.T) {
	h, set := counted(t)
	h.claim(claimed, time.Minute)
	h.clock.Advance(2 * time.Hour) // The timer is due and the claim expired.
	h.r.mu.Lock()
	_ = h.r.pause(errors.New("broken"))
	h.r.mu.Unlock()
	staysUntil(t, h, set, func(cancel context.CancelFunc) { cancel() })
	staysUntil(t, h, set, func(context.CancelFunc) { h.submit("e2", "note", "") })
	staysUntil(t, h, set, func(context.CancelFunc) {
		if err := h.r.Close(); err != nil {
			t.Error(err)
		}
	})
}

func TestWaitWhileAnActionIsLost(t *testing.T) {
	for name, settle := range map[string]func(*Runner[document]) error{
		"offer": func(r *Runner[document]) error { return r.Offer(context.Background(), claimed, "me", "again") },
		"settle": func(r *Runner[document]) error {
			return r.Settle(context.Background(), claimed, "me", "done", review())
		},
	} {
		t.Run(name, func(t *testing.T) {
			h, set := counted(t)
			h.claim(claimed, time.Minute)
			h.claim("doc/2/0", 3*time.Minute)
			h.clock.Advance(2 * time.Minute)
			h.step(true) // The first claim is lost.
			h.clock.Advance(2 * time.Hour)
			if a := h.action(claimed); !a.Lost {
				t.Fatalf("action = %+v", a)
			}
			staysUntil(t, h, set, func(context.CancelFunc) {
				if err := settle(h.r); err != nil {
					t.Error(err)
				}
			})
		})
	}
}
