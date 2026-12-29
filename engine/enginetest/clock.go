// Package enginetest provides support for tests and simulations that use
// engine.
package enginetest

import (
	"slices"
	"sync"
	"time"

	"github.com/rustyeddy/agency/engine"
)

var _ engine.Clock = (*Clock)(nil)

// Clock is an engine.Clock that moves only when advanced, so that tests and
// simulations wait for no real time.
type Clock struct {
	mu     sync.Mutex
	now    time.Time
	alarms []alarm // pending
}

type alarm struct {
	deadline time.Time
	fired    chan time.Time
}

// NewClock returns a clock that reads start until it is advanced.
func NewClock(start time.Time) *Clock { return &Clock{now: start} }

// Now returns the simulated time.
func (c *Clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

// Alarm returns a channel that receives once the clock reaches deadline, and a
// function that discards the alarm.
func (c *Clock) Alarm(deadline time.Time) (<-chan time.Time, func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	fired := make(chan time.Time, 1)
	if deadline.After(c.now) {
		c.alarms = append(c.alarms, alarm{deadline, fired})
	} else {
		fired <- c.now
	}
	return fired, func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.alarms = slices.DeleteFunc(c.alarms, func(a alarm) bool { return a.fired == fired })
	}
}

// Advance moves the clock forward and fires the alarms that are then due.
func (c *Clock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
	c.alarms = slices.DeleteFunc(c.alarms, func(a alarm) bool {
		if a.deadline.After(c.now) {
			return false
		}
		a.fired <- c.now
		return true
	})
}
