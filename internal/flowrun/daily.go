package flowrun

// The daily cap on the spending of all hosted runs together. The usage is that
// of the model_call records. See docs/catalog.md.

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/rustyeddy/agency/accounting"
	"github.com/rustyeddy/agency/internal/catalog"
	"github.com/rustyeddy/agency/internal/model"
	"github.com/rustyeddy/agency/internal/workflow"
)

// capInterval is how often a run that waits for the cap looks at the clock. One
// timer until midnight would stand still while the computer sleeps.
const capInterval = time.Minute

// DayUsage is what the hosted runs used on a day, against the daily cap.
type DayUsage struct {
	Day         string  `json:"day"` // 2006-01-02, in the zone of the cap.
	Tokens      int     `json:"tokens"`
	CostUSD     float64 `json:"cost_usd"`     // Known spend, without plan calls.
	UnknownCost bool    `json:"unknown_cost"` // CostUSD is a lower bound.
	MaxTokens   int     `json:"max_tokens"`
	MaxCostUSD  float64 `json:"max_cost_usd"`
	Reached     bool    `json:"reached"`
}

// dailyCap is the cap and the tally of the latest day seen.
type dailyCap struct {
	max   catalog.Daily
	loc   *time.Location
	clock workflow.Clock
	poll  time.Duration

	mu sync.Mutex // Guards used.
	// used holds the day and its usage; the maximums and Reached are not kept.
	used DayUsage
}

// newDailyCap is the cap of a host with these options, or nil if it has none.
func newDailyCap(o HostOptions) (*dailyCap, error) {
	d := o.Catalog.Operator.Daily
	if d == nil {
		return nil, nil
	}
	loc, err := d.Location()
	if err != nil {
		return nil, err
	}
	c := &dailyCap{max: *d, loc: loc, clock: o.clock, poll: o.capPoll}
	if c.clock == nil {
		c.clock = workflow.SystemClock{}
	}
	if c.poll == 0 {
		c.poll = capInterval
	}
	return c, nil
}

// date is the day of t in the zone of the cap. Days are compared as such text,
// never by durations, as not every day has 24 hours.
func (c *dailyCap) date(t time.Time) string { return t.In(c.loc).Format(time.DateOnly) }

// roll starts an empty tally if date is later than that of the tally. An earlier
// one changes nothing, so a clock set back does not clear it. c.mu must be held.
func (c *dailyCap) roll(date string) {
	if date > c.used.Day {
		c.used = DayUsage{Day: date}
	}
}

// add counts a call for the day it ended on, unless that is past.
func (c *dailyCap) add(ended time.Time, call accounting.Call) {
	var one accounting.Tally
	one.Start(call)
	u := one.Totals()

	c.mu.Lock()
	defer c.mu.Unlock()
	date := c.date(ended)
	c.roll(date)
	if date < c.used.Day {
		return
	}
	c.used.Tokens += u.Tokens
	c.used.CostUSD += u.SpentUSD
	c.used.UnknownCost = c.used.UnknownCost || u.UnknownCost
}

// count counts the call of a model_call record.
func (c *dailyCap) count(payload json.RawMessage) error {
	_, ended, call, err := model.RecordedCall(payload)
	if err != nil {
		return err
	}
	c.add(ended, call)
	return nil
}

// usage is that of today.
func (c *dailyCap) usage() DayUsage {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.roll(c.date(c.clock.Now()))
	u := c.used
	u.MaxTokens, u.MaxCostUSD = c.max.MaxTokens, c.max.MaxCostUSD
	u.Reached = u.Tokens >= u.MaxTokens || u.CostUSD >= u.MaxCostUSD
	return u
}

// Today returns the usage of the day against the daily cap, and false if there
// is no cap.
func (h *Host) Today() (DayUsage, bool) {
	if h.daily == nil {
		return DayUsage{}, false
	}
	return h.daily.usage(), true
}

// restoreDay adds up the usage of today from the calls of the hosted runs in the
// journal. Every instance must have been taken and no run carried on with.
func (h *Host) restoreDay(ctx context.Context) error {
	if h.daily == nil {
		return nil
	}
	today := h.daily.usage().Day
	ids, err := h.journal.List("model_call")
	if err != nil {
		return fmt.Errorf("the usage of today: %w", err)
	}
	needed := map[string]bool{} // By run, once looked at.
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return err
		}
		runID, _, _ := strings.Cut(id, "/")
		if h.runs[runID] == nil {
			continue // Not a hosted run.
		}
		need, seen := needed[runID]
		if !seen {
			// Nothing was called since the final record of a run. One whose
			// latest record cannot be read may have called today.
			latest, _, err := latestRun(h.journal, runID)
			need = err != nil || latest.Status == statusRunning || h.daily.date(latest.FinishedAt) >= today
			needed[runID] = need
		}
		if !need {
			continue
		}
		rec, err := h.journal.Latest("model_call", id)
		if err == nil {
			err = h.daily.count(rec.Payload)
		}
		if err != nil {
			return fmt.Errorf("the usage of today: model_call record %q: %w", id, err)
		}
	}
	return nil
}

// admit waits until an agent step of the run may start: the daily cap does not
// hold it, and it has a slot, which release gives back. A run that waits for the
// cap holds no slot.
func (h *Host) admit(ctx context.Context, run *hostRun) (release func(), err error) {
	release = func() { <-h.slots }
	capped := func() bool { return h.daily != nil && h.daily.usage().Reached }
	waiting := false
	for {
		if capped() {
			if !waiting {
				waiting = true
				h.capWaits(run, true)
				u := h.daily.usage()
				slog.Warn("the daily cap is reached; the run waits", "run", run.info.RunID, "day", u.Day,
					"tokens", u.Tokens, "max_tokens", u.MaxTokens, "cost_usd", u.CostUSD, "max_cost_usd", u.MaxCostUSD)
			}
			t := time.NewTimer(h.daily.poll)
			select {
			case <-t.C:
				continue
			case <-ctx.Done():
				t.Stop()
				// The status stays; a later session of the run does not wait yet.
				h.mu.Lock()
				run.capped = false
				h.mu.Unlock()
				return nil, ctx.Err()
			}
		}
		if waiting {
			waiting = false
			h.capWaits(run, false)
		}
		select {
		case h.slots <- struct{}{}:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		if err := ctx.Err(); err != nil {
			release()
			return nil, err
		}
		// The step that had the slot before may have reached the cap.
		if !capped() {
			return release, nil
		}
		release()
	}
}

// capWaits tells that a run begins or ends to wait for the daily cap.
func (h *Host) capWaits(run *hostRun, waits bool) {
	h.update(run, func(i *HostedRun) {
		run.capped = waits
		if waits {
			i.Status, i.WaitingFor = statusWaiting, waitingForCap
		} else {
			i.Status, i.WaitingFor = statusRunning, ""
		}
	})
}
