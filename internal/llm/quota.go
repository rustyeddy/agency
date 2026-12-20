package llm

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// BillingPlan marks a call served from a subscription plan's included usage:
// it has no per-token charge, so it never counts against a dollar limit.
const BillingPlan = "plan"

// ErrQuota is wrapped by the error of a call that failed because the plan's
// usage limit is reached. It is never retried against the same plan.
var ErrQuota = errors.New("plan usage limit reached")

// ErrQuotaUnknown is returned by a QuotaReader that cannot tell how much of
// the plan is used. Unknown is not "available" and not "exhausted".
var ErrQuotaUnknown = errors.New("plan quota unknown")

// QuotaWindow is one usage window of a plan.
type QuotaWindow struct {
	Name          string  `json:"name"` // primary or secondary.
	UsedPercent   float64 `json:"used_percent"`
	WindowMinutes *int64  `json:"window_minutes,omitempty"`
	ResetsAt      *int64  `json:"resets_at,omitempty"` // Unix seconds.
}

// Quota is a snapshot of a plan's usage, with where it came from.
type Quota struct {
	Source  string        `json:"source"`
	Windows []QuotaWindow `json:"windows,omitempty"`
	// Reached is true when the provider says the limit is reached, whatever
	// the percentages.
	Reached bool `json:"limit_reached,omitempty"`
	// Status and Utilization are a provider's own words and number, in its own
	// unit, when it gives no percentages. They are recorded, never compared.
	Status      string   `json:"status,omitempty"`
	Utilization *float64 `json:"utilization,omitempty"`
}

// Over reports whether the plan is reached, or any window is at or above
// percent, and says why.
func (q Quota) Over(percent float64) (string, bool) {
	if q.Reached {
		return "the plan reports its limit reached", true
	}
	for _, w := range q.Windows {
		if w.UsedPercent >= percent {
			return fmt.Sprintf("%s window at %.0f%% (switch at %.0f%%)", w.Name, w.UsedPercent, percent), true
		}
	}
	return "", false
}

// QuotaReader reads a plan's usage without making a model call.
type QuotaReader interface {
	Quota(context.Context) (Quota, error)
}

// QuotaMessage reports whether a provider's error text says the plan's usage
// limit is reached. The CLIs print prose, not codes, so this is a heuristic
// over documented and observed phrases.
func QuotaMessage(text string) bool {
	t := strings.ToLower(text)
	for _, p := range []string{"usage limit", "hit your session limit", "hit your weekly limit", "hit your opus limit",
		"hit your sonnet limit", "limit reached", "rate limit", "quota", "out of credits", "usage credits"} {
		if strings.Contains(t, p) {
			return true
		}
	}
	return false
}
