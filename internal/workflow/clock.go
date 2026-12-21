package workflow

import "time"

// Clock supplies the two kinds of time a run records: wall-clock endpoints and
// elapsed time. They are separate because the wall clock can be corrected
// (NTP, a manual change) while a run is in progress, and the difference of two
// wall-clock readings then misstates how long something took.
type Clock interface {
	// Now returns the current wall-clock time. Callers record it in UTC.
	Now() time.Time
	// Monotonic returns a reading of a clock that only moves forward, from an
	// arbitrary fixed origin. Only the difference of two readings means
	// anything.
	Monotonic() time.Duration
}

// SystemClock is the process's own clocks.
type SystemClock struct{}

var origin = time.Now() // Carries Go's monotonic reading.

func (SystemClock) Now() time.Time { return time.Now() }

// Monotonic uses Go's monotonic clock reading, which wall-clock changes do not
// affect.
func (SystemClock) Monotonic() time.Duration { return time.Since(origin) }

// Stopwatch times one piece of work: the UTC wall-clock start and finish, and
// the monotonic elapsed time between them.
type Stopwatch struct {
	clock   Clock
	Started time.Time // UTC.
	mono    time.Duration
}

// StartStopwatch starts timing on c, or on the SystemClock when c is nil.
func StartStopwatch(c Clock) Stopwatch {
	if c == nil {
		c = SystemClock{}
	}
	return Stopwatch{clock: c, Started: c.Now().UTC(), mono: c.Monotonic()}
}

// Stop returns the UTC finish time and the monotonic elapsed time in
// nanoseconds. Elapsed is nil (unknown) if the clock went backwards, which a
// monotonic clock does not do, so a bad reading is never recorded as a
// duration. A measured zero is returned as 0.
func (s Stopwatch) Stop() (finished time.Time, elapsedNS *int64) {
	finished = s.clock.Now().UTC()
	if d := s.clock.Monotonic() - s.mono; d >= 0 {
		n := int64(d)
		elapsedNS = &n
	}
	return finished, elapsedNS
}
