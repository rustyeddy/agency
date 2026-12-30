// Package accounting counts model calls and what they used, for the budget
// decisions of a workflow.
//
// A caller counts a call with Tally.Start before making it, accounts what it
// did with Tally.Finish, and reads Totals to decide whether another may be
// made. The package holds no limits and applies no policy, calls no provider
// and stores nothing: a caller that persists its calls rebuilds a Tally by
// starting each recorded one again.
//
// What a caller does not know stays unknown. A nil count or cost is not zero,
// and empty billing is not confirmed to be any kind. Turning what a provider
// said into these values, including deciding which reported cost can be
// trusted, is the job of the caller's adapter.
package accounting

import (
	"math"
	"slices"
)

// Billing is how a call was charged. Any value other than Plan and Metered,
// the empty one included, is unconfirmed.
type Billing string

// The confirmed kinds of billing.
const (
	Unconfirmed Billing = ""        // Not known how, or whether, it was billed.
	Plan        Billing = "plan"    // Served by a subscription plan: no per-token charge.
	Metered     Billing = "metered" // Billed per use.
)

// Route is a provider and model. An empty field is unknown.
type Route struct {
	Provider, Model string
}

// Usage is the tokens of a call. A nil count was not reported.
type Usage struct {
	InputTokens, OutputTokens *int
	// MinTokens is the fewest tokens the call is known to have used, for a
	// caller that can prove more than InputTokens plus OutputTokens, from the
	// parts of a total that was not reported for example.
	MinTokens int
}

// Tokens is the fewest tokens the call is known to have used.
func (u Usage) Tokens() int {
	n := 0
	for _, p := range []*int{u.InputTokens, u.OutputTokens} {
		if p != nil {
			n += *p
		}
	}
	return max(n, u.MinTokens)
}

// Call is one attempted model call.
type Call struct {
	Role              string // Whatever the caller groups spend by.
	Requested, Served Route  // What was asked for and what is said to have answered.
	Billing           Billing
	Usage             Usage
	// CostUSD is the charge for the call, or the caller's estimate of it, in US
	// dollars; nil is unknown, 0 is a known zero. A negative or non-finite one
	// is taken as unknown. That of a Plan call is never counted as spend.
	CostUSD *float64
}

// Totals is what the calls of a Tally add up to.
type Totals struct {
	Calls  int // Attempted calls, finished or not.
	Tokens int // A lower bound, as usage may be partial or absent.
	// SpentUSD is the known cost of the calls not billed to a plan. It is a
	// lower bound if UnknownCost.
	SpentUSD    float64
	UnknownCost bool // A call not billed to a plan has no known cost.
	OffPlan     bool // A call is not confirmed to be billed to a plan.
	Unconfirmed bool // A call is confirmed neither as Plan nor as Metered.
}

// MeteredUSD is the total cost of the calls not billed to a plan, or nil if one
// of them is unknown.
func (t Totals) MeteredUSD() *float64 {
	if t.UnknownCost {
		return nil
	}
	return &t.SpentUSD
}

// Tally is the calls made under one budget. The zero value is empty and ready
// to use. It is not safe for concurrent use; a caller that checks a limit and
// then starts a call must hold one lock across both.
type Tally struct {
	calls []Call
	// order is the call numbers in the order their facts were last given. Spend
	// is added up in it: floating-point sums depend on the order, and a cap may
	// be decided by the difference.
	order []int
}

// Start counts c as an attempted call and returns its number, from 1. Until
// Finish says more, c is all that is known of it: a call that is never finished
// stays counted, and unless c says otherwise it is of unconfirmed billing and
// unknown cost.
func (t *Tally) Start(c Call) int {
	t.calls = append(t.calls, normal(c))
	t.order = append(t.order, len(t.calls))
	return len(t.calls)
}

// Finish replaces what is known of call n with c, its result. It does nothing
// if there is no call n. Spend is added up in the order calls are finished.
func (t *Tally) Finish(n int, c Call) {
	if n >= 1 && n <= len(t.calls) {
		t.calls[n-1] = normal(c)
		i := slices.Index(t.order, n)
		t.order = append(slices.Delete(t.order, i, i+1), n)
	}
}

// Call returns call n as accounted, or the zero Call if there is none.
func (t *Tally) Call(n int) Call {
	if n < 1 || n > len(t.calls) {
		return Call{}
	}
	return normal(t.calls[n-1])
}

// Totals adds up the calls.
func (t *Tally) Totals() Totals {
	out := Totals{Calls: len(t.calls)}
	for _, n := range t.order {
		c := t.calls[n-1]
		out.Tokens += c.Usage.Tokens()
		if c.Billing == Plan {
			continue
		}
		out.OffPlan = true
		if c.Billing != Metered {
			out.Unconfirmed = true
		}
		if c.CostUSD == nil {
			out.UnknownCost = true
		} else {
			out.SpentUSD += *c.CostUSD
		}
	}
	return out
}

// RoleSpentUSD is the known cost of role's calls not billed to a plan.
func (t *Tally) RoleSpentUSD(role string) float64 {
	spent := 0.0
	for _, n := range t.order {
		if c := t.calls[n-1]; c.Role == role && c.Billing != Plan && c.CostUSD != nil {
			spent += *c.CostUSD
		}
	}
	return spent
}

// normal is c with invalid values unknown, sharing no memory with c.
func normal(c Call) Call {
	if p := c.CostUSD; p != nil {
		c.CostUSD = nil
		if v := *p; v >= 0 && !math.IsInf(v, 0) { // False for NaN.
			c.CostUSD = &v
		}
	}
	c.Usage.InputTokens, c.Usage.OutputTokens = count(c.Usage.InputTokens), count(c.Usage.OutputTokens)
	c.Usage.MinTokens = max(c.Usage.MinTokens, 0)
	return c
}

// count is a copy of p, or nil if p is nil or negative.
func count(p *int) *int {
	if p == nil || *p < 0 {
		return nil
	}
	v := *p
	return &v
}
