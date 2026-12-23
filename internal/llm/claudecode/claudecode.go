// Package claudecode runs a role through the Claude Code CLI (`claude -p`) on
// the operator's Claude subscription. The CLI is limited to read and search
// tools unless the caller also allows file edits (never a shell, the web or
// MCP), and API credentials are never passed on, so it cannot bill the API:
// before every call the CLI itself must report a subscription login, and a
// result is accepted as plan-billed only when every init event reports no API
// key and the rate-limit events say the call did not use extra usage. A
// violation reported by any event stands, whatever later events say. Nothing
// here reads a credential file.
package claudecode

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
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
	// TokenVar is where the CLI reads a token made by `claude setup-token`.
	TokenVar = "CLAUDE_CODE_OAUTH_TOKEN"
	// defaultPermissionMode denies whatever was not allowed, without asking.
	defaultPermissionMode = "dontAsk"
)

// DefaultTools are the built-in tools of an Agent that names none: read and
// search, no shell, no edits, no web.
var DefaultTools = []string{"Read", "Grep", "Glob"}

// Tools is the default tool list under its old name.
//
// Deprecated: use DefaultTools, or set Agent.Tools. Both names share one list,
// but reassigning Tools changes no Agent.
var Tools = DefaultTools

// allowedTools and allowedModes are all an Agent may be configured with.
var (
	allowedTools = []string{"Read", "Grep", "Glob", "Edit", "Write"}
	allowedModes = []string{defaultPermissionMode, "acceptEdits"}
)

// envName is a portable environment variable name.
var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// EnvNames are the only variables the CLI receives, when set. ANTHROPIC_API_KEY,
// ANTHROPIC_AUTH_TOKEN, ANTHROPIC_BASE_URL, the Bedrock/Vertex switches and the
// like are not among them, so the CLI can only use its stored subscription
// login (CLAUDE_CODE_OAUTH_TOKEN is passed only when Agent.TokenEnv asks).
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
// spent, and its result is discarded. A call that timed out or was cancelled
// before reporting the event returns that error instead, still not plan-billed.
var ErrExtraUsage = fmt.Errorf("claude code call was not confirmed to stay within the plan (extra usage): %w", llm.ErrRefused)

// ErrToolPolicy is wrapped by the error of a call whose session offered tools
// outside the configured set. Terminal, like ErrAPIBilling.
var ErrToolPolicy = fmt.Errorf("claude code offered tools outside the configured set: %w", llm.ErrRefused)

// Agent runs one model through `claude -p`.
//
// How an Agent with default settings differs from earlier versions:
//
//   - a timed-out or cancelled call returns that error, wrapped as
//     "claude code: ...", not a billing refusal, and is never plan-billed, even
//     after it reported the plan's limit (which is still remembered);
//   - the cost is reported even without a usage object; a negative or
//     non-numeric total_cost_usd is unknown and no longer hides the event;
//   - the tools are copied by New, and a tool or permission mode outside the
//     allowed ones is refused before the CLI starts;
//   - the tool-policy error says "outside the configured set";
//   - a limit never replaces a remembered one that resets later.
type Agent struct {
	Path  string
	Model string
	Dir   string // Working directory; empty means a fresh temporary directory per call.
	Env   []string

	// Tools are the built-in tools the CLI may use, out of Read, Grep, Glob,
	// Edit and Write; empty means DefaultTools. A call with any other name is
	// refused before the CLI starts.
	Tools []string
	// PermissionMode is "dontAsk" (also when empty) or "acceptEdits".
	PermissionMode string
	// Timeout bounds the model call; zero means the caller's context alone.
	Timeout time.Duration
	// TokenEnv is the name (not the value) of a host variable holding a token
	// made by `claude setup-token`, passed to the CLI as TokenVar. It changes
	// no check: the call is still refused unless the CLI reports the same
	// subscription login as without it. The value is removed from the CLI's
	// output, as printed and as decoded from its JSON, and from the Response and
	// errors of RunIn. An encoding of it that the CLI itself makes (base64, say)
	// is not recognised.
	TokenEnv string
	// Launch, if set, is used by every call that is not given one by
	// WithLaunch.
	Launch LaunchFunc
	// Strict requires exactly one well-formed result event with no duplicate
	// top-level keys (nested ones are not looked at), requires the init event to
	// list its tools, and adds the end of stderr to errors. Without it an init
	// event that lists no tools is accepted.
	Strict bool

	getenv      func(string) string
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

// LaunchFunc turns a CLI invocation into the process to start, for example to
// run it in a container. args and env are what Agent.Path would have received.
// It is used for `auth status` and for the model call alike, so the login
// checked is the one the call uses.
type LaunchFunc func(dir string, args, env []string) (Command, error)

// RunOption adjusts one call of RunIn, leaving the Agent as it is.
type RunOption func(*runConfig)

type runConfig struct{ launch LaunchFunc }

// WithLaunch starts this call's CLI invocations through launch, in place of
// Agent.Launch.
func WithLaunch(launch LaunchFunc) RunOption {
	return func(c *runConfig) { c.launch = launch }
}

// Command is the process a LaunchFunc wants started.
type Command struct {
	Path string
	Args []string
	Env  []string
	// Abort, if set, is called when the process did not end by itself (killed,
	// timed out, cancelled or never started), to stop what it left running.
	Abort func(context.Context) error
}

// New returns an agent for the executable at path.
func New(path, model, dir string, getenv func(string) string) *Agent {
	return &Agent{Path: path, Model: model, Dir: dir, Env: proc.Env(getenv, EnvNames),
		Tools: slices.Clone(DefaultTools), PermissionMode: defaultPermissionMode,
		getenv: getenv, now: time.Now, authTimeout: authTimeout}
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

// policy returns the configured tools and permission mode, or an error if
// either is not one an Agent may have.
func (a *Agent) policy() ([]string, string, error) {
	tools, mode := a.Tools, a.PermissionMode
	if len(tools) == 0 {
		tools = DefaultTools
	}
	if mode == "" {
		mode = defaultPermissionMode
	}
	for _, t := range tools {
		if !slices.Contains(allowedTools, t) {
			return nil, "", fmt.Errorf("claude code: tool %q may not be configured, only %v: %w", t, allowedTools, ErrToolPolicy)
		}
	}
	if !slices.Contains(allowedModes, mode) {
		return nil, "", fmt.Errorf("claude code: permission mode %q may not be configured, only %v: %w", mode, allowedModes, ErrToolPolicy)
	}
	return tools, mode, nil
}

// environ is the CLI's environment, and the token in it if TokenEnv is set.
func (a *Agent) environ() (env []string, token string, err error) {
	env = slices.Clone(a.Env)
	if a.TokenEnv == "" {
		return env, "", nil
	}
	// The name is not echoed: a token given here by mistake must not be printed.
	if !envName.MatchString(a.TokenEnv) {
		return nil, "", errors.New("claude code: TokenEnv is not an environment variable name")
	}
	if a.getenv != nil {
		token = a.getenv(a.TokenEnv)
	}
	if token == "" {
		return nil, "", fmt.Errorf("claude code: the environment variable %s, named by TokenEnv, is empty or not set", a.TokenEnv)
	}
	return append(env, TokenVar+"="+token), token, nil
}

// exec runs the CLI, through launch if set. abortErr is a failure to stop a
// process that did not end by itself; launchErr means nothing was run.
func (a *Agent) exec(ctx context.Context, launch LaunchFunc, spec proc.Spec) (res proc.Result, runErr, abortErr, launchErr error) {
	var abort func(context.Context) error
	spec.Path = a.Path
	if launch != nil {
		c, err := launch(spec.Dir, spec.Args, spec.Env)
		if err != nil {
			return res, nil, nil, fmt.Errorf("claude code: %w", err)
		}
		spec.Path, spec.Args, spec.Env, abort = c.Path, c.Args, c.Env, c.Abort
	}
	res, runErr = proc.Run(ctx, spec)
	if abort != nil && runErr != nil && (res.ExitCode == -1 || res.TimedOut || ctx.Err() != nil) {
		abortErr = abort(ctx)
	}
	return res, runErr, abortErr, nil
}

// scrub removes the token from what the CLI printed.
func scrub(b []byte, token string) []byte {
	if token == "" {
		return b
	}
	return bytes.ReplaceAll(b, []byte(token), []byte("[redacted]"))
}

const redacted = "[redacted]"

func redactToken(s, token string) string {
	if token == "" {
		return s
	}
	return strings.ReplaceAll(s, token, redacted)
}

// redactedError has a token removed from its text. It matches what the original
// matches, but does not unwrap to it, so the token cannot be read back.
type redactedError struct {
	msg string
	err error
}

func (e *redactedError) Error() string        { return e.msg }
func (e *redactedError) Is(target error) bool { return errors.Is(e.err, target) }

// redactCall is the last thing done to what RunIn returns: it removes the token
// from the response's strings and from the error, wherever they came from.
func redactCall(r llm.Response, err error, token string) (llm.Response, error) {
	if token == "" {
		return r, err
	}
	r.Text = redactToken(r.Text, token)
	r.Served.Model = redactToken(r.Served.Model, token)
	r.Served.Provider = redactToken(r.Served.Provider, token)
	r.Served.ID = redactToken(r.Served.ID, token)
	r.Quota = redactQuota(r.Quota, token)
	if err != nil {
		if msg := err.Error(); strings.Contains(msg, token) {
			err = &redactedError{msg: redactToken(msg, token), err: err}
		}
	}
	return r, err
}

func redactQuota(q *llm.Quota, token string) *llm.Quota {
	if q == nil || token == "" {
		return q
	}
	c := *q
	c.Status, c.OverageStatus = redactToken(c.Status, token), redactToken(c.OverageStatus, token)
	c.Windows = slices.Clone(c.Windows)
	for i := range c.Windows {
		c.Windows[i].Name = redactToken(c.Windows[i].Name, token)
	}
	return &c
}

// redact removes the token from the decoded strings, before any of them is
// kept, or cut short so that only part of the token would be left.
func (ev *events) redact(token string) {
	if token == "" {
		return
	}
	for _, s := range []*string{&ev.apiKeySource, &ev.model, &ev.text, &ev.errText} {
		*s = redactToken(*s, token)
	}
	for i := range ev.tools {
		ev.tools[i] = redactToken(ev.tools[i], token)
	}
	ev.quota = redactQuota(ev.quota, token)
}

// withStderr adds the end of stderr to err in Strict mode, if not already there.
func (a *Agent) withStderr(err error, stderr []byte) error {
	msg := excerpt(stderr)
	if !a.Strict || err == nil || msg == "" || strings.Contains(err.Error(), msg) {
		return err
	}
	return fmt.Errorf("%w: stderr: %s", err, msg)
}

// checkAuth asks the CLI, with the same environment and launcher as the call and
// before every call, how it would authenticate: a subscription login, or
// something that bills an API. It makes no model call and reads only three
// fields of the answer.
func (a *Agent) checkAuth(ctx context.Context, launch LaunchFunc, dir string, env []string, token string) error {
	res, rerr, aerr, lerr := a.exec(ctx, launch, proc.Spec{Dir: dir, Env: env, Limit: 1 << 20, Timeout: a.authTimeout,
		Args: []string{"auth", "status", "--json"}})
	if lerr != nil {
		return lerr
	}
	res.Stdout, res.Stderr = scrub(res.Stdout, token), scrub(res.Stderr, token)
	var s struct {
		LoggedIn   bool   `json:"loggedIn"`
		AuthMethod string `json:"authMethod"`
		Provider   string `json:"apiProvider"`
	}
	fail := func(err error) error {
		err = a.withStderr(err, res.Stderr)
		if aerr != nil {
			err = fmt.Errorf("%w; %w", err, aerr)
		}
		return err
	}
	if ctx.Err() != nil {
		return fail(ctx.Err())
	}
	if rerr != nil { // A nonzero exit or a timeout is no confirmation, whatever it printed.
		return fail(fmt.Errorf("claude code: `auth status` failed (%s); cannot confirm the login, refusing to run: %w", llm.Redact(rerr.Error()), ErrAPIBilling))
	}
	if jerr := json.Unmarshal(res.Stdout, &s); jerr != nil {
		return fail(fmt.Errorf("claude code: cannot confirm the login (auth status unreadable); refusing to run: %w", ErrAPIBilling))
	}
	s.AuthMethod, s.Provider = redactToken(s.AuthMethod, token), redactToken(s.Provider, token)
	if !s.LoggedIn || s.AuthMethod != subscriptionAuth || s.Provider != "firstParty" {
		return fail(fmt.Errorf("claude code: not signed in with a Claude subscription (auth method %q, provider %q); refusing to run: %w",
			s.AuthMethod, s.Provider, ErrAPIBilling))
	}
	return nil
}

var errNoTools = errors.New("claude code: agency tools are not available through the Claude Code CLI provider")

// Run sends the instructions and prompt on standard input and returns the
// result, in Dir or else in a temporary directory removed afterwards. Tool
// calls are not supported.
func (a *Agent) Run(ctx context.Context, req llm.Request) (llm.Response, error) {
	if len(req.Tools) > 0 || len(req.History) > 0 {
		return llm.Response{}, errNoTools
	}
	dir, cleanup, err := a.workdir()
	if err != nil {
		return llm.Response{}, err
	}
	defer cleanup()
	return a.RunIn(ctx, dir, req)
}

// RunIn is Run with dir as the CLI's working directory. It never removes dir.
// It is safe to call concurrently, as long as the Agent's fields are not
// changed.
func (a *Agent) RunIn(ctx context.Context, dir string, req llm.Request, opts ...RunOption) (llm.Response, error) {
	if len(req.Tools) > 0 || len(req.History) > 0 {
		return llm.Response{}, errNoTools
	}
	if dir == "" {
		return llm.Response{}, errors.New("claude code: no working directory")
	}
	cfg := runConfig{launch: a.Launch}
	for _, o := range opts {
		o(&cfg)
	}
	allowed, mode, err := a.policy()
	if err != nil {
		return llm.Response{}, err
	}
	env, token, err := a.environ()
	if err != nil {
		return llm.Response{}, err
	}
	out, err := a.call(ctx, cfg.launch, dir, req, allowed, mode, env, token)
	return redactCall(out, err, token)
}

// call is the part of RunIn that runs the CLI. What it returns may still hold
// the token.
func (a *Agent) call(ctx context.Context, launch LaunchFunc, dir string, req llm.Request, allowed []string, mode string, env []string, token string) (llm.Response, error) {
	if err := a.checkAuth(ctx, launch, dir, env, token); err != nil {
		return llm.Response{}, err
	}
	tools := strings.Join(allowed, ",")
	res, runErr, abortErr, lerr := a.exec(ctx, launch, proc.Spec{Dir: dir, Env: env, Limit: outputLimit, Timeout: a.Timeout,
		Stdin: req.Instructions + "\n\n" + req.Prompt,
		Args: []string{"-p", "--output-format", "stream-json", "--verbose", "--model", a.Model,
			"--restricted", "--tools=" + tools, "--allowedTools=" + tools, "--permission-mode", mode,
			"--no-session-persistence", "--disable-slash-commands", "--strict-mcp-config"}})
	if lerr != nil {
		return llm.Response{}, lerr
	}
	res.Stdout, res.Stderr = scrub(res.Stdout, token), scrub(res.Stderr, token)
	out, err := a.judge(ctx, allowed, token, res, runErr)
	err = a.withStderr(err, res.Stderr)
	if err != nil && abortErr != nil {
		err = fmt.Errorf("%w; %w", err, abortErr)
	}
	return out, err
}

// judge decides what a finished model call amounts to.
func (a *Agent) judge(ctx context.Context, allowed []string, token string, res proc.Result, runErr error) (llm.Response, error) {
	ev := parse(res.Stdout)
	ev.redact(token)
	var badResult error
	if a.Strict {
		badResult = checkResult(res.Stdout)
	}
	out := llm.Response{Billing: llm.BillingPlan, Usage: ev.usage, Served: llm.Served{Model: ev.model}, Quota: ev.quota}
	// Exhaustion is recognised on its own, whether or not billing was
	// confirmed: the call is then not a plan call (its billing stays unknown),
	// but the plan is out and the fallback may take over.
	limited := ev.limited || (ev.isError && llm.QuotaMessage(ev.errText))
	// Plan billing needs all three: no API key, only the configured tools, and a
	// rate-limit event that says no extra usage was used.
	confirmed := ev.initSeen && ev.apiKeySource == subscriptionKeySource && ev.overage != nil && !*ev.overage
	// Order matters: an affirmative API-billing or extra-usage indication, or a
	// tool-policy violation, is terminal, never moved to a fallback even when
	// the same output reports a limit or the call was cut short. Then a timeout
	// or cancellation, which is never plan-billed or a quota error (a limit
	// reported first is still remembered) and which explains any missing
	// evidence. Then a limit (billing unknown when it was not confirmed), and
	// then the refusals for missing evidence.
	cut := runErr != nil && (errors.Is(runErr, proc.ErrTimeout) || ctx.Err() != nil)
	switch {
	case ev.initSeen && ev.apiKeySource != subscriptionKeySource:
		out.Billing = ""
		return out, fmt.Errorf("claude code: the session authenticated with apiKeySource %q, not a subscription login: %w",
			llm.Redact(ev.apiKeySource), ErrAPIBilling)
	case ev.initSeen && (!subset(ev.tools, allowed) || a.Strict && ev.noTools):
		out.Billing = ""
		return out, fmt.Errorf("%w: the session offered %v, not only %v", ErrToolPolicy, llm.Redact(strings.Join(ev.tools, ",")), allowed)
	case ev.overage != nil && *ev.overage:
		out.Billing = ""
		return out, fmt.Errorf("claude code: the rate-limit event says the call used extra usage: %w", ErrExtraUsage)
	// An init or rate-limit event that could not be read may have reported a
	// violation, so it is as terminal as one.
	case ev.badInit:
		out.Billing = ""
		return out, fmt.Errorf("claude code: an init message could not be read, so the subscription login is not confirmed: %w", ErrAPIBilling)
	case ev.badRateLimit:
		out.Billing = ""
		return out, fmt.Errorf("claude code: a rate-limit event could not be read, so nothing confirms the call stayed within the plan: %w", ErrExtraUsage)
	case cut:
		if limited {
			a.block(ev) // Later calls are refused until the reset.
		}
		out.Billing = "" // The run did not finish, so nothing confirms its billing.
		return out, fmt.Errorf("claude code: %w", runErr)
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
	case badResult != nil: // Strict only; before what a bad result says.
		if runErr != nil {
			return out, fmt.Errorf("claude code: %w: %w", badResult, runErr)
		}
		return out, fmt.Errorf("claude code: %w", badResult)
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

// block remembers a reported limit so the next call can skip the plan. A call
// that finishes later never shortens or clears it: only a later reset replaces
// it, and nothing but the passing of that time ends it.
func (a *Agent) block(ev events) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if ev.quota != nil && ev.resetsAt > 0 && time.Unix(ev.resetsAt, 0).After(a.blockedUntil) {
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

// excerpt is the end of b, redacted.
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
	// badInit and badRateLimit say such an event was seen but not decoded.
	badInit, badRateLimit bool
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
			Type         string   `json:"type"`
			Subtype      string   `json:"subtype"`
			APIKeySource string   `json:"apiKeySource"`
			Model        string   `json:"model"`
			Tools        []string `json:"tools"`
			IsError      bool     `json:"is_error"`
			Result       string   `json:"result"`
			Errors       []string `json:"errors"`
			// Raw, so that a bad value makes only the cost unknown.
			TotalCost json.RawMessage `json:"total_cost_usd"`
			Info      *rateLimitInfo  `json:"rate_limit_info"`
			Usage     *struct {
				// Pointers: an absent count is unknown, never 0.
				Input      *int `json:"input_tokens"`
				Output     *int `json:"output_tokens"`
				CacheRead  *int `json:"cache_read_input_tokens"`
				CacheWrite *int `json:"cache_creation_input_tokens"`
			} `json:"usage"`
		}
		if json.Unmarshal(sc.Bytes(), &e) != nil {
			ev.undecoded(sc.Bytes())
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
	return ev
}

// undecoded notes an event line that did not decode but whose type shows it is
// one the billing checks depend on. Any other such line is ignored.
func (ev *events) undecoded(line []byte) {
	var e struct {
		Type    string `json:"type"`
		Subtype string `json:"subtype"`
	}
	if json.Unmarshal(line, &e) != nil {
		return
	}
	switch {
	case e.Type == "system" && e.Subtype == "init":
		ev.badInit = true
	case e.Type == "rate_limit_event":
		ev.badRateLimit = true
	}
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

// checkResult is the Strict check: exactly one result event, well formed, with
// subtype, is_error and no key twice. A line that is not a JSON object is
// skipped unless it holds both "type" and "result", as a damaged result event
// would.
func checkResult(out []byte) (err error) {
	count := 0
	for line := range bytes.SplitSeq(out, []byte("\n")) {
		// A map, because struct decoding would match keys ignoring case.
		var m map[string]json.RawMessage
		if json.Unmarshal(line, &m) != nil {
			if bytes.Contains(line, []byte(`"type"`)) && bytes.Contains(line, []byte(`"result"`)) {
				err = errors.New("malformed result event")
			}
			continue
		}
		var typ string
		if json.Unmarshal(m["type"], &typ) != nil || typ != "result" {
			continue
		}
		count++
		if key := duplicateKey(line); key != "" {
			err = fmt.Errorf("malformed result event: duplicate key %q", key)
		}
		var subtype, result string
		var isError *bool
		var errs []string
		field := func(name string, to any) {
			if raw, ok := m[name]; ok && json.Unmarshal(raw, to) != nil {
				err = fmt.Errorf("malformed result event: bad %s", name)
			}
		}
		field("subtype", &subtype)
		field("is_error", &isError)
		field("result", &result)
		field("errors", &errs)
		switch {
		case err != nil:
		case subtype == "":
			err = errors.New("the result event has no subtype")
		case isError == nil:
			err = errors.New("the result event has no is_error")
		}
	}
	switch {
	case count > 1:
		return fmt.Errorf("the run had %d result events, want exactly one", count)
	case count == 0 && err == nil:
		return errors.New("the run ended without a result event")
	}
	return err
}

// duplicateKey returns a top-level key that the valid JSON object in line has
// twice, or "". Case is ignored, as decoding into a struct ignores it.
func duplicateKey(line []byte) string {
	dec := json.NewDecoder(bytes.NewReader(line))
	if _, err := dec.Token(); err != nil { // The opening brace.
		return ""
	}
	seen := map[string]bool{}
	for dec.More() {
		t, err := dec.Token()
		key, ok := t.(string)
		if err != nil || !ok {
			return ""
		}
		if seen[strings.ToLower(key)] {
			return key
		}
		seen[strings.ToLower(key)] = true
		var value json.RawMessage
		if dec.Decode(&value) != nil {
			return ""
		}
	}
	return ""
}

func deref(p *int) int {
	if p == nil {
		return 0
	}
	return *p
}
