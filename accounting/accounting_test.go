package accounting_test

import (
	"math"
	"testing"

	"github.com/rustyeddy/agency/accounting"
)

func usd(v float64) *float64 { return &v }
func n(v int) *int           { return &v }

func TestTotalsByBillingAndCost(t *testing.T) {
	for name, tc := range map[string]struct {
		billing accounting.Billing
		cost    *float64
		spent   float64
		unknown bool
		offPlan bool
		unconf  bool
	}{
		"plan with a notional cost": {billing: accounting.Plan, cost: usd(3)},
		"plan without cost":         {billing: accounting.Plan},
		"metered":                   {billing: accounting.Metered, cost: usd(2), spent: 2, offPlan: true},
		"metered known zero":        {billing: accounting.Metered, cost: usd(0), offPlan: true},
		"metered unknown":           {billing: accounting.Metered, unknown: true, offPlan: true},
		"unconfirmed":               {cost: usd(1), spent: 1, offPlan: true, unconf: true},
		"unconfirmed unknown":       {unknown: true, offPlan: true, unconf: true},
		"another word":              {billing: "unknown", unknown: true, offPlan: true, unconf: true},
		"negative":                  {billing: accounting.Metered, cost: usd(-1), unknown: true, offPlan: true},
		"not a number":              {billing: accounting.Metered, cost: usd(math.NaN()), unknown: true, offPlan: true},
		"infinite":                  {billing: accounting.Metered, cost: usd(math.Inf(1)), unknown: true, offPlan: true},
	} {
		t.Run(name, func(t *testing.T) {
			var tally accounting.Tally
			i := tally.Start(accounting.Call{Role: "r"})
			tally.Finish(i, accounting.Call{Role: "r", Billing: tc.billing, CostUSD: tc.cost})
			got := tally.Totals()
			want := accounting.Totals{Calls: 1, SpentUSD: tc.spent, UnknownCost: tc.unknown, OffPlan: tc.offPlan, Unconfirmed: tc.unconf}
			if got != want {
				t.Errorf("totals = %+v, want %+v", got, want)
			}
			if m := got.MeteredUSD(); (m == nil) != tc.unknown || m != nil && *m != tc.spent {
				t.Errorf("MeteredUSD = %v", m)
			}
			if s := tally.RoleSpentUSD("r"); s != tc.spent {
				t.Errorf("role spent %v, want %v", s, tc.spent)
			}
		})
	}
}

func TestPartialAndAbsentUsage(t *testing.T) {
	for name, tc := range map[string]struct {
		u    accounting.Usage
		want int
	}{
		"absent":                {accounting.Usage{}, 0},
		"reported zero":         {accounting.Usage{InputTokens: n(0), OutputTokens: n(0)}, 0},
		"both":                  {accounting.Usage{InputTokens: n(3), OutputTokens: n(4)}, 7},
		"input only":            {accounting.Usage{InputTokens: n(3)}, 3},
		"proven by the caller":  {accounting.Usage{OutputTokens: n(5), MinTokens: 128}, 128},
		"negative is not known": {accounting.Usage{InputTokens: n(-9), OutputTokens: n(5), MinTokens: -1}, 5},
	} {
		var tally accounting.Tally
		i := tally.Start(accounting.Call{Usage: tc.u})
		if got := tally.Totals().Tokens; got != tc.want {
			t.Errorf("%s: tokens = %d, want %d", name, got, tc.want)
		}
		got := tally.Call(i).Usage
		if (got.InputTokens == nil) != (tc.u.InputTokens == nil || *tc.u.InputTokens < 0) ||
			(got.OutputTokens == nil) != (tc.u.OutputTokens == nil) {
			t.Errorf("%s: usage = %+v", name, got)
		}
	}
}

// Calls that overlap add up as they finish, not as they started: the two orders
// differ in the last bit, which can decide a cap.
func TestSpendAddsUpInCompletionOrder(t *testing.T) {
	var tally accounting.Tally
	costs := []float64{0.1, 0.3, 0.2}
	for range costs {
		tally.Start(accounting.Call{Role: "r"})
	}
	for _, i := range []int{0, 2, 1} {
		tally.Finish(i+1, accounting.Call{Role: "r", Billing: accounting.Metered, CostUSD: &costs[i]})
	}
	want := 0.0
	for _, i := range []int{0, 2, 1} {
		want += costs[i]
	}
	if got, role := tally.Totals().SpentUSD, tally.RoleSpentUSD("r"); got != want || role != want {
		t.Errorf("spent %v, role %v, want %v", got, role, want)
	}
}

func TestAStartedCallCountsAndStaysUnknown(t *testing.T) {
	var tally accounting.Tally
	first := tally.Start(accounting.Call{Role: "a"})
	second := tally.Start(accounting.Call{Role: "b"})
	cost := 1.5
	tally.Finish(second, accounting.Call{Role: "b", Billing: accounting.Metered, CostUSD: &cost,
		Requested: accounting.Route{Provider: "p", Model: "m"}, Served: accounting.Route{Model: "s"}})
	cost = 100 // The tally shares no memory with its caller.
	tally.Finish(3, accounting.Call{})
	*tally.Call(second).CostUSD = 7

	got := tally.Totals()
	if first != 1 || second != 2 || got.Calls != 2 || got.SpentUSD != 1.5 || !got.UnknownCost || !got.Unconfirmed {
		t.Fatalf("numbers %d, %d; totals %+v", first, second, got)
	}
	if c := tally.Call(second); c.Requested.Model != "m" || c.Served.Model != "s" || c.Served.Provider != "" {
		t.Errorf("call = %+v", c)
	}
	if c := tally.Call(0); c.Role != "" {
		t.Errorf("call 0 = %+v", c)
	}
}
