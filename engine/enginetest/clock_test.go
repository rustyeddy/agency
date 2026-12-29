package enginetest_test

import (
	"testing"
	"time"

	"github.com/rustyeddy/agency/engine/enginetest"
)

var epoch = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// checkFired checks that an alarm has fired with the expected time.
func checkFired(t *testing.T, name string, fired <-chan time.Time, want time.Time) {
	t.Helper()
	select {
	case got := <-fired:
		if !got.Equal(want) {
			t.Errorf("%s: fired with %v, want %v", name, got, want)
		}
	default:
		t.Errorf("%s: did not fire", name)
	}
}

func checkPending(t *testing.T, name string, fired <-chan time.Time) {
	t.Helper()
	select {
	case got := <-fired:
		t.Errorf("%s: fired with %v", name, got)
	default:
	}
}

func TestClockDueAlarm(t *testing.T) {
	clock := enginetest.NewClock(epoch)
	for name, deadline := range map[string]time.Time{
		"now":  epoch,
		"past": epoch.Add(-time.Second),
	} {
		fired, stop := clock.Alarm(deadline)
		defer stop()
		checkFired(t, name, fired, epoch)
	}
}

func TestClockAdvance(t *testing.T) {
	clock := enginetest.NewClock(epoch)
	fired, stop := clock.Alarm(epoch.Add(time.Minute))
	defer stop()
	checkPending(t, "before advancing", fired)

	clock.Advance(time.Second)
	checkPending(t, "before the deadline", fired)

	clock.Advance(59 * time.Second)
	want := epoch.Add(time.Minute)
	if now := clock.Now(); !now.Equal(want) {
		t.Errorf("Now = %v, want %v", now, want)
	}
	checkFired(t, "at the deadline", fired, want)
}

func TestClockStop(t *testing.T) {
	clock := enginetest.NewClock(epoch)
	fired, stop := clock.Alarm(epoch.Add(time.Minute))
	stop()
	clock.Advance(time.Minute)
	checkPending(t, "stopped alarm", fired)
}
