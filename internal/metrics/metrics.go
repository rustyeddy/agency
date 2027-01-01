// Package metrics summarizes the time, tokens and cost a journal recorded. It
// only reads. A value the journal did not record is unknown, never zero: every
// sum covers only the attempts that recorded the value, and the coverage says
// how many that was.
package metrics

import (
	"encoding/json"
	"fmt"
	"sort"
	"time"

	"github.com/rustyeddy/agency/internal/journal"
	"github.com/rustyeddy/agency/internal/llm"
)

// Grouping dimensions.
const (
	ByRun      = "run"
	ByWorkflow = "workflow"
	ByAgent    = "agent"
	ByRole     = "role"
	ByModel    = "model"  // Requested provider and model.
	ByServed   = "served" // Served provider and model.
	// ByBilling separates calls on a subscription plan ("plan") from metered
	// API calls ("api", which includes every call written before plans) and from
	// plan-provider calls whose plan billing was not confirmed ("unknown").
	ByBilling = "billing"
	// ByStep separates the workflow steps of each run.
	ByStep = "step"
)

// Dimensions lists the valid values of Filter.By, in display order.
var Dimensions = []string{ByRun, ByWorkflow, ByAgent, ByRole, ByModel, ByServed, ByBilling, ByStep}

const unknown = "(unknown)"

// Filter selects what to report. Zero fields select everything. Since and Until
// bound the UTC start of a run, Until exclusive; a call whose run record is
// missing is dated by its own start.
type Filter struct {
	Run          string
	Since, Until time.Time
	By           string // Defaults to ByRun.
}

// Coverage says how many of Of items recorded the value.
type Coverage struct {
	Known int `json:"known"`
	Of    int `json:"of"`
}

// Reported is the provider-stated cost in one unit. Units are never mixed.
type Reported struct {
	Unit  string  `json:"unit"`
	Total float64 `json:"total"`
	Calls int     `json:"calls"`
}

// Row is one group's totals. Counts of attempts are exact; every other sum
// covers only its coverage. Durations are sums of each item's recorded
// monotonic elapsed time, or, for records written before that existed, of the
// difference of its timestamps (counted in the *FromTimestamps fields). ModelMS
// and ToolMS are time spent in calls, which can overlap, not wall time. WallMS
// is the sum of finished runs' wall time and is nil when it does not apply to
// the grouping.
//
// Attempts = Calls + Retries + FallbackSwitches: every attempt is the first
// of its logical call, a same-route retry, or a switch to the fallback.
type Row struct {
	Group          string `json:"group"`
	Runs           int    `json:"runs"`
	UnfinishedRuns int    `json:"unfinished_runs"`
	Calls          int    `json:"calls"` // Logical model calls (first attempts).
	Attempts       int    `json:"attempts"`
	Retries        int    `json:"retries"` // Same-route attempts after a retryable error.
	// FallbackSwitches are attempts that moved a logical call from its plan
	// to the fallback after the plan hit its limit during the call. They are
	// not retries.
	FallbackSwitches int `json:"fallback_switches"`
	Failures         int `json:"failures"` // Attempts with status error, refused responses included.
	ToolCalls        int `json:"tool_calls"`
	// PlanAttempts are attempts billed to a subscription plan: they have no
	// per-token charge, so they add tokens and time but no cost. FallbackAttempts
	// are all attempts served by a fallback in place of a plan: first attempts
	// switched before the call, fallback switches, and retries on the fallback.
	PlanAttempts     int `json:"plan_attempts"`
	FallbackAttempts int `json:"fallback_attempts"`

	// Each count sums the attempts that recorded it, with its own coverage;
	// TokenCoverage counts attempts that recorded both.
	InputTokens         *int64   `json:"input_tokens"` // Nil when no attempt recorded it.
	OutputTokens        *int64   `json:"output_tokens"`
	InputTokenCoverage  Coverage `json:"input_token_coverage"`
	OutputTokenCoverage Coverage `json:"output_token_coverage"`
	TokenCoverage       Coverage `json:"token_coverage"`

	// IncompleteUsageAttempts are attempts whose record says usage was not
	// complete (usage_complete false): the input or output total was missing or
	// invalid, so the attempt failed. IncompleteUsageTokens is what those
	// attempts counted against the run's token limit: the known totals plus,
	// for a missing total, its known details (the runtime's lower bound).
	// IncompleteUsageCoverage counts the attempts whose record has
	// usage_complete; older records without it are left out, never guessed.
	IncompleteUsageAttempts int      `json:"incomplete_usage_attempts"`
	IncompleteUsageTokens   int64    `json:"incomplete_usage_tokens"`
	IncompleteUsageCoverage Coverage `json:"incomplete_usage_coverage"`

	EstimatedUSD     *float64 `json:"estimated_cost_usd"`
	EstimateCoverage Coverage `json:"estimated_cost_coverage"`

	Reported         []Reported `json:"reported_cost"`
	ReportedCoverage Coverage   `json:"reported_cost_coverage"`

	ModelMS       *int64   `json:"model_time_ms"`
	ModelCoverage Coverage `json:"model_time_coverage"`
	ToolMS        *int64   `json:"tool_time_ms"`
	ToolCoverage  Coverage `json:"tool_time_coverage"`
	WallMS        *int64   `json:"wall_time_ms"`
	WallCoverage  Coverage `json:"wall_time_coverage"` // Finished runs of the runs.
	// How many of the known durations above are legacy values derived from
	// UTC timestamps, which a clock correction can distort, rather than
	// measured on a monotonic clock.
	ModelFromTimestamps int `json:"model_time_from_timestamps"`
	ToolFromTimestamps  int `json:"tool_time_from_timestamps"`
	WallFromTimestamps  int `json:"wall_time_from_timestamps"`
}

// Report is the result of Collect.
type Report struct {
	By     string `json:"by"`
	Totals Row    `json:"totals"`
	Groups []Row  `json:"groups"`
}

type run struct {
	Workflow   string    `json:"workflow"`
	Status     string    `json:"status"`
	StartedAt  time.Time `json:"started_at"`
	FinishedAt time.Time `json:"finished_at"`
	ElapsedNS  *int64    `json:"elapsed_ns"` // Absent in older records.
}

type call struct {
	RunID         string `json:"run_id"`
	AgentID       string `json:"agent_id"`
	Role          string `json:"role"`
	Provider      string `json:"provider"`
	Model         string `json:"model"`
	Call          int    `json:"call"`
	Attempt       int    `json:"attempt"`
	AttemptKind   string `json:"attempt_kind"` // Absent in older records: see attemptKind.
	Status        string `json:"status"`
	UsageReported *bool  `json:"usage_reported"` // Absent in old records.
	UsageComplete *bool  `json:"usage_complete"` // Present when a 0 count is a reported 0.
	InputTokens   *int64 `json:"input_tokens"`
	OutputTokens  *int64 `json:"output_tokens"`
	// Parts of the totals, recorded even when a total is unknown.
	CacheReadTokens  *int64    `json:"cache_read_tokens"`
	CacheWriteTokens *int64    `json:"cache_write_tokens"`
	ReasoningTokens  *int64    `json:"reasoning_tokens"`
	CostUSD          *float64  `json:"cost_usd"`
	ServedModel      string    `json:"served_model"`
	ServedProvider   string    `json:"served_provider"`
	ReportedCost     *float64  `json:"reported_cost"`
	CostUnit         string    `json:"reported_cost_unit"`
	Billing          string    `json:"billing"`       // "plan", or absent for metered API use.
	FallbackFrom     string    `json:"fallback_from"` // The plan this attempt replaced.
	StartedAt        time.Time `json:"started_at"`
	FinishedAt       time.Time `json:"finished_at"`
	ElapsedNS        *int64    `json:"elapsed_ns"` // Absent in older records.
	// The workflow step; absent from calls not made for one.
	Step  uint64 `json:"step"`
	State string `json:"state"`
}

type tool struct {
	RunID      string    `json:"run_id"`
	AgentID    string    `json:"agent_id"`
	ModelCall  int       `json:"model_call"`
	StartedAt  time.Time `json:"started_at"`
	FinishedAt time.Time `json:"finished_at"`
	ElapsedNS  *int64    `json:"elapsed_ns"` // Absent in older records.
	// A read agency made itself for a plan provider's call (model_call 0) says
	// which plan call it served.
	Billing  string `json:"billing"`
	Provider string `json:"provider"`
	Model    string `json:"model"`
	Role     string `json:"role"`
	Step     uint64 `json:"step"`
	State    string `json:"state"`
}

// Collect reads j and summarizes it. It uses the latest revision of each
// logical record, so revisions never count twice.
func Collect(j journal.Journal, f Filter) (Report, error) {
	if f.By == "" {
		f.By = ByRun
	}
	switch f.By {
	case ByRun, ByWorkflow, ByAgent, ByRole, ByModel, ByServed, ByBilling, ByStep:
	default:
		return Report{}, fmt.Errorf("unknown grouping %q (want one of %v)", f.By, Dimensions)
	}
	runs, err := readAll[run](j, "run")
	if err != nil {
		return Report{}, err
	}
	calls, err := readAll[call](j, "model_call")
	if err != nil {
		return Report{}, err
	}
	tools, err := readAll[tool](j, "tool_call")
	if err != nil {
		return Report{}, err
	}

	inScope := func(runID string, fallback time.Time) bool {
		if f.Run != "" && runID != f.Run {
			return false
		}
		t := fallback
		if r, ok := runs[runID]; ok {
			t = r.StartedAt
		}
		return (f.Since.IsZero() || !t.Before(f.Since)) && (f.Until.IsZero() || t.Before(f.Until))
	}

	b := builder{by: f.By, runs: runs, rows: map[string]*acc{}, total: newAcc(unknown)}
	for id, r := range runs {
		if inScope(id, r.StartedAt) {
			b.addRun(id)
		}
	}
	byID := map[string]call{} // run/agent/call-n, to place tool calls.
	for id, c := range calls {
		byID[id] = c
	}
	for _, c := range calls {
		if inScope(c.RunID, c.StartedAt) {
			c.AttemptKind = attemptKind(c, byID)
			b.addCall(c)
		}
	}
	for _, t := range tools {
		if !inScope(t.RunID, t.StartedAt) {
			continue
		}
		c, matched := byID[fmt.Sprintf("%s/%s/call-%d", t.RunID, t.AgentID, t.ModelCall)] // Zero call if unknown.
		c.RunID, c.AgentID = t.RunID, t.AgentID
		if !matched {
			c.Step, c.State = t.Step, t.State
		}
		if c.Provider == "" && t.Provider != "" { // Not matched to a model call: use what it says it served.
			c.Billing, c.Provider, c.Model, c.Role = t.Billing, t.Provider, t.Model, t.Role
		}
		b.addTool(c, t)
	}
	return b.report(), nil
}

// Attempt kinds, as the model runtime records them.
const (
	kindFirst    = "first"
	kindRetry    = "retry"
	kindFallback = "fallback_switch"
)

// attemptKind classifies an attempt. Newer records say; for older ones it is
// inferred: a later attempt served by a fallback whose previous attempt (the
// call numbered one less, which the runtime always used for the same logical
// call) was not is a fallback switch, and any other later attempt is a retry.
func attemptKind(c call, byID map[string]call) string {
	switch {
	case c.AttemptKind != "":
		return c.AttemptKind
	case c.Attempt <= 1:
		return kindFirst
	case c.FallbackFrom != "":
		prev, ok := byID[fmt.Sprintf("%s/%s/call-%d", c.RunID, c.AgentID, c.Call-1)]
		if ok && prev.FallbackFrom == "" {
			return kindFallback
		}
	}
	return kindRetry
}

func readAll[T any](j journal.Journal, kind string) (map[string]T, error) {
	ids, err := j.List(kind)
	if err != nil {
		return nil, err
	}
	out := make(map[string]T, len(ids))
	for _, id := range ids {
		r, err := j.Latest(kind, id)
		if err != nil {
			return nil, err
		}
		var v T
		if err := json.Unmarshal(r.Payload, &v); err != nil {
			return nil, fmt.Errorf("decode %s %q: %w", kind, id, err)
		}
		out[id] = v
	}
	return out, nil
}

// acc accumulates one group.
type acc struct {
	row               Row
	runSet            map[string]bool
	reported          map[string]*Reported
	wall, model, tool int64 // Nanoseconds.
	in, out           int64
	est               float64
}

func newAcc(group string) *acc {
	return &acc{row: Row{Group: group}, runSet: map[string]bool{}, reported: map[string]*Reported{}}
}

type builder struct {
	by    string
	runs  map[string]run
	rows  map[string]*acc
	total *acc
}

func (b *builder) key(c call) string {
	switch b.by {
	case ByRun:
		return orUnknown(c.RunID)
	case ByWorkflow:
		return orUnknown(b.runs[c.RunID].Workflow)
	case ByAgent:
		return orUnknown(c.AgentID)
	case ByRole:
		return orUnknown(c.Role)
	case ByModel:
		return pair(c.Provider, c.Model)
	case ByBilling:
		if c.Billing == "" {
			return "api"
		}
		return c.Billing
	case ByStep:
		if c.Step == 0 || c.State == "" {
			return unknown
		}
		return fmt.Sprintf("%s / %d / %s", orUnknown(c.RunID), c.Step, c.State)
	default:
		return pair(c.ServedProvider, c.ServedModel)
	}
}

func orUnknown(s string) string {
	if s == "" {
		return unknown
	}
	return s
}

// pair names a provider and model group. A missing part stays marked, so a
// provider-only record never merges with a model of the same name, and the
// separator has spaces because model names contain "/".
func pair(provider, model string) string {
	if provider == "" && model == "" {
		return unknown
	}
	return orUnknown(provider) + " / " + orUnknown(model)
}

func (b *builder) group(key string) *acc {
	a := b.rows[key]
	if a == nil {
		a = newAcc(key)
		b.rows[key] = a
	}
	return a
}

// addRun counts a run, including runs with no model calls (dry runs), in the
// groups where a run is a meaningful member.
func (b *builder) addRun(id string) {
	b.total.addRun(id, b.runs)
	switch b.by {
	case ByRun, ByWorkflow:
		b.group(b.key(call{RunID: id})).addRun(id, b.runs)
	}
}

func (a *acc) addRun(id string, runs map[string]run) {
	if a.runSet[id] {
		return
	}
	a.runSet[id] = true
	a.row.Runs++
	a.row.WallCoverage.Of++
	r, ok := runs[id]
	if !ok {
		return
	}
	if r.Status == "running" || r.FinishedAt.IsZero() {
		a.row.UnfinishedRuns++
	} else if d, fromTS, ok := elapsed(r.ElapsedNS, r.StartedAt, r.FinishedAt); ok {
		a.wall += d
		a.row.WallCoverage.Known++
		if fromTS {
			a.row.WallFromTimestamps++
		}
	}
}

func (b *builder) addCall(c call) {
	b.total.addRun(c.RunID, b.runs)
	g := b.group(b.key(c))
	g.addRun(c.RunID, b.runs)
	b.total.addCall(c)
	g.addCall(c)
}

func (b *builder) addTool(c call, t tool) {
	b.total.addRun(t.RunID, b.runs)
	g := b.group(b.key(c))
	g.addRun(t.RunID, b.runs)
	b.total.addTool(t)
	g.addTool(t)
}

func (a *acc) addTool(t tool) {
	a.row.ToolCalls++
	a.row.ToolCoverage.Of++
	if d, fromTS, ok := elapsed(t.ElapsedNS, t.StartedAt, t.FinishedAt); ok {
		a.tool += d
		a.row.ToolCoverage.Known++
		if fromTS {
			a.row.ToolFromTimestamps++
		}
	}
}

// elapsed is an item's duration in nanoseconds: its recorded monotonic
// elapsed time when there is one (a measured 0 included), otherwise, for older
// records, the difference of its UTC timestamps (fromTimestamps), and unknown
// when neither is usable. A recorded elapsed time wins over timestamps that
// disagree with it, because the wall clock may have been corrected.
func elapsed(ns *int64, start, end time.Time) (d int64, fromTimestamps, ok bool) {
	if ns != nil {
		return *ns, false, *ns >= 0
	}
	if start.IsZero() || end.IsZero() || end.Before(start) {
		return 0, false, false
	}
	return end.Sub(start).Nanoseconds(), true, true
}

func (a *acc) addCall(c call) {
	r := &a.row
	r.Attempts++
	switch c.AttemptKind {
	case kindFirst:
		r.Calls++
	case kindFallback:
		r.FallbackSwitches++
	default:
		r.Retries++
	}
	if c.Status != "ok" {
		r.Failures++
	}
	if c.Billing == "plan" {
		r.PlanAttempts++
	}
	if c.FallbackFrom != "" {
		r.FallbackAttempts++
	}
	// Records with usage_complete keep each count as reported: absent is
	// unknown and 0 is 0. Older records cannot tell a missing count from 0
	// (a provider that gave one count got 0 for the other), so a 0 there is
	// unknown. Records without usage_reported also always carry a cost, so
	// its 0 is unknown too.
	exact, old := c.UsageComplete != nil, c.UsageReported == nil
	inKnown, outKnown := countKnown(c.InputTokens, exact), countKnown(c.OutputTokens, exact)
	r.InputTokenCoverage.Of++
	r.OutputTokenCoverage.Of++
	r.TokenCoverage.Of++
	if inKnown {
		a.in += *c.InputTokens
		r.InputTokenCoverage.Known++
	}
	if outKnown {
		a.out += *c.OutputTokens
		r.OutputTokenCoverage.Known++
	}
	if inKnown && outKnown {
		r.TokenCoverage.Known++
	}
	r.IncompleteUsageCoverage.Of++
	if c.UsageComplete != nil {
		r.IncompleteUsageCoverage.Known++
		if !*c.UsageComplete {
			r.IncompleteUsageAttempts++
			r.IncompleteUsageTokens += chargedLowerBound(c)
		}
	}
	r.EstimateCoverage.Of++
	if c.CostUSD != nil && !(old && *c.CostUSD == 0) {
		a.est += *c.CostUSD
		r.EstimateCoverage.Known++
	}
	r.ReportedCoverage.Of++
	if c.ReportedCost != nil {
		unit := c.CostUnit
		x := a.reported[unit]
		if x == nil {
			x = &Reported{Unit: unit}
			a.reported[unit] = x
		}
		x.Total += *c.ReportedCost
		x.Calls++
		r.ReportedCoverage.Known++
	}
	r.ModelCoverage.Of++
	if d, fromTS, ok := elapsed(c.ElapsedNS, c.StartedAt, c.FinishedAt); ok {
		a.model += d
		r.ModelCoverage.Known++
		if fromTS {
			r.ModelFromTimestamps++
		}
	}
}

// chargedLowerBound is what the runtime counted against the token limit for a
// record with usage_complete, computed the same way: llm.Usage.LowerBound on
// sanitized counts.
func chargedLowerBound(c call) int64 {
	u, _ := llm.Usage{
		InputTokens: toInt(c.InputTokens), OutputTokens: toInt(c.OutputTokens),
		CacheReadTokens: toInt(c.CacheReadTokens), CacheWriteTokens: toInt(c.CacheWriteTokens),
		ReasoningTokens: toInt(c.ReasoningTokens),
	}.Sanitize()
	return int64(u.LowerBound())
}

func toInt(n *int64) *int {
	if n == nil {
		return nil
	}
	return llm.Count(int(*n))
}

// countKnown reports whether a recorded token count is known: present, and,
// in a record that cannot tell a missing count from 0, not 0.
func countKnown(n *int64, exact bool) bool {
	// A negative count is invalid, never a credit.
	return n != nil && *n >= 0 && (exact || *n > 0)
}

func (a *acc) finish(wall bool) Row {
	r := a.row
	r.Reported = make([]Reported, 0, len(a.reported))
	for _, x := range a.reported {
		r.Reported = append(r.Reported, *x)
	}
	sort.Slice(r.Reported, func(i, j int) bool { return r.Reported[i].Unit < r.Reported[j].Unit })
	if r.InputTokenCoverage.Known > 0 {
		r.InputTokens = &a.in
	}
	if r.OutputTokenCoverage.Known > 0 {
		r.OutputTokens = &a.out
	}
	if r.EstimateCoverage.Known > 0 {
		r.EstimatedUSD = &a.est
	}
	if r.ModelCoverage.Known > 0 {
		r.ModelMS = ms(a.model)
	}
	if r.ToolCoverage.Known > 0 {
		r.ToolMS = ms(a.tool)
	}
	if wall {
		if r.WallCoverage.Known > 0 {
			r.WallMS = ms(a.wall)
		}
	} else {
		r.WallCoverage, r.WallFromTimestamps = Coverage{}, 0
	}
	return r
}

// ms converts summed nanoseconds to whole milliseconds.
func ms(ns int64) *int64 {
	m := ns / int64(time.Millisecond)
	return &m
}

func (b *builder) report() Report {
	wall := b.by == ByRun || b.by == ByWorkflow
	rep := Report{By: b.by, Totals: b.total.finish(true), Groups: []Row{}}
	rep.Totals.Group = "total"
	keys := make([]string, 0, len(b.rows))
	for k := range b.rows {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		rep.Groups = append(rep.Groups, b.rows[k].finish(wall))
	}
	return rep
}
