// Package llm defines the provider-neutral contract for model calls. The
// workflow engine, not the model provider, owns tool authorization.
package llm

import (
	"context"
	"encoding/json"
	"math"
)

type Agent interface {
	Run(context.Context, Request) (Response, error)
}

// Request is one model call. A conversation with tools is stateless: the
// caller replays History, and the adapter turns it into its provider's wire
// format.
type Request struct {
	Instructions string
	Prompt       string
	Tools        []ToolDef // Offered to the model; none means a text-only call.
	History      []Round   // Earlier tool rounds, oldest first.
}

// ToolDef describes a tool the model may call. Schema is a JSON Schema object
// describing the arguments.
type ToolDef struct {
	Name        string
	Description string
	Schema      json.RawMessage
}

// ToolCall is a tool invocation requested by the model.
type ToolCall struct {
	ID    string // Pairs the call with its result.
	Name  string
	Input json.RawMessage // A valid JSON value; the model's arguments, unvalidated.
}

// ToolResult answers one ToolCall.
type ToolResult struct {
	CallID  string
	Content string
	IsError bool
}

// Round is one model turn that requested tools, with the results returned.
// State is opaque to callers: the adapter's exact replayable record of the
// model's turn (including any reasoning content its API requires back).
type Round struct {
	State   json.RawMessage
	Results []ToolResult
}

// Response is a final answer (Text) or a request for tools (Calls and State);
// never both. Incomplete output is an error, not a Response. A response the
// adapter decoded but refused returns only Usage and Served with its error,
// because the provider bills for it.
type Response struct {
	Text   string
	Calls  []ToolCall
	State  json.RawMessage
	Usage  Usage
	Served Served
	// Billing is how the provider charged the call: BillingPlan for a
	// subscription plan, empty for metered API use.
	Billing string
	// Quota is what the provider reported about the plan with this call, if
	// anything.
	Quota *Quota
}

// Served is what the provider says answered the call. It may differ from the
// model asked for, for example behind a router or gateway. Each field is empty
// when the provider did not say; it is never filled from the request.
type Served struct {
	Model    string // The model that answered.
	Provider string // The upstream provider that served it, when a gateway reports one.
	ID       string // The provider's response ID, for tracing a charge.
}

// CostUnitCredits is the unit of a cost reported by OpenRouter (`usage.cost`,
// "Cost in credits"). OpenRouter's base currency is US dollars.
const CostUnitCredits = "credits"

// maxReportedCost bounds a plausible charge for one call, in the reported unit.
// Anything larger is treated as unknown, not as a reason to trust a bad value.
const maxReportedCost = 1000.0

// Usage is the token usage a provider reported for one call, normalized so
// providers can be compared and nothing is counted twice.
//
// InputTokens is every input token billed, cached or not, and OutputTokens is
// every output token billed, reasoning included. The optional details are
// subsets of those totals and are never added to them. Every count is a
// pointer: nil was not reported (unknown), which is different from a reported
// 0, and a missing count is never read as 0. Adapters convert
// each provider's convention: Claude reports cache reads and writes outside
// its input_tokens, so its adapter adds them in; OpenAI already includes
// cached tokens in input_tokens and reasoning tokens in output_tokens.
type Usage struct {
	InputTokens  *int `json:"input_tokens,omitempty"`
	OutputTokens *int `json:"output_tokens,omitempty"`

	CacheReadTokens  *int `json:"cache_read_tokens,omitempty"`  // Part of InputTokens.
	CacheWriteTokens *int `json:"cache_write_tokens,omitempty"` // Part of InputTokens.
	ReasoningTokens  *int `json:"reasoning_tokens,omitempty"`   // Part of OutputTokens.

	// ReportedCost is the charge the provider states for the call, in
	// CostUnit; nil when it did not state one.
	ReportedCost *float64 `json:"reported_cost,omitempty"`
	CostUnit     string   `json:"reported_cost_unit,omitempty"`
	// BYOK is true when the provider says the call used the caller's own
	// upstream key, in which case ReportedCost may leave out the upstream
	// provider's charge.
	BYOK *bool `json:"byok,omitempty"`
	// NotionalCost is a locally computed list-price figure for the tokens, not a
	// charge: a plan call costs no dollars. It is recorded for information and
	// never counts against a dollar limit.
	NotionalCost *float64 `json:"notional_cost_usd,omitempty"`
}

// Total returns the reported input plus output tokens. A count that was not
// reported adds nothing, so with partial usage Total is a lower bound.
func (u Usage) Total() int { return deref(u.InputTokens) + deref(u.OutputTokens) }

// Reported reports whether the provider reported at least one token count. An
// explicit 0 is reported.
func (u Usage) Reported() bool { return u.InputTokens != nil || u.OutputTokens != nil }

// Complete reports whether the provider reported both the input and the output
// count, zeros included. Token limits can only be enforced on complete usage.
func (u Usage) Complete() bool { return u.InputTokens != nil && u.OutputTokens != nil }

// Detailed reports whether the provider reported any optional detail count.
func (u Usage) Detailed() bool {
	return u.CacheReadTokens != nil || u.CacheWriteTokens != nil || u.ReasoningTokens != nil
}

// Sanitize returns u with every invalid (negative) count removed, and the JSON
// names of the counts it removed. A removed count is unknown, never 0, so a
// call whose total was invalid lacks complete usage, and an invalid count can
// never subtract from a run's totals. The charge and the valid counts stay.
func (u Usage) Sanitize() (Usage, []string) {
	var dropped []string
	for _, f := range []struct {
		name string
		p    **int
	}{
		{"input_tokens", &u.InputTokens}, {"output_tokens", &u.OutputTokens},
		{"cache_read_tokens", &u.CacheReadTokens}, {"cache_write_tokens", &u.CacheWriteTokens},
		{"reasoning_tokens", &u.ReasoningTokens},
	} {
		if *f.p != nil && **f.p < 0 {
			*f.p, dropped = nil, append(dropped, f.name)
		}
	}
	return u, dropped
}

// LowerBound returns the fewest tokens the reported counts prove were used:
// Total, plus, for a total that was not reported, its reported details (cache
// tokens are part of the input total and reasoning tokens part of the output
// total, so they are added only when that total is unknown, never twice). Call
// it on sanitized usage.
func (u Usage) LowerBound() int {
	n := u.Total()
	if u.InputTokens == nil {
		n += deref(u.CacheReadTokens) + deref(u.CacheWriteTokens)
	}
	if u.OutputTokens == nil {
		n += deref(u.ReasoningTokens)
	}
	return n
}

// Count returns a pointer to n, for building a reported count.
func Count(n int) *int { return &n }

func deref(p *int) int {
	if p == nil {
		return 0
	}
	return *p
}

// TrustedCost returns the reported cost in US dollars when it can be relied on
// for a cost limit: present, finite, not negative, not absurd, in a known unit
// (credits are dollar-denominated), and not a BYOK call, whose cost may exclude
// the upstream provider's charge.
func (u Usage) TrustedCost() (float64, bool) {
	c := u.ReportedCost
	if c == nil || math.IsNaN(*c) || *c < 0 || *c > maxReportedCost || u.CostUnit != CostUnitCredits {
		return 0, false
	}
	if u.BYOK != nil && *u.BYOK {
		return 0, false
	}
	return *c, true
}
