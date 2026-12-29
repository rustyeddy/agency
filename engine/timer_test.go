package engine_test

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/rustyeddy/agency/engine"
)

var epoch = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// manualClock is a clock that moves only when a test advances it.
type manualClock struct {
	mu     sync.Mutex
	now    time.Time
	alarms []manualAlarm
	armed  int // Alarm calls so far
}

type manualAlarm struct {
	deadline time.Time
	fired    chan time.Time
}

func newClock() *manualClock { return &manualClock{now: epoch} }

func (c *manualClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *manualClock) Alarm(deadline time.Time) (<-chan time.Time, func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.armed++
	fired := make(chan time.Time, 1)
	if deadline.After(c.now) {
		c.alarms = append(c.alarms, manualAlarm{deadline, fired})
	} else {
		fired <- c.now
	}
	return fired, func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.alarms = slices.DeleteFunc(c.alarms, func(a manualAlarm) bool { return a.fired == fired })
	}
}

func (c *manualClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
	c.alarms = slices.DeleteFunc(c.alarms, func(a manualAlarm) bool {
		if a.deadline.After(c.now) {
			return false
		}
		a.fired <- c.now
		return true
	})
}

func (c *manualClock) alarmCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.armed
}

// newTimers returns timers whose expiries arrive on the returned channel.
func newTimers(t *testing.T, clock engine.Clock) (*engine.Timers, <-chan engine.Event) {
	t.Helper()
	events := make(chan engine.Event, 100)
	timers, err := engine.NewTimers(clock, func(_ context.Context, e engine.Event) error {
		events <- e
		return nil
	})
	if err != nil {
		t.Fatalf("NewTimers: %v", err)
	}
	t.Cleanup(timers.Close)
	return timers, events
}

func start(t *testing.T, timers *engine.Timers, generation uint64, deadline time.Time) {
	t.Helper()
	if err := timers.Start("a", "x", generation, deadline); err != nil {
		t.Fatalf("Start %d: %v", generation, err)
	}
}

func cancelTimer(t *testing.T, timers *engine.Timers, generation uint64) {
	t.Helper()
	if err := timers.Cancel("a", "x", generation); err != nil {
		t.Fatalf("Cancel %d: %v", generation, err)
	}
}

func expiry(t *testing.T, e engine.Event) engine.TimerExpiry {
	t.Helper()
	p, err := engine.DecodeTimerExpiry(e)
	if err != nil {
		t.Fatalf("DecodeTimerExpiry: %v", err)
	}
	return p
}

// closeAndCheckEmpty joins the timer goroutines, after which nothing more can
// be emitted, and checks that nothing is left.
func closeAndCheckEmpty(t *testing.T, timers *engine.Timers, events <-chan engine.Event) {
	t.Helper()
	timers.Close()
	select {
	case e := <-events:
		t.Errorf("unexpected event %q", e.ID)
	default:
	}
}

func TestTimersExpiry(t *testing.T) {
	ctx := deadline(t)
	clock := newClock()
	timers, events := newTimers(t, clock)

	due := epoch.Add(time.Minute)
	start(t, timers, 1, due)
	clock.Advance(time.Minute)
	e := receive(t, ctx, events)
	if e.ID != "a/timer/x/1" || e.Type != engine.TimerExpired || e.Source != "timer" || e.Target != "a" || !e.Timestamp.Equal(due) {
		t.Errorf("event = %+v", e)
	}
	if p := expiry(t, e); p.Name != "x" || p.Generation != 1 || !p.Deadline.Equal(due) {
		t.Errorf("payload = %+v", p)
	}

	// The deadline has passed already, so no advance is needed.
	start(t, timers, 2, epoch)
	if p := expiry(t, receive(t, ctx, events)); p.Generation != 2 {
		t.Errorf("payload = %+v", p)
	}
	closeAndCheckEmpty(t, timers, events)
}

func TestTimersReset(t *testing.T) {
	ctx := deadline(t)
	clock := newClock()
	timers, events := newTimers(t, clock)

	start(t, timers, 1, epoch.Add(time.Minute))
	start(t, timers, 2, epoch.Add(2*time.Minute))
	// Repeated and older starts never rearm.
	start(t, timers, 2, epoch)
	start(t, timers, 1, epoch)
	if n := clock.alarmCount(); n != 2 {
		t.Errorf("alarms = %d, want 2", n)
	}
	clock.Advance(3 * time.Minute)
	if p := expiry(t, receive(t, ctx, events)); p.Generation != 2 {
		t.Errorf("generation = %d, want 2", p.Generation)
	}
	closeAndCheckEmpty(t, timers, events)
}

func TestTimersCancelBeforeDelayedStart(t *testing.T) {
	ctx := deadline(t)
	clock := newClock()
	timers, events := newTimers(t, clock)

	// The cancel arrives first.
	cancelTimer(t, timers, 1)
	start(t, timers, 1, epoch)
	if n := clock.alarmCount(); n != 0 {
		t.Errorf("alarms = %d, want 0", n)
	}

	// The cancel follows a start, which is then repeated.
	start(t, timers, 2, epoch.Add(time.Minute))
	cancelTimer(t, timers, 2)
	start(t, timers, 2, epoch)
	if n := clock.alarmCount(); n != 1 {
		t.Errorf("alarms = %d, want 1", n)
	}

	clock.Advance(time.Minute)
	start(t, timers, 3, epoch)
	if p := expiry(t, receive(t, ctx, events)); p.Generation != 3 {
		t.Errorf("generation = %d, want 3", p.Generation)
	}
	closeAndCheckEmpty(t, timers, events)
}

func TestTimersCancelOtherGeneration(t *testing.T) {
	ctx := deadline(t)
	clock := newClock()
	timers, events := newTimers(t, clock)

	start(t, timers, 2, epoch.Add(time.Minute))
	cancelTimer(t, timers, 1)
	cancelTimer(t, timers, 3)
	// Starting a cancelled generation leaves the older one armed.
	start(t, timers, 3, epoch)
	clock.Advance(time.Minute)
	if p := expiry(t, receive(t, ctx, events)); p.Generation != 2 {
		t.Errorf("generation = %d, want 2", p.Generation)
	}
	closeAndCheckEmpty(t, timers, events)
}

func TestTimersCancelWithdrawsBlockedEmission(t *testing.T) {
	ctx := deadline(t)
	emitting := make(chan struct{}, 1)
	withdrawn := make(chan error, 1)
	timers, err := engine.NewTimers(newClock(), func(emitCtx context.Context, _ engine.Event) error {
		emitting <- struct{}{}
		select {
		case <-emitCtx.Done():
		case <-ctx.Done():
		}
		withdrawn <- emitCtx.Err()
		return emitCtx.Err()
	})
	if err != nil {
		t.Fatalf("NewTimers: %v", err)
	}
	t.Cleanup(timers.Close)

	start(t, timers, 1, epoch)
	receive(t, ctx, emitting)
	cancelTimer(t, timers, 1)
	if err := receive(t, ctx, withdrawn); !errors.Is(err, context.Canceled) {
		t.Errorf("emit context: %v", err)
	}
}

func TestTimersArguments(t *testing.T) {
	if timers, err := engine.NewTimers(nil, nil); err == nil || timers != nil {
		t.Errorf("NewTimers with nil emit = %v, %v", timers, err)
	}
	timers, events := newTimers(t, newClock())

	for _, tc := range []struct {
		target, name string
		generation   uint64
	}{{"", "x", 1}, {"a", "", 1}, {"a", "x", 0}} {
		if err := timers.Start(tc.target, tc.name, tc.generation, epoch); err == nil {
			t.Errorf("Start(%+v) accepted", tc)
		}
		if err := timers.Cancel(tc.target, tc.name, tc.generation); err == nil {
			t.Errorf("Cancel(%+v) accepted", tc)
		}
	}
	if err := timers.Start("a", "x", 1, time.Time{}); err == nil {
		t.Error("zero deadline accepted")
	}

	// A start that is ignored succeeds even if its deadline cannot be encoded;
	// otherwise it fails and leaves the older generation armed.
	unencodable := time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)
	start(t, timers, 2, epoch.Add(time.Minute))
	cancelTimer(t, timers, 3)
	for _, generation := range []uint64{1, 2, 3} {
		start(t, timers, generation, unencodable)
	}
	if err := timers.Start("a", "x", 4, unencodable); err == nil {
		t.Error("unencodable deadline accepted")
	}

	closeAndCheckEmpty(t, timers, events)
	// After Close, even invalid arguments report that the service is stopped.
	for _, tc := range []struct {
		target, name string
		generation   uint64
		deadline     time.Time
	}{
		{"a", "x", 1, epoch},
		{"", "x", 1, epoch},
		{"a", "", 1, epoch},
		{"a", "x", 0, epoch},
		{"a", "x", 1, time.Time{}},
		{"a", "x", 5, unencodable},
	} {
		if err := timers.Start(tc.target, tc.name, tc.generation, tc.deadline); !errors.Is(err, engine.ErrTimersStopped) {
			t.Errorf("Start(%+v) after Close: %v", tc, err)
		}
		if err := timers.Cancel(tc.target, tc.name, tc.generation); !errors.Is(err, engine.ErrTimersStopped) {
			t.Errorf("Cancel(%+v) after Close: %v", tc, err)
		}
	}
}

func TestDecodeTimerExpiry(t *testing.T) {
	valid := engine.StartTimer("x", 1, epoch).Data
	for name, e := range map[string]engine.Event{
		"wrong type":    {Type: "other", Data: valid},
		"no payload":    {Type: engine.TimerExpired},
		"not JSON":      {Type: engine.TimerExpired, Data: []byte("x")},
		"no name":       {Type: engine.TimerExpired, Data: engine.StartTimer("", 1, epoch).Data},
		"generation 0":  {Type: engine.TimerExpired, Data: engine.StartTimer("x", 0, epoch).Data},
		"zero deadline": {Type: engine.TimerExpired, Data: engine.CancelTimer("x", 1).Data},
	} {
		if p, err := engine.DecodeTimerExpiry(e); err == nil {
			t.Errorf("%s: decoded %+v", name, p)
		}
	}
	// A deadline that cannot be encoded leaves the action without parameters.
	if a := engine.StartTimer("x", 1, time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)); a.Data != nil {
		t.Errorf("data = %s", a.Data)
	}
}
