package claudecode

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/rustyeddy/agency/internal/llm"
	"github.com/rustyeddy/agency/internal/strictjson"
)

type events struct {
	initSeen bool
	// apiKeySource is the first one any init event reported that is not
	// subscriptionKeySource, else subscriptionKeySource.
	apiKeySource string
	model        string
	tools        []string // Every tool any init event offered.
	noTools      bool     // Some init event listed no tools.
	text         string
	errText      string
	isError      bool
	resultSeen   bool
	usage        llm.Usage
	quota        *llm.Quota
	limited      bool  // A rate_limit_event rejected, or the error text says the limit is reached.
	resetsAt     int64 // Unix seconds, from a rate_limit_event.
	// overage is isUsingOverage from the rate-limit events: nil when no event
	// carried it, true when any did.
	overage *bool
	// planWindow is true once any rate-limit event reported a plan usage window.
	planWindow bool
	// unverified says why the output could not be verified as a whole, if not.
	unverified error
	results    int   // Result events.
	badResult  error // What checkResult found wrong with any of them.
	// These are the result event's; only the paid mode reads them.
	subtype    string
	modelUsage json.RawMessage
	saysError  bool // is_error itself; isError is also set by the subtype.
	apiStatus  int  // The HTTP status of an API error; 0 if there is none.
}

// rateLimitInfo is a rate_limit_event's rate_limit_info, as observed on a real
// subscription call: an overall status and reset, the overage (extra usage)
// state, and per-window utilization as a fraction of 1.
type rateLimitInfo struct {
	Status         string   `json:"status"`
	ResetsAt       int64    `json:"resetsAt"`
	Utilization    *float64 `json:"utilization"`
	OverageStatus  string   `json:"overageStatus"`
	IsUsingOverage *bool    `json:"isUsingOverage"`
	Windows        map[string]struct {
		Utilization *float64 `json:"utilization"`
		ResetsAt    *int64   `json:"resetsAt"`
		Status      string   `json:"status"`
	} `json:"unifiedWindows"`
}

// planWindows are the names of the subscription plan's usage windows, as
// observed.
var planWindows = []string{"five_hour", "seven_day"}

// windowOrder fixes the order of the known windows; others follow by name.
var windowOrder = []string{"five_hour", "seven_day"}

// planWindow reports that the event has a plan usage window with a utilization
// that is not negative and a reset time above zero.
func (i rateLimitInfo) planWindow() bool {
	return slices.ContainsFunc(planWindows, func(n string) bool {
		w := i.Windows[n]
		return w.Utilization != nil && *w.Utilization >= 0 && w.ResetsAt != nil && *w.ResetsAt > 0
	})
}

// quota turns the event into a snapshot: utilization becomes a percentage, and
// a rejected status, overall or of any window, means the limit is reached.
func (i rateLimitInfo) quota() (*llm.Quota, int64) {
	q := &llm.Quota{Source: "claude_code_rate_limit_event", Status: i.Status, Utilization: i.Utilization, OverageStatus: i.OverageStatus}
	reset := int64(0)
	if i.Status == "rejected" {
		q.Reached, reset = true, i.ResetsAt
	}
	names := make([]string, 0, len(i.Windows))
	for n := range i.Windows {
		if !slices.Contains(windowOrder, n) {
			names = append(names, n)
		}
	}
	slices.Sort(names)
	for _, n := range append(slices.Clone(windowOrder), names...) {
		w, ok := i.Windows[n]
		if !ok || w.Utilization == nil {
			continue
		}
		q.Windows = append(q.Windows, llm.QuotaWindow{Name: n, UsedPercent: *w.Utilization * 100, ResetsAt: w.ResetsAt})
		if w.Status == "rejected" {
			q.Reached = true
			if w.ResetsAt != nil && *w.ResetsAt > reset {
				reset = *w.ResetsAt
			}
		}
	}
	if q.Reached && reset == 0 {
		reset = i.ResetsAt
	}
	return q, reset
}

// parse reads the `stream-json` events: the init message (auth source, model,
// tools), rate limit events and the final result.
func parse(out []byte) events { return parseStream(bytes.NewReader(out)) }

// parseStream reads every line it can, so that a limit is seen even in output
// that does not verify, and records in unverified why it does not.
func parseStream(r io.Reader) events {
	var ev events
	fail := func(err error) {
		if ev.unverified == nil {
			ev.unverified = err
		}
	}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64<<10), outputLimit)
	for sc.Scan() {
		line := sc.Bytes()
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		if err := strictjson.CheckObject(line); err != nil {
			fail(err)
			if !json.Valid(line) {
				continue
			}
		}
		// Only the events read below need to have the expected shape.
		var head struct {
			Type    string `json:"type"`
			Subtype string `json:"subtype"`
		}
		if json.Unmarshal(line, &head) != nil {
			fail(errors.New("an event could not be decoded"))
			continue
		}
		if head.Type != "result" && head.Type != "rate_limit_event" && (head.Type != "system" || head.Subtype != "init") {
			continue
		}
		var e struct {
			Type         string   `json:"type"`
			Subtype      string   `json:"subtype"`
			APIKeySource string   `json:"apiKeySource"`
			Model        string   `json:"model"`
			Tools        []string `json:"tools"`
			IsError      bool     `json:"is_error"`
			Result       string   `json:"result"`
			Errors       []string `json:"errors"`
			// Raw, so that a bad value makes only the cost unknown.
			TotalCost  json.RawMessage `json:"total_cost_usd"`
			ModelUsage json.RawMessage `json:"modelUsage"`
			// Raw for the same reason.
			APIStatus json.RawMessage `json:"api_error_status"`
			Info      *rateLimitInfo  `json:"rate_limit_info"`
			Usage     *struct {
				// Pointers: an absent count is unknown, never 0.
				Input      *int `json:"input_tokens"`
				Output     *int `json:"output_tokens"`
				CacheRead  *int `json:"cache_read_input_tokens"`
				CacheWrite *int `json:"cache_creation_input_tokens"`
			} `json:"usage"`
		}
		if json.Unmarshal(line, &e) != nil {
			fail(errors.New("an init, rate-limit or result event could not be decoded"))
			continue
		}
		switch {
		case e.Type == "system" && e.Subtype == "init":
			// A violation is sticky: a later clean init event never hides it.
			if !ev.initSeen || ev.apiKeySource == subscriptionKeySource {
				ev.apiKeySource = e.APIKeySource
			}
			ev.initSeen, ev.model = true, e.Model
			ev.noTools = ev.noTools || len(e.Tools) == 0
			for _, t := range e.Tools {
				if !slices.Contains(ev.tools, t) {
					ev.tools = append(ev.tools, t)
				}
			}
		case e.Type == "rate_limit_event" && e.Info != nil:
			if o := e.Info.IsUsingOverage; o != nil {
				// Any event that says extra usage was used decides it.
				used := *o || (ev.overage != nil && *ev.overage)
				ev.overage = &used
			}
			ev.planWindow = ev.planWindow || e.Info.planWindow()
			q, reset := e.Info.quota()
			// An event without windows updates the status, not the windows.
			if len(q.Windows) == 0 && ev.quota != nil {
				q.Windows = ev.quota.Windows
			}
			if q.Reached {
				// A rejected window and its reset time are kept: a later,
				// allowed event (another window) must not overwrite them.
				ev.limited, ev.resetsAt = true, reset
				ev.quota = q
			} else if !ev.limited {
				ev.quota = q
			}
		case e.Type == "result":
			ev.results++
			if err := checkResult(line); err != nil {
				ev.badResult = err
			}
			ev.resultSeen, ev.isError = true, e.IsError || e.Subtype != "success"
			ev.subtype, ev.modelUsage, ev.saysError, ev.apiStatus = e.Subtype, e.ModelUsage, e.IsError, 0
			if json.Unmarshal(e.APIStatus, &ev.apiStatus) != nil {
				ev.apiStatus = 0
			}
			ev.text = e.Result
			if ev.isError {
				ev.errText = e.Result
				if ev.errText == "" {
					ev.errText = strings.Join(e.Errors, "; ")
				}
				if ev.errText == "" {
					ev.errText = e.Subtype
				}
			}
			if u := e.Usage; u != nil {
				// Claude reports cache reads and writes outside input_tokens. An
				// absent input_tokens leaves the input total unknown.
				ev.usage = llm.Usage{OutputTokens: u.Output,
					CacheReadTokens: u.CacheRead, CacheWriteTokens: u.CacheWrite}
				// A negative input_tokens stays as is, invalid, rather than
				// being masked by the cache counts added to it.
				if ev.usage.InputTokens = u.Input; u.Input != nil && *u.Input >= 0 {
					ev.usage.InputTokens = llm.Count(*u.Input + max(deref(u.CacheRead), 0) + max(deref(u.CacheWrite), 0))
				}
			}
			ev.usage.NotionalCost = cost(e.TotalCost)
		}
	}
	if err := sc.Err(); err != nil {
		fail(fmt.Errorf("the output could not be read to its end: %w", err))
	}
	return ev
}

// cost is total_cost_usd: nil (unknown, not zero) if absent, null, negative or
// not a number.
func cost(raw json.RawMessage) *float64 {
	var c *float64
	if json.Unmarshal(raw, &c) != nil || c == nil || *c < 0 {
		return nil
	}
	return c
}

func deref(p *int) int {
	if p == nil {
		return 0
	}
	return *p
}

// checkResult is the Strict check of one event that parse read as a result:
// subtype and is_error, and a success must have a string result. Keys must be
// spelled exactly, which a map decides and struct decoding does not.
func checkResult(line []byte) error {
	var m map[string]json.RawMessage
	if json.Unmarshal(line, &m) != nil {
		return errors.New("malformed result event")
	}
	var typ, subtype, result *string
	var isError *bool
	var errs []string
	for _, f := range []struct {
		name string
		to   any
	}{{"type", &typ}, {"subtype", &subtype}, {"is_error", &isError}, {"result", &result}, {"errors", &errs}} {
		if raw, ok := m[f.name]; ok && json.Unmarshal(raw, f.to) != nil {
			return errors.New("malformed result event: bad " + f.name)
		}
	}
	switch {
	case typ == nil || *typ != "result":
		return errors.New("malformed result event: no type")
	case subtype == nil || *subtype == "":
		return errors.New("the result event has no subtype")
	case isError == nil:
		return errors.New("the result event has no is_error")
	case *subtype == "success" && !*isError && result == nil:
		return errors.New("the successful result event has no result string")
	}
	return nil
}
