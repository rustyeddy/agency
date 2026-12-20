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
)

// Dimensions lists the valid values of Filter.By, in display order.
var Dimensions = []string{ByRun, ByWorkflow, ByAgent, ByRole, ByModel, ByServed, ByBilling}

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
// covers only its coverage. Durations are sums over recorded timestamps, so
// ModelMS and ToolMS are time spent in calls, not wall time. WallMS is the sum
// of run start to finish for finished runs and is nil when it does not apply
// to the grouping.
type Row struct {
	Group          string `json:"group"`
	Runs           int    `json:"runs"`
	UnfinishedRuns int    `json:"unfinished_runs"`
	Calls          int    `json:"calls"` // Logical model calls (first attempts).
	Attempts       int    `json:"attempts"`
	Retries        int    `json:"retries"`  // Attempts after the first.
	Failures       int    `json:"failures"` // Attempts with status error, refused responses included.
	ToolCalls      int    `json:"tool_calls"`
	// PlanAttempts are attempts billed to a subscription plan: they have no
	// per-token charge, so they add tokens and time but no cost. FallbackAttempts
	// are attempts that replaced a plan that was used up or reported its limit.
	PlanAttempts     int `json:"plan_attempts"`
	FallbackAttempts int `json:"fallback_attempts"`

	InputTokens   *int64   `json:"input_tokens"` // Nil when no attempt recorded it.
	OutputTokens  *int64   `json:"output_tokens"`
	TokenCoverage Coverage `json:"token_coverage"`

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
}

type call struct {
	RunID          string    `json:"run_id"`
	AgentID        string    `json:"agent_id"`
	Role           string    `json:"role"`
	Provider       string    `json:"provider"`
	Model          string    `json:"model"`
	Call           int       `json:"call"`
	Attempt        int       `json:"attempt"`
	Status         string    `json:"status"`
	UsageReported  *bool     `json:"usage_reported"` // Absent in old records.
	InputTokens    *int64    `json:"input_tokens"`
	OutputTokens   *int64    `json:"output_tokens"`
	CostUSD        *float64  `json:"cost_usd"`
	ServedModel    string    `json:"served_model"`
	ServedProvider string    `json:"served_provider"`
	ReportedCost   *float64  `json:"reported_cost"`
	CostUnit       string    `json:"reported_cost_unit"`
	Billing        string    `json:"billing"`       // "plan", or absent for metered API use.
	FallbackFrom   string    `json:"fallback_from"` // The plan this attempt replaced.
	StartedAt      time.Time `json:"started_at"`
	FinishedAt     time.Time `json:"finished_at"`
}

type tool struct {
	RunID      string    `json:"run_id"`
	AgentID    string    `json:"agent_id"`
	ModelCall  int       `json:"model_call"`
	StartedAt  time.Time `json:"started_at"`
	FinishedAt time.Time `json:"finished_at"`
	// A read agency made itself for a plan provider's call (model_call 0) says
	// which plan call it served.
	Billing  string `json:"billing"`
	Provider string `json:"provider"`
	Model    string `json:"model"`
	Role     string `json:"role"`
}

// Collect reads j and summarizes it. It uses the latest revision of each
// logical record, so revisions never count twice.
func Collect(j journal.Journal, f Filter) (Report, error) {
	if f.By == "" {
		f.By = ByRun
	}
	switch f.By {
	case ByRun, ByWorkflow, ByAgent, ByRole, ByModel, ByServed, ByBilling:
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
		if inScope(c.RunID, c.StartedAt) {
			b.addCall(c)
		}
	}
	for _, t := range tools {
		if !inScope(t.RunID, t.StartedAt) {
			continue
		}
		c := byID[fmt.Sprintf("%s/%s/call-%d", t.RunID, t.AgentID, t.ModelCall)] // Zero call if unknown.
		c.RunID, c.AgentID = t.RunID, t.AgentID
		if c.Provider == "" && t.Provider != "" { // Not matched to a model call: use what it says it served.
			c.Billing, c.Provider, c.Model, c.Role = t.Billing, t.Provider, t.Model, t.Role
		}
		b.addTool(c, t)
	}
	return b.report(), nil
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
	row                  Row
	runSet               map[string]bool
	reported             map[string]*Reported
	wall                 int64
	in, out, model, tool int64
	est                  float64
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
	} else if !r.FinishedAt.Before(r.StartedAt) {
		a.wall += r.FinishedAt.Sub(r.StartedAt).Milliseconds()
		a.row.WallCoverage.Known++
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
	if d, ok := span(t.StartedAt, t.FinishedAt); ok {
		a.tool += d
		a.row.ToolCoverage.Known++
	}
}

func span(start, end time.Time) (int64, bool) {
	if start.IsZero() || end.IsZero() || end.Before(start) {
		return 0, false
	}
	return end.Sub(start).Milliseconds(), true
}

func (a *acc) addCall(c call) {
	r := &a.row
	r.Attempts++
	if c.Attempt <= 1 {
		r.Calls++
	} else {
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
	// Old records have no usage_reported and always carry tokens and cost, so a
	// zero there is "zero or unknown": treat it as unknown. Newer records omit
	// what is unknown, so a recorded 0 is a real 0.
	old := c.UsageReported == nil
	r.TokenCoverage.Of++
	if tokensKnown(c, old) {
		r.TokenCoverage.Known++
		if c.InputTokens != nil {
			a.in += *c.InputTokens
		}
		if c.OutputTokens != nil {
			a.out += *c.OutputTokens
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
	if d, ok := span(c.StartedAt, c.FinishedAt); ok {
		a.model += d
		r.ModelCoverage.Known++
	}
}

// tokensKnown reports whether the call recorded token counts. An old record
// with no tokens counted is unknown.
func tokensKnown(c call, old bool) bool {
	if c.InputTokens == nil && c.OutputTokens == nil {
		return false
	}
	if !old {
		return true
	}
	var n int64
	if c.InputTokens != nil {
		n += *c.InputTokens
	}
	if c.OutputTokens != nil {
		n += *c.OutputTokens
	}
	return n > 0
}

func (a *acc) finish(wall bool) Row {
	r := a.row
	r.Reported = make([]Reported, 0, len(a.reported))
	for _, x := range a.reported {
		r.Reported = append(r.Reported, *x)
	}
	sort.Slice(r.Reported, func(i, j int) bool { return r.Reported[i].Unit < r.Reported[j].Unit })
	if r.TokenCoverage.Known > 0 {
		r.InputTokens, r.OutputTokens = &a.in, &a.out
	}
	if r.EstimateCoverage.Known > 0 {
		r.EstimatedUSD = &a.est
	}
	if r.ModelCoverage.Known > 0 {
		r.ModelMS = &a.model
	}
	if r.ToolCoverage.Known > 0 {
		r.ToolMS = &a.tool
	}
	if wall {
		if r.WallCoverage.Known > 0 {
			w := a.wall
			r.WallMS = &w
		}
	} else {
		r.WallCoverage = Coverage{}
	}
	return r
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
