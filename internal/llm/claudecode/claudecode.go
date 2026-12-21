// Package claudecode runs a role through the Claude Code CLI (`claude -p`) on
// the operator's Claude subscription. The CLI is limited to read and search
// tools, and API credentials are never passed on, so it cannot bill the API:
// before every call the CLI itself must report a subscription login, and a
// result is accepted as plan-billed only when the session used no API key and
// its rate-limit event says the call did not use extra usage. Nothing here
// reads a credential file.
package claudecode

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rustyeddy/agency/internal/llm"
	"github.com/rustyeddy/agency/internal/proc"
)

const (
	outputLimit = 8 << 20
	errExcerpt  = 400
	authTimeout = 20 * time.Second
	// subscriptionAuth is the `claude auth status` authMethod of a claude.ai
	// subscription login.
	subscriptionAuth = "claude.ai"
)

// Tools are the only built-in tools the CLI may use: read and search, no
// shell, no edits, no web.
var Tools = []string{"Read", "Grep", "Glob"}

// EnvNames are the only variables the CLI receives, when set. ANTHROPIC_API_KEY,
// ANTHROPIC_AUTH_TOKEN, ANTHROPIC_BASE_URL, the Bedrock/Vertex switches and the
// like are not among them, so the CLI can only use its stored subscription
// login (CLAUDE_CODE_OAUTH_TOKEN is not passed either).
var EnvNames = []string{"PATH", "HOME", "USER", "LOGNAME", "LANG", "LC_ALL", "TMPDIR", "CLAUDE_CONFIG_DIR",
	"XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME", "XDG_CACHE_HOME",
	"SSL_CERT_FILE", "SSL_CERT_DIR", "HTTPS_PROXY", "HTTP_PROXY", "NO_PROXY", "https_proxy", "http_proxy", "no_proxy"}

// subscriptionKeySource is the only init `apiKeySource` accepted: "none", no
// API key at all, so the session runs on the stored login that `auth status`
// confirmed as claude.ai. Observed on a real call with a Pro subscription
// (Claude Code 2.1.353, 2026-12-20); a subscription does not report "oauth".
// Every other value (an API key such as ANTHROPIC_API_KEY, a helper, "oauth",
// empty or unknown) is refused, as is a run with no init message.
const subscriptionKeySource = "none"

// ErrAPIBilling is wrapped by the error of a call refused because it would be
// billed to an API account, not the plan. It is never retried or switched.
var ErrAPIBilling = fmt.Errorf("claude code would bill the API, not the subscription plan: %w", llm.ErrRefused)

// ErrExtraUsage is wrapped by the error of a call whose rate-limit event says
// it used extra usage (billed beyond the plan), or that reported no such event,
// so nothing confirms it stayed within the plan. Terminal, like ErrAPIBilling.
// The call has already run when this is known: any extra usage it used is
// spent, and its result is discarded.
var ErrExtraUsage = fmt.Errorf("claude code call was not confirmed to stay within the plan (extra usage): %w", llm.ErrRefused)

// ErrToolPolicy is wrapped by the error of a call whose session offered tools
// outside the read-only set. Terminal, like ErrAPIBilling.
var ErrToolPolicy = fmt.Errorf("claude code offered tools outside the read-only set: %w", llm.ErrRefused)

// Agent runs one model through `claude -p`.
type Agent struct {
	Path  string
	Model string
	Dir   string // Working directory; empty means a fresh temporary directory per call.
	Env   []string

	now         func() time.Time
	authTimeout time.Duration

	mu           sync.Mutex
	blockedUntil time.Time // The plan reported its limit reached until then.
	blockedQuota *llm.Quota
	lastQuota    *llm.Quota // Windows reported by the last plan call.
}

var (
	_ llm.Agent       = (*Agent)(nil)
	_ llm.QuotaReader = (*Agent)(nil)
)

// New returns an agent for the executable at path.
func New(path, model, dir string, getenv func(string) string) *Agent {
	return &Agent{Path: path, Model: model, Dir: dir, Env: proc.Env(getenv, EnvNames), now: time.Now, authTimeout: authTimeout}
}

func (a *Agent) workdir() (string, func(), error) {
	if a.Dir != "" {
		return a.Dir, func() {}, nil
	}
	d, err := os.MkdirTemp("", "agency-claude-")
	if err != nil {
		return "", nil, err
	}
	return d, func() { _ = os.RemoveAll(d) }, nil
}

// Quota has no supported way to read the plan's usage before a call. Each call
// reports its windows in a rate-limit event, so it returns a limit seen on an
// earlier call while its reset time is in the future, else the windows of the
// last plan call that have not reset yet, else unknown. The first call of a
// process therefore always proceeds on the plan.
func (a *Agent) Quota(context.Context) (llm.Quota, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.now()
	if a.blockedQuota != nil && now.Before(a.blockedUntil) {
		return *a.blockedQuota, nil
	}
	if a.lastQuota != nil {
		q := *a.lastQuota
		q.Windows = nil
		for _, w := range a.lastQuota.Windows {
			if w.ResetsAt != nil && now.Unix() < *w.ResetsAt {
				q.Windows = append(q.Windows, w)
			}
		}
		if len(q.Windows) > 0 {
			return q, nil
		}
	}
	return llm.Quota{}, fmt.Errorf("%w: Claude Code reports usage only after a call, and no earlier call's windows are current", llm.ErrQuotaUnknown)
}

// checkAuth asks the CLI, with the minimal environment and before every call,
// how it would authenticate: a subscription login, or something that bills an API. It makes
// no model call and reads only three fields of the answer.
func (a *Agent) checkAuth(ctx context.Context, dir string) error {
	res, rerr := proc.Run(ctx, proc.Spec{Path: a.Path, Dir: dir, Env: a.Env, Limit: 1 << 20, Timeout: a.authTimeout,
		Args: []string{"auth", "status", "--json"}})
	var s struct {
		LoggedIn   bool   `json:"loggedIn"`
		AuthMethod string `json:"authMethod"`
		Provider   string `json:"apiProvider"`
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if rerr != nil { // A nonzero exit or a timeout is no confirmation, whatever it printed.
		return fmt.Errorf("claude code: `auth status` failed (%s); cannot confirm the login, refusing to run: %w", llm.Redact(rerr.Error()), ErrAPIBilling)
	}
	if jerr := json.Unmarshal(res.Stdout, &s); jerr != nil {
		return fmt.Errorf("claude code: cannot confirm the login (auth status unreadable); refusing to run: %w", ErrAPIBilling)
	}
	if !s.LoggedIn || s.AuthMethod != subscriptionAuth || s.Provider != "firstParty" {
		return fmt.Errorf("claude code: not signed in with a Claude subscription (auth method %q, provider %q); refusing to run: %w",
			s.AuthMethod, s.Provider, ErrAPIBilling)
	}
	return nil
}

// Run sends the instructions and prompt on standard input and returns the
// result. Tool calls are not supported.
func (a *Agent) Run(ctx context.Context, req llm.Request) (llm.Response, error) {
	if len(req.Tools) > 0 || len(req.History) > 0 {
		return llm.Response{}, errors.New("claude code: agency tools are not available through the Claude Code CLI provider")
	}
	dir, cleanup, err := a.workdir()
	if err != nil {
		return llm.Response{}, err
	}
	defer cleanup()
	if err := a.checkAuth(ctx, dir); err != nil {
		return llm.Response{}, err
	}
	tools := strings.Join(Tools, ",")
	res, runErr := proc.Run(ctx, proc.Spec{Path: a.Path, Dir: dir, Env: a.Env, Limit: outputLimit,
		Stdin: req.Instructions + "\n\n" + req.Prompt,
		Args: []string{"-p", "--output-format", "stream-json", "--verbose", "--model", a.Model,
			"--restricted", "--tools=" + tools, "--allowedTools=" + tools, "--permission-mode", "dontAsk",
			"--no-session-persistence", "--disable-slash-commands", "--strict-mcp-config"}})
	ev := parse(res.Stdout)
	out := llm.Response{Billing: llm.BillingPlan, Usage: ev.usage, Served: llm.Served{Model: ev.model}, Quota: ev.quota}
	// Exhaustion is recognised on its own, whether or not billing was
	// confirmed: the call is then not a plan call (its billing stays unknown),
	// but the plan is out and the fallback may take over.
	limited := ev.limited || (ev.isError && llm.QuotaMessage(ev.errText))
	// Plan billing needs all three: no API key, the read-only tools, and a
	// rate-limit event that says no extra usage was used.
	confirmed := ev.initSeen && ev.apiKeySource == subscriptionKeySource && ev.overage != nil && !*ev.overage
	// Order matters: an affirmative API-billing or extra-usage indication, or a
	// tool-policy violation, is terminal, never moved to a fallback even when
	// the same output reports a limit. Only then a limit (billing unknown when
	// it was not confirmed).
	switch {
	case ev.initSeen && ev.apiKeySource != subscriptionKeySource:
		out.Billing = ""
		return out, fmt.Errorf("claude code: the session authenticated with apiKeySource %q, not a subscription login: %w",
			llm.Redact(ev.apiKeySource), ErrAPIBilling)
	case ev.initSeen && !subset(ev.tools, Tools):
		out.Billing = ""
		return out, fmt.Errorf("%w: the session offered %v, not only %v", ErrToolPolicy, llm.Redact(strings.Join(ev.tools, ",")), Tools)
	case ev.overage != nil && *ev.overage:
		out.Billing = ""
		return out, fmt.Errorf("claude code: the rate-limit event says the call used extra usage: %w", ErrExtraUsage)
	case limited:
		a.block(ev)
		if !confirmed {
			out.Billing = "" // Billing was never confirmed.
		}
		return out, fmt.Errorf("claude code: %w: %s", llm.ErrQuota, trim(ev.errText))
	case !ev.initSeen:
		out.Billing = ""
		return out, fmt.Errorf("claude code: no init message, so no confirmation of a subscription login: %w", ErrAPIBilling)
	case ev.overage == nil:
		out.Billing = ""
		return out, fmt.Errorf("claude code: no rate-limit event with isUsingOverage, so nothing confirms the call stayed within the plan: %w", ErrExtraUsage)
	case runErr != nil && (errors.Is(runErr, proc.ErrTimeout) || ctx.Err() != nil):
		return out, runErr
	case ev.isError:
		return out, classify(ev.errText)
	case runErr != nil:
		return out, classify(excerpt(res.Stderr) + " " + runErr.Error())
	case !ev.resultSeen:
		return out, errors.New("claude code: the run ended without a result")
	case ev.text == "":
		return out, errors.New("claude code: response has no text")
	}
	a.remember(ev.quota)
	out.Text = ev.text
	return out, nil
}

// remember keeps the windows of a plan call for the next call's quota check.
func (a *Agent) remember(q *llm.Quota) {
	if q == nil || len(q.Windows) == 0 {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.lastQuota = q
}

// block remembers a reported limit so the next call can skip the plan.
func (a *Agent) block(ev events) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if ev.quota != nil && ev.resetsAt > 0 {
		a.blockedUntil, a.blockedQuota = time.Unix(ev.resetsAt, 0), ev.quota
	}
}

func classify(msg string) error {
	msg = trim(msg)
	if llm.QuotaMessage(msg) {
		return fmt.Errorf("claude code: %w: %s", llm.ErrQuota, msg)
	}
	return fmt.Errorf("claude code: %s", msg)
}

func trim(s string) string {
	s = strings.TrimSpace(llm.Redact(s))
	if len(s) > errExcerpt {
		s = s[:errExcerpt]
	}
	return s
}

func excerpt(b []byte) string {
	s := strings.TrimSpace(llm.Redact(string(b)))
	if len(s) > errExcerpt {
		s = s[len(s)-errExcerpt:]
	}
	return s
}

func subset(got, want []string) bool {
	for _, g := range got {
		if !slices.Contains(want, g) {
			return false
		}
	}
	return true
}

type events struct {
	initSeen     bool
	apiKeySource string
	model        string
	tools        []string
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

// windowOrder fixes the order of the known windows; others follow by name.
var windowOrder = []string{"five_hour", "seven_day"}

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
func parse(out []byte) events {
	var ev events
	sc := bufio.NewScanner(bytes.NewReader(out))
	sc.Buffer(make([]byte, 0, 64<<10), outputLimit)
	for sc.Scan() {
		var e struct {
			Type         string         `json:"type"`
			Subtype      string         `json:"subtype"`
			APIKeySource string         `json:"apiKeySource"`
			Model        string         `json:"model"`
			Tools        []string       `json:"tools"`
			IsError      bool           `json:"is_error"`
			Result       string         `json:"result"`
			Errors       []string       `json:"errors"`
			TotalCost    *float64       `json:"total_cost_usd"`
			Info         *rateLimitInfo `json:"rate_limit_info"`
			Usage        *struct {
				// Pointers: an absent count is unknown, never 0.
				Input      *int `json:"input_tokens"`
				Output     *int `json:"output_tokens"`
				CacheRead  *int `json:"cache_read_input_tokens"`
				CacheWrite *int `json:"cache_creation_input_tokens"`
			} `json:"usage"`
		}
		if json.Unmarshal(sc.Bytes(), &e) != nil {
			continue
		}
		switch {
		case e.Type == "system" && e.Subtype == "init":
			ev.initSeen, ev.apiKeySource, ev.model, ev.tools = true, e.APIKeySource, e.Model, e.Tools
		case e.Type == "rate_limit_event" && e.Info != nil:
			if o := e.Info.IsUsingOverage; o != nil {
				// Any event that says extra usage was used decides it.
				used := *o || (ev.overage != nil && *ev.overage)
				ev.overage = &used
			}
			q, reset := e.Info.quota()
			if q.Reached {
				// A rejected window and its reset time are kept: a later,
				// allowed event (another window) must not overwrite them.
				ev.limited, ev.resetsAt = true, reset
				ev.quota = q
			} else if !ev.limited {
				ev.quota = q
			}
		case e.Type == "result":
			ev.resultSeen, ev.isError = true, e.IsError || e.Subtype != "success"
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
					CacheReadTokens: u.CacheRead, CacheWriteTokens: u.CacheWrite, NotionalCost: e.TotalCost}
				// A negative input_tokens stays as is, invalid, rather than
				// being masked by the cache counts added to it.
				if ev.usage.InputTokens = u.Input; u.Input != nil && *u.Input >= 0 {
					ev.usage.InputTokens = llm.Count(*u.Input + max(deref(u.CacheRead), 0) + max(deref(u.CacheWrite), 0))
				}
			}
		}
	}
	return ev
}

func deref(p *int) int {
	if p == nil {
		return 0
	}
	return *p
}
