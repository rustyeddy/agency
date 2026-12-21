package workflow

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

type fakeClock struct {
	mu   sync.Mutex
	wall time.Time
	mono time.Duration
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.wall
}

func (c *fakeClock) Monotonic() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.mono
}

func (c *fakeClock) step(wall, elapsed time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.wall, c.mono = c.wall.Add(wall), c.mono+elapsed
}

type recorder struct {
	steps    []Step
	finished []Run
}

func (r *recorder) RunStarted(Run) error { return nil }
func (r *recorder) StepFinished(_ string, s Step) error {
	r.steps = append(r.steps, s)
	return nil
}
func (r *recorder) RunFinished(run Run) error {
	r.finished = append(r.finished, run)
	return nil
}

func ns(p *int64) any {
	if p == nil {
		return nil
	}
	return time.Duration(*p)
}

// Runs and steps keep UTC endpoints from the wall clock and measure their
// duration on the monotonic clock, so a correction during a step changes the
// endpoints but not the elapsed time, on success, failure and cancellation.
func TestRunAndStepElapsedIgnoreClockCorrections(t *testing.T) {
	start := time.Date(2026, 3, 1, 10, 0, 0, 0, time.FixedZone("X", 3600))
	for name, tc := range map[string]struct {
		fail       error
		cancel     bool
		wantStatus string
		steps      int
	}{
		"success":      {wantStatus: "succeeded", steps: 2},
		"failure":      {fail: errors.New("boom"), wantStatus: "failed", steps: 1},
		"cancellation": {cancel: true, wantStatus: "canceled", steps: 1},
	} {
		t.Run(name, func(t *testing.T) {
			clk := &fakeClock{wall: start, mono: time.Hour}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			rt := runtimeFunc(func(context.Context, Task, CallTool) (string, error) {
				clk.step(-2*time.Hour, 3*time.Second) // The wall clock is set back during the step.
				if tc.cancel {
					cancel()
				}
				return "out", tc.fail
			})
			e, err := New(fixture(), rt, nil, "dry-run")
			if err != nil {
				t.Fatal(err)
			}
			obs := &recorder{}
			run, _ := e.WithObserver(obs).WithClock(clk).Run(ctx, "w", "evaluate")
			if run.Status != tc.wantStatus || len(obs.steps) != tc.steps {
				t.Fatalf("status %s, %d steps", run.Status, len(obs.steps))
			}
			if run.StartedAt.Location() != time.UTC || !run.FinishedAt.Before(run.StartedAt) {
				t.Errorf("endpoints %v .. %v: UTC, and the finish reads earlier after the correction", run.StartedAt, run.FinishedAt)
			}
			if got, want := ns(run.ElapsedNS), time.Duration(tc.steps)*3*time.Second; got != want {
				t.Errorf("run elapsed %v, want %v", got, want)
			}
			for _, s := range obs.steps {
				if ns(s.ElapsedNS) != 3*time.Second {
					t.Errorf("step %s elapsed %v", s.AgentID, ns(s.ElapsedNS))
				}
			}
		})
	}
}

// A step in which no monotonic time passes records a measured zero, not an
// unknown, and a clock that runs backwards records unknown, not a negative.
func TestStopwatchZeroAndBackwards(t *testing.T) {
	clk := &fakeClock{wall: time.Unix(0, 0), mono: time.Minute}
	sw := StartStopwatch(clk)
	if _, d := sw.Stop(); d == nil || *d != 0 {
		t.Fatalf("measured zero = %v", ns(d))
	}
	clk.step(time.Second, -time.Second)
	if _, d := sw.Stop(); d != nil {
		t.Fatalf("backwards = %v, want unknown", ns(d))
	}
	// The system clock is monotonic.
	if _, d := StartStopwatch(nil).Stop(); d == nil || *d < 0 {
		t.Fatalf("system clock = %v", ns(d))
	}
}
