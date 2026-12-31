package develop

import (
	"context"
	"errors"
	"fmt"
	"regexp"

	"github.com/rustyeddy/agency/accounting"
	"github.com/rustyeddy/agency/internal/llm"
)

// Call is one model call that was made.
type Call struct {
	Role string `json:"role"` // "coder" or "reviewer".
	// Billing is llm.BillingPlan, llm.BillingMetered for a paid call that
	// finished, or anything else for unconfirmed.
	Billing string   `json:"billing"`
	CostUSD *float64 `json:"cost_usd"`
	// Model is the model asked for and Served the one the provider says
	// answered. Either is empty if not known, as for a call that was cut off.
	Model  string `json:"model,omitempty"`
	Served string `json:"served,omitempty"`
}

var modelName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]{0,99}$`)

// recordedName is name if it can be recorded as a model's, or else empty.
func recordedName(name string) string {
	if modelName.MatchString(name) {
		return name
	}
	return ""
}

// accounted is c as the shared accounting has it. A Call records no usage and no
// provider, so those are unknown.
func accounted(c Call) accounting.Call {
	return accounting.Call{Role: c.Role, Billing: accounting.Billing(c.Billing), CostUSD: c.CostUSD,
		Requested: accounting.Route{Model: c.Model}, Served: accounting.Route{Model: c.Served}}
}

// allow fails if another model call may not be made.
func (d *delivery) allow(ctx context.Context) error {
	used := d.tally.Totals()
	switch {
	case ctx.Err() != nil:
		return ctx.Err()
	case used.Calls >= d.opts.MaxCalls:
		return fmt.Errorf("%w: %d model calls were made", errLimit, used.Calls)
	case d.capBlocks():
		return fmt.Errorf("%w: metered calls cost $%.4f of a $%.4f cap", errLimit, used.SpentUSD, d.opts.MaxUSD)
	}
	return nil
}

// capBlocks reports whether the dollar cap is reached and keeps even the plans'
// routes from another call. What paid calls cost does not: a plan call adds
// nothing to it, and it may be what makes the paid work of use. But if a call
// not made as a paid one was not billed to its plan, the next may not be either.
func (d *delivery) capBlocks() bool {
	used := d.tally.Totals()
	return d.opts.MaxUSD > 0 && used.SpentUSD >= d.opts.MaxUSD && used.Unconfirmed
}

// startCall records that a call is about to be made. Until account replaces it,
// it is a call of unknown billing and cost.
func (d *delivery) startCall(step, role string) error {
	c := Call{Role: role}
	d.tally.Start(accounted(c))
	d.report.Calls = append(d.report.Calls, c)
	return d.save(step)
}

// account records what the call that was started did. model and served are as in
// Result. callErr is the call's own error, which matters more than what the call
// cost.
func (d *delivery) account(role, billing string, cost *float64, model, served string, callErr error) error {
	n := len(d.report.Calls)
	d.tally.Finish(n, accounted(Call{Role: role, Billing: billing, CostUSD: cost,
		Model: recordedName(model), Served: recordedName(served)}))
	// As accounted, a cost that cannot be one is unknown.
	done := d.tally.Call(n)
	cost = done.CostUSD
	d.report.Calls[n-1] = Call{Role: role, Billing: billing, CostUSD: cost,
		Model: done.Requested.Model, Served: done.Served.Model}
	if callErr != nil {
		note := ""
		if d.opts.MaxUSD > 0 && billing != llm.BillingPlan && billing != llm.BillingMetered && errors.Is(callErr, llm.ErrQuota) {
			note = " (that the plan was billed is not confirmed, so no paid call follows)"
		}
		return fmt.Errorf("%s: %w%s", role, callErr, note)
	}
	if d.opts.MaxUSD > 0 && billing != llm.BillingPlan && cost == nil {
		return fmt.Errorf("%w: the %s's call is metered and of unknown cost, so the dollar cap cannot be kept", errLimit, role)
	}
	return nil
}
