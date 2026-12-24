package llm

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// BillingPlan marks a call served from a subscription plan's included usage:
// it has no per-token charge, so it never counts against a dollar limit.
const BillingPlan = "plan"

// BillingMetered marks, in a journal, a call that is known to have been billed
// per use. A Response leaves its Billing empty for such a call; only a caller
// that chose a metered route writes this.
const BillingMetered = "metered"

// ErrQuota is wrapped by the error of a call that failed because the plan's
// usage limit is reached. It is never retried against the same plan.
var ErrQuota = errors.New("plan usage limit reached")

// ErrRefused is wrapped by the error of a call a plan provider refused on
// policy: not confirmed as plan-billed (an API login, no evidence of a
// subscription) or outside its tool policy. It is terminal: such a call is
// never moved to a fallback, whatever else the same output says (a limit
// error included), and never retried.
var ErrRefused = errors.New("call refused: billing or tool policy")

// ErrMayPass is matched, besides ErrRefused, by a refusal that shows no
// wrongdoing and may not happen again: the login could not be confirmed before
// the call, or the call failed before its output could show how it was billed. It
// changes nothing about fallbacks, which a refusal never reaches.
var ErrMayPass = errors.New("the refusal may pass")

// MayPass marks err, a refusal, as matching ErrMayPass, without changing what it
// says.
func MayPass(err error) error { return mayPass{err} }

type mayPass struct{ error }

func (e mayPass) Is(target error) bool { return target == ErrMayPass }
func (e mayPass) Unwrap() error        { return e.error }

// ErrQuotaUnknown is returned by a QuotaReader that cannot tell how much of
// the plan is used. Unknown is not "available" and not "exhausted".
var ErrQuotaUnknown = errors.New("plan quota unknown")

// QuotaWindow is one usage window of a plan.
type QuotaWindow struct {
	Name          string  `json:"name"` // codex: primary or secondary; claude-code: five_hour, seven_day.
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
	// OverageStatus is the provider's word for whether usage beyond the plan
	// (extra usage) may be billed. Recorded, never compared.
	OverageStatus string `json:"overage_status,omitempty"`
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

// exhausted matches wording that says a usage limit is used up: the CLIs' own
// limit messages, an HTTP 429, "too many requests", or an exceeded or reached
// quota. A diagnostic that merely mentions a quota or a rate limit ("failed to
// read quota", "usage credits required for 1M context") does not match: an
// error that is not exhaustion must not move a call to a paid fallback.
var exhausted = regexp.MustCompile(`(?i)` + strings.Join([]string{
	`hit your [a-z ]*limit`,
	`\b(?:usage|rate|session|weekly|monthly|credit|spend|quota)s? limit (?:has been |was |is )?(?:reached|exceeded|hit)`,
	`\blimit (?:has been |was |is )?(?:reached|exceeded)`,
	`\bquota (?:has been |was |is )?(?:reached|exceeded|exhausted)`,
	`exceeded your (?:current )?(?:usage |plan )?(?:quota|limit)`,
	`insufficient[_ ]quota`,
	`too many requests`,
	`(?:http|status|code|error)\D{0,3}429|\(429\)`,
	`credits ran out`,
	`out of credits`,
}, "|"))

// QuotaMessage reports whether a provider's error text says the plan's usage
// limit is reached. The CLIs print prose, not codes, so this is a heuristic
// over documented and observed phrases, narrowed to exhaustion wording.
func QuotaMessage(text string) bool { return exhausted.MatchString(text) }

// secretPatterns run in order. The scheme rules come first so that the
// assignment rule, which then redacts the whole remaining value, never leaves
// the token of "access_token: Bearer abc" behind.
var secretPatterns = []struct {
	re   *regexp.Regexp
	repl string
}{
	{regexp.MustCompile(`(?i)\b(bearer|basic)\s+[A-Za-z0-9._~+/=-]{4,}`), "${1} [redacted]"},
	{regexp.MustCompile(`(?i)\b([A-Za-z0-9_.-]*(?:key|token|secret|password|passwd|credential)[A-Za-z0-9_.-]*)(["']?\s*[=:]\s*)("[^"]*"|'[^']*'|(?:bearer|basic)\s+[^\s&,;]+|[^\s&,;"']+)`), "${1}${2}[redacted]"},
	{regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{6,}`), "[redacted]"},
	{regexp.MustCompile(`\b(?:ghp|gho|ghu|ghs|ghr|github_pat)_[A-Za-z0-9_]{8,}`), "[redacted]"},
	{regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]*`), "[redacted]"},
}

// Redact removes likely secrets from text that came from a CLI or a provider
// before it is journaled or shown: sk- keys, bearer tokens, JWTs, GitHub
// tokens, and the value of any key=value or key: value whose name contains
// key, token, secret, password or credential. It is a safety net over free
// text, not a guarantee; credentials are kept out of the CLIs' environment in
// the first place.
func Redact(s string) string {
	for _, p := range secretPatterns {
		s = p.re.ReplaceAllString(s, p.repl)
	}
	return s
}
