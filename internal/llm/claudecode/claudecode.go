// Package claudecode runs a role through the Claude Code CLI (`claude -p`) on
// the operator's Claude subscription. The CLI is limited to read and search
// tools unless the caller also allows file edits (never a shell, the web or
// MCP), and API credentials are never passed on: an Agent whose environment
// holds any variable not named in EnvNames is refused before the CLI starts.
//
// The login is checked first, before every call: `auth status` must report a
// logged-in, first-party login with the auth method of the mode, "claude.ai" for
// the stored login or "oauth_token" for a setup token (see Agent.TokenEnv).
//
// Then the run's own output decides billing, so a call that cannot be confirmed
// is refused only afterwards, which may be after it has been charged. A result
// is accepted as plan-billed only when the init events report no API key, the
// rate-limit events say the call did not use extra usage and, with a setup
// token, a rate-limit event reports a plan usage window. A violation reported by
// any event stands, whatever later events say. Nor is it accepted unless the
// whole of the CLI's output could be verified (see Agent).
// Nothing here reads a credential file.
//
// An Agent with OpenRouter set is another, explicit mode: the CLI is billed per
// use by OpenRouter, and none of the above about the login and the plan applies
// to it (see OpenRouter).
package claudecode

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rustyeddy/agency/internal/llm"
	"github.com/rustyeddy/agency/internal/proc"
	"github.com/rustyeddy/agency/internal/strictjson"
)

const (
	outputLimit = 8 << 20
	errExcerpt  = 400
	authTimeout = 20 * time.Second
	// subscriptionAuth is the `claude auth status` authMethod of a stored
	// claude.ai subscription login, and tokenAuth the one reported for a
	// `claude setup-token` token (observed with Claude Code 2.1.357). Each is
	// accepted only in its own mode.
	//
	// "oauth_token" does not prove a subscription. Anthropic's documentation
	// (https://code.claude.com/docs/en/authentication) says a setup token uses
	// the subscription and requires a paid plan, but also describes signing in to
	// a pay-per-use Console account with an OAuth token and no API key, so such a
	// token put in the variable by mistake also reports "oauth_token" and
	// apiKeySource "none". Token mode therefore also requires a plan usage window
	// in the run (see planWindows). That rests on an assumption: these windows are
	// plan limits as observed, and no documentation was found that says a Console
	// OAuth login never reports them. The check is also made after the call, so it
	// refuses the result but cannot undo a charge.
	subscriptionAuth = "claude.ai"
	tokenAuth        = "oauth_token"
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

// EnvNames are the only variables Agent.Env may hold, and New copies those that
// are set. ANTHROPIC_API_KEY, ANTHROPIC_AUTH_TOKEN, ANTHROPIC_BASE_URL, the
// Bedrock/Vertex switches and the like are not among them, so the CLI can only
// use its stored subscription login (CLAUDE_CODE_OAUTH_TOKEN is added only when Agent.TokenEnv asks).
var EnvNames = []string{"PATH", "HOME", "USER", "LOGNAME", "LANG", "LC_ALL", "TMPDIR", "CLAUDE_CONFIG_DIR",
	"XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME", "XDG_CACHE_HOME",
	"SSL_CERT_FILE", "SSL_CERT_DIR", "HTTPS_PROXY", "HTTP_PROXY", "NO_PROXY", "https_proxy", "http_proxy", "no_proxy"}

// subscriptionKeySource is the only init `apiKeySource` accepted: "none", no
// API key at all, so the session runs on the login that `auth status` confirmed
// (the stored one, or the token of Agent.TokenEnv). Observed on a real call
// with a Pro subscription (Claude Code 2.1.353, 2026-12-20); a subscription
// does not report "oauth". Every other value (an API key such as
// ANTHROPIC_API_KEY, a helper, "oauth", empty or unknown) is refused, as is a
// run with no init message.
const subscriptionKeySource = "none"

// ErrAPIBilling is wrapped by the error of a call refused because it would be
// billed to an API account, or because the login or the billing could not be
// confirmed as the plan's. It is never retried or switched.
var ErrAPIBilling = fmt.Errorf("claude code: billing to the subscription plan is not confirmed: %w", llm.ErrRefused)

// ErrExtraUsage is wrapped by the error of a call whose rate-limit event says
// it used extra usage (billed beyond the plan), or that reported no such event,
// so nothing confirms it stayed within the plan. Terminal, like ErrAPIBilling.
// The call has already run when this is known: any extra usage it used is
// spent, and its result is discarded. A call that was interrupted (see Agent)
// before reporting the event returns that error instead, still not plan-billed.
var ErrExtraUsage = fmt.Errorf("claude code call was not confirmed to stay within the plan (extra usage): %w", llm.ErrRefused)

// ErrToolPolicy is wrapped by the error of a call whose session offered tools
// outside the configured set. Terminal, like ErrAPIBilling.
var ErrToolPolicy = fmt.Errorf("claude code offered tools outside the configured set: %w", llm.ErrRefused)

// OpenRouter is the paid mode of an Agent: the CLI talks to OpenRouter with the
// operator's key and is billed per use. It is never inferred from anything: only
// an Agent whose OpenRouter field is set is in it, and only that mode gives the
// CLI the variables of OpenRouterEnvNames.
//
// The login is not checked. The init event reports apiKeySource "none" here as
// for a plan login, and no rate-limit event is reported, so nothing in the
// output says who pays: the mode does. A call in it is never llm.BillingPlan and
// never llm.ErrQuota. The other checks stand (the whole output, the tools, one
// well-formed result), and a failure of them is an error wrapping llm.ErrRefused.
//
// Every call needs WithMaxBudget, which becomes --max-budget-usd. The CLI checks
// that only after each request, so a call can cost more than it by one request.
//
// The charge is the CLI's total_cost_usd, returned as Usage.ReportedCost in
// llm.CostUnitCredits (seen to equal OpenRouter's charge with Claude Code
// 2.1.358). It is returned only if the result's modelUsage names the asked model
// alone, with a context window of at most maxPaidContext; else it is unknown.
type OpenRouter struct {
	// KeyEnv is the name (not the value) of a host variable holding an
	// OpenRouter key. The key is removed from what leaves the adapter, as a
	// TokenEnv token is.
	KeyEnv string
}

// The variables of the paid mode.
const (
	// AuthTokenVar is where the CLI reads the OpenRouter key.
	AuthTokenVar = "ANTHROPIC_AUTH_TOKEN"
	// MaxOutputTokens is the most one request of a paid call may answer with.
	MaxOutputTokens = 8000
	// MaxContextTokens is the context window a paid call runs with.
	MaxContextTokens = 200000
	openRouterURL    = "https://openrouter.ai/api"
)

// OpenRouterEnvNames are the variables only the paid mode sets.
var OpenRouterEnvNames = []string{"ANTHROPIC_BASE_URL", AuthTokenVar, "ANTHROPIC_API_KEY",
	"CLAUDE_CODE_MAX_OUTPUT_TOKENS", "CLAUDE_CODE_DISABLE_1M_CONTEXT", "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC",
	"ANTHROPIC_DEFAULT_HAIKU_MODEL"}

// ErrBudget is wrapped by the error of a paid call that the CLI ended because it
// reached --max-budget-usd.
var ErrBudget = errors.New("claude code: the call reached its --max-budget-usd")

// ErrPaidUnverified is wrapped by the error of a paid call whose output cannot
// be verified, or that did not run on the key given.
var ErrPaidUnverified = fmt.Errorf("claude code: the paid call cannot be verified: %w", llm.ErrRefused)

// Agent runs one model through `claude -p`.
//
// Billing is confirmed only from output that could be verified as a whole, in
// every mode: each non-empty line of the model call's standard output is one JSON
// object with no key twice at any depth, the output was read to its end and was
// not truncated, and each init, rate-limit and result event decodes. Otherwise
// the call is refused with an error wrapping ErrAPIBilling ("stream could not be
// fully verified"), with Billing unknown, even if it reports the plan's limit
// (which is still remembered).
//
// How an Agent with default settings differs from earlier versions:
//
//   - output that cannot be verified as above refuses the call. Earlier versions
//     ignored a line they could not read, including one that had nothing to do
//     with billing, and accepted a key given twice. A timed-out or cancelled
//     call that leaves part of a line is refused this way too, and its error
//     still matches the timeout or cancellation;
//   - an interrupted call (timed out, cancelled, killed, exiting with 125 or
//     more, or leaving a process running) returns that error, wrapped as "claude code: ...", not a billing
//     refusal, and is never plan-billed, even after it reported the plan's limit
//     (which is still remembered);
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
	// Env is the CLI's environment. New fills it from the allowlist EnvNames. A
	// caller may set it itself, but a call is refused with an error wrapping
	// ErrAPIBilling, before the CLI starts, if it holds a variable not named in
	// EnvNames; a token therefore goes through TokenEnv only.
	Env []string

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
	// the login check: `auth status` must report the auth method "oauth_token",
	// not "claude.ai". It adds one check of the run: a rate-limit event must
	// report a plan usage window, or the call is refused with ErrAPIBilling. A
	// reported limit is llm.ErrQuota with or without one, but without one its
	// billing stays unknown. The check is made after the call, and rests on an
	// assumption (see tokenAuth in the source).
	//
	// The CLI's output is judged as printed; the value, also as JSON escapes it,
	// is then removed from the Response, the errors of RunIn and the quota kept.
	// Errors then carry no text of the CLI's stderr, of a launch or start failure
	// or of a failed abort, only a fixed description. An error keeps only its
	// text and which of this package's and the standard sentinels it matches; it
	// does not unwrap. An encoding of the value that the CLI itself makes
	// (base64, say) is not recognised.
	TokenEnv string
	// OpenRouter, if set, makes every call a paid one; see OpenRouter. TokenEnv
	// must then be empty.
	OpenRouter *OpenRouter
	// Launch, if set, is used by every call that is not given one by
	// WithLaunch.
	Launch LaunchFunc
	// Strict requires exactly one well-formed result event, with a string result
	// if it succeeded, requires the init event to list its tools, and adds the end
	// of stderr to errors. A malformed result stream is refused even when it
	// reports the plan's limit. Without it an init event that lists no tools is
	// accepted. Even in Strict mode a missing result event is accepted when a
	// usage limit is reported (the call fails with llm.ErrQuota), and a success
	// result's "errors" field is checked for type only, not for contradicting
	// success.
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

type runConfig struct {
	launch LaunchFunc
	budget float64
}

// WithMaxBudget gives a paid call its --max-budget-usd. Only an Agent with
// OpenRouter set takes it, and it needs one.
func WithMaxBudget(usd float64) RunOption {
	return func(c *runConfig) { c.budget = usd }
}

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
	// timed out, cancelled, never started, or exiting with 125 or more) or left a
	// process holding its output open, to stop what it left running. There may be
	// nothing left to stop, which Abort should not report as an error.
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
	for _, v := range env {
		// Neither the value nor a malformed entry is echoed.
		name, _, ok := strings.Cut(v, "=")
		if !ok {
			return nil, "", fmt.Errorf("claude code: Env holds an entry that is not NAME=value: %w", ErrAPIBilling)
		}
		if !slices.Contains(EnvNames, name) {
			return nil, "", fmt.Errorf("claude code: Env holds a variable that is not in EnvNames: %w", ErrAPIBilling)
		}
	}
	if a.OpenRouter != nil {
		return a.paidEnviron(env)
	}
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
		return nil, "", errUnsetToken
	}
	return append(env, TokenVar+"="+token), token, nil
}

// paidEnviron adds the paid mode's variables to env; token is the key.
func (a *Agent) paidEnviron(env []string) ([]string, string, error) {
	if a.TokenEnv != "" {
		return nil, "", errors.New("claude code: an agent cannot use both a setup token and OpenRouter")
	}
	var key string
	// The name is not echoed: a key given here by mistake must not be printed.
	if name := a.OpenRouter.KeyEnv; envName.MatchString(name) && a.getenv != nil {
		key = a.getenv(name)
	}
	if key == "" {
		return nil, "", errors.New("claude code: the variable named for the OpenRouter key is empty or not set")
	}
	return append(env, "ANTHROPIC_BASE_URL="+openRouterURL, AuthTokenVar+"="+key, "ANTHROPIC_API_KEY=",
		"CLAUDE_CODE_MAX_OUTPUT_TOKENS="+strconv.Itoa(MaxOutputTokens), "CLAUDE_CODE_DISABLE_1M_CONTEXT=1",
		"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1", "ANTHROPIC_DEFAULT_HAIKU_MODEL="+a.Model), key, nil
}

// exec runs the CLI, through launch if set. abortErr is a failure to stop a
// process that did not end by itself; launchErr means nothing was run.
func (a *Agent) exec(ctx context.Context, launch LaunchFunc, spec proc.Spec, sec secret) (res proc.Result, runErr, abortErr, launchErr error) {
	var abort func(context.Context) error
	spec.Path = a.Path
	if launch != nil {
		c, err := launch(spec.Dir, spec.Args, spec.Env)
		if err != nil {
			return res, nil, nil, sec.withhold("claude code: preparing the CLI command failed (details withheld in token mode)",
				fmt.Errorf("claude code: %w", err))
		}
		spec.Path, spec.Args, spec.Env, abort = c.Path, c.Args, c.Env, c.Abort
	}
	res, runErr = proc.Run(ctx, spec)
	if abort != nil && interrupted(ctx, res, runErr) {
		abortErr = sec.withhold("stopping the interrupted CLI failed (details withheld in token mode)", abort(ctx))
	}
	var startErr *fs.PathError // Its text is the launcher's, path included.
	if errors.As(runErr, &startErr) {
		runErr = sec.withhold("the CLI could not be started (details withheld in token mode)", runErr)
	}
	return res, runErr, abortErr, nil
}

// interrupted reports whether a run that failed did not end by itself: it timed
// out, was cancelled, was killed by a signal or never started (exit code -1),
// exited with 125 or more, or left a process running. Both the abort and the
// billing decision use it.
//
// 125 and up counts because a process killed inside a container is not killed as
// seen from here: podman exits 128 plus the signal number (137 for SIGKILL, the
// out-of-memory killer's too, 143 for SIGTERM), 255 at its own --timeout, and
// 125 to 127 for its own or the runtime's failures. Shells and other wrappers
// use the same numbers, so this holds with or without a launcher.
func interrupted(ctx context.Context, res proc.Result, runErr error) bool {
	return runErr != nil && (res.TimedOut || errors.Is(runErr, proc.ErrTimeout) || ctx.Err() != nil ||
		res.ExitCode == -1 || res.ExitCode >= 125 || leftRunning(runErr))
}

// leftRunning reports whether proc.Run ended because a process was left holding
// the output open. proc has no sentinel for that, so its text is looked for.
func leftRunning(err error) bool {
	return errors.Is(err, exec.ErrWaitDelay) || strings.Contains(err.Error(), "left a process")
}

// redacted is ev with the token removed from its decoded strings, for what is
// returned or kept. Redact before cutting a string short, or part of the token
// could be left. Nothing is decided from the result.
func (ev events) redacted(s secret) events {
	for _, p := range []*string{&ev.apiKeySource, &ev.model, &ev.text, &ev.errText} {
		*p = s.text(*p)
	}
	ev.tools = slices.Clone(ev.tools)
	for i := range ev.tools {
		ev.tools[i] = s.text(ev.tools[i])
	}
	ev.quota = s.quota(ev.quota)
	return ev
}

// withStderr adds the end of stderr to err in Strict mode, if not already there.
func (a *Agent) withStderr(err error, sec secret, stderr []byte) error {
	msg := sec.stderrNote(stderr)
	if !a.Strict || err == nil || msg == "" || strings.Contains(err.Error(), msg) {
		return err
	}
	if sec.active() {
		return fmt.Errorf("%w; %s", err, msg)
	}
	return fmt.Errorf("%w: stderr: %s", err, msg)
}

// checkAuth asks the CLI, with the same environment and launcher as the call and
// before every call, how it would authenticate: the login this mode expects
// (see tokenAuth), or something else, which is refused. It makes no model call
// and reads only three fields of the answer. So its refusals may pass
// (llm.ErrMayPass).
func (a *Agent) checkAuth(ctx context.Context, launch LaunchFunc, dir string, env []string, sec secret) error {
	res, rerr, aerr, lerr := a.exec(ctx, launch, proc.Spec{Dir: dir, Env: env, Limit: 1 << 20, Timeout: a.authTimeout,
		Args: []string{"auth", "status", "--json"}}, sec)
	if lerr != nil {
		return lerr
	}
	var s struct {
		LoggedIn   bool   `json:"loggedIn"`
		AuthMethod string `json:"authMethod"`
		Provider   string `json:"apiProvider"`
	}
	fail := func(err error) error {
		err = a.withStderr(err, sec, res.Stderr)
		if errors.Is(err, llm.ErrRefused) {
			err = llm.MayPass(err)
		}
		if aerr != nil {
			err = fmt.Errorf("%w; %w", err, aerr)
		}
		return err
	}
	if ctx.Err() != nil {
		return fail(ctx.Err())
	}
	if res.StdoutTruncated {
		return fail(fmt.Errorf("claude code: cannot confirm the login (auth status output truncated); refusing to run: %w", ErrAPIBilling))
	}
	if rerr != nil { // A nonzero exit or a timeout is no confirmation, whatever it printed.
		return fail(fmt.Errorf("claude code: `auth status` failed (%s); cannot confirm the login, refusing to run: %w", llm.Redact(rerr.Error()), ErrAPIBilling))
	}
	// The check the stream gets, so that no key given twice is decided by decoding.
	if strictjson.CheckObject(res.Stdout) != nil || json.Unmarshal(res.Stdout, &s) != nil {
		return fail(fmt.Errorf("claude code: cannot confirm the login (auth status unreadable); refusing to run: %w", ErrAPIBilling))
	}
	// Compared as printed, redacted only to be quoted: a token may be part of an
	// expected value.
	want := subscriptionAuth
	if a.TokenEnv != "" {
		want = tokenAuth
	}
	if !s.LoggedIn || s.AuthMethod != want || s.Provider != "firstParty" {
		return fail(fmt.Errorf("claude code: `auth status` reported logged in %t, auth method %q, provider %q; this mode expected %q, "+
			"logged in, provider \"firstParty\"; refusing to run: %w",
			s.LoggedIn, sec.text(s.AuthMethod), sec.text(s.Provider), want, ErrAPIBilling))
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
	if paid := a.OpenRouter != nil; paid != (cfg.budget != 0) || cfg.budget < 0 || math.IsNaN(cfg.budget) || math.IsInf(cfg.budget, 0) {
		return llm.Response{}, errors.New("claude code: a paid call needs a positive budget, and no other call takes one")
	}
	env, token, err := a.environ()
	if err != nil {
		return llm.Response{}, err
	}
	sec := newSecret(token)
	out, err := a.call(ctx, cfg, dir, req, allowed, mode, env, sec)
	return sec.response(out, err)
}

// call is the part of RunIn that runs the CLI. What it returns may still hold
// the token.
func (a *Agent) call(ctx context.Context, cfg runConfig, dir string, req llm.Request, allowed []string, mode string, env []string, sec secret) (llm.Response, error) {
	launch, judge := cfg.launch, a.judge
	if a.OpenRouter == nil {
		if err := a.checkAuth(ctx, launch, dir, env, sec); err != nil {
			return llm.Response{}, err
		}
	} else {
		judge = a.judgePaid
	}
	tools := strings.Join(allowed, ",")
	args := []string{"-p", "--output-format", "stream-json", "--verbose", "--model", a.Model,
		"--restricted", "--tools=" + tools, "--allowedTools=" + tools, "--permission-mode", mode,
		"--no-session-persistence", "--disable-slash-commands", "--strict-mcp-config"}
	if a.OpenRouter != nil {
		args = append(args, "--max-budget-usd", strconv.FormatFloat(cfg.budget, 'f', -1, 64))
	}
	res, runErr, abortErr, lerr := a.exec(ctx, launch, proc.Spec{Dir: dir, Env: env, Limit: outputLimit, Timeout: a.Timeout,
		Stdin: req.Instructions + "\n\n" + req.Prompt, Args: args}, sec)
	if lerr != nil {
		return llm.Response{}, lerr
	}
	out, err := judge(ctx, allowed, sec, res, runErr)
	err = a.withStderr(err, sec, res.Stderr)
	if err != nil && abortErr != nil {
		err = fmt.Errorf("%w; %w", err, abortErr)
	}
	return out, err
}

// judge decides what a finished model call amounts to.
func (a *Agent) judge(ctx context.Context, allowed []string, sec secret, res proc.Result, runErr error) (llm.Response, error) {
	// Every decision is taken from ev, what the CLI printed; only shown, its
	// redacted copy, is returned, quoted or kept.
	ev := parse(res.Stdout)
	shown := ev.redacted(sec)
	unverified := ev.unverified
	if res.StdoutTruncated {
		unverified = errors.New("the output was truncated")
	}
	var badResult error // Strict only: a result event that is wrong, or one too many.
	switch {
	case !a.Strict:
	case ev.results > 1:
		badResult = fmt.Errorf("the run had %d result events, want exactly one", ev.results)
	default:
		badResult = ev.badResult
	}
	out := llm.Response{Billing: llm.BillingPlan, Usage: ev.usage, Served: llm.Served{Model: shown.model}, Quota: shown.quota}
	// Exhaustion is recognised on its own, whether or not billing was
	// confirmed: the plan is out and the fallback may take over. The call's
	// billing stays unknown only if it was not confirmed.
	limited := ev.limited || (ev.isError && llm.QuotaMessage(ev.errText))
	// Plan billing needs all of: no API key, only the configured tools, a
	// rate-limit event that says no extra usage was used and, with a setup token,
	// one that reports a plan usage window.
	windowless := a.TokenEnv != "" && !ev.planWindow
	confirmed := ev.initSeen && ev.apiKeySource == subscriptionKeySource && ev.overage != nil && !*ev.overage && !windowless
	// Order matters: output that could not be verified as a whole decides first,
	// since any evidence read from it may be wrong. Then an affirmative
	// API-billing or extra-usage indication, or a tool-policy violation, is
	// terminal, never moved to a fallback even when
	// the same output reports a limit or the call was cut short. Then an
	// interruption, which is never plan-billed or a quota error (a limit
	// reported first is still remembered) and which explains any missing
	// evidence. Then a limit (billing unknown when it was not confirmed), unless
	// Strict finds the result stream malformed, and then the refusals for missing
	// evidence.
	cut := interrupted(ctx, res, runErr)
	wrongSource := ev.initSeen && ev.apiKeySource != subscriptionKeySource
	wrongTools := ev.initSeen && (!subset(ev.tools, allowed) || a.Strict && ev.noTools)
	usedExtra := ev.overage != nil && *ev.overage
	// unproven is a refusal for want of evidence only. A run that failed may
	// have ended before it could give any, so that may pass.
	unproven := func(err error) error {
		if (runErr != nil || ev.isError) && !wrongSource && !wrongTools && !usedExtra {
			return llm.MayPass(err)
		}
		return err
	}
	switch {
	case unverified != nil:
		if limited {
			a.block(shown)
		}
		out.Billing = ""
		err := fmt.Errorf("claude code: stream could not be fully verified (%w), so nothing confirms how the call was billed: %w", unverified, ErrAPIBilling)
		if cut {
			err = fmt.Errorf("%w; %w", err, runErr)
		}
		return out, unproven(err)
	case wrongSource:
		out.Billing = ""
		return out, fmt.Errorf("claude code: the session authenticated with apiKeySource %q, not a subscription login: %w",
			llm.Redact(shown.apiKeySource), ErrAPIBilling)
	case wrongTools:
		out.Billing = ""
		return out, fmt.Errorf("%w: the session offered %v, not only %v", ErrToolPolicy, llm.Redact(strings.Join(shown.tools, ",")), allowed)
	case usedExtra:
		out.Billing = ""
		return out, fmt.Errorf("claude code: the rate-limit event says the call used extra usage: %w", ErrExtraUsage)
	case cut:
		if limited {
			a.block(shown) // Later calls are refused until the reset.
		}
		out.Billing = "" // The run did not finish, so nothing confirms its billing.
		return out, fmt.Errorf("claude code: %w", runErr)
	case limited && badResult != nil:
		a.block(shown)
		if !confirmed {
			out.Billing = ""
		}
		return out, fmt.Errorf("claude code: %w", badResult)
	case limited:
		a.block(shown)
		if !confirmed {
			out.Billing = "" // Billing was never confirmed.
		}
		return out, fmt.Errorf("claude code: %w: %s", llm.ErrQuota, trim(shown.errText))
	case !ev.initSeen:
		out.Billing = ""
		return out, unproven(fmt.Errorf("claude code: no init message, so no confirmation of a subscription login: %w", ErrAPIBilling))
	case ev.overage == nil:
		out.Billing = ""
		return out, unproven(fmt.Errorf("claude code: no rate-limit event with isUsingOverage, so nothing confirms the call stayed within the plan: %w", ErrExtraUsage))
	case windowless: // After the limit cases: a limit is llm.ErrQuota, billing unknown.
		out.Billing = ""
		return out, unproven(fmt.Errorf("claude code: no plan usage window was reported, so nothing confirms the token is a subscription's: %w", ErrAPIBilling))
	case a.Strict && ev.results == 0 && badResult == nil:
		if runErr != nil {
			return out, fmt.Errorf("claude code: the run ended without a result event: %w", runErr)
		}
		return out, errors.New("claude code: the run ended without a result event")
	case badResult != nil: // Before what a bad result says.
		if runErr != nil {
			return out, fmt.Errorf("claude code: %w: %w", badResult, runErr)
		}
		return out, fmt.Errorf("claude code: %w", badResult)
	case ev.isError:
		return out, classify(ev.errText, shown.errText)
	case runErr != nil:
		return out, classify(excerpt(res.Stderr)+" "+runErr.Error(), sec.stderrNote(res.Stderr)+" "+runErr.Error())
	case !ev.resultSeen:
		return out, errors.New("claude code: the run ended without a result")
	case ev.text == "":
		return out, errors.New("claude code: response has no text")
	}
	a.remember(shown.quota)
	out.Text = shown.text
	return out, nil
}

// judgePaid decides what a finished paid call amounts to. Rate-limit events say
// nothing here: the call is never the plan's, and no error of it is llm.ErrQuota.
func (a *Agent) judgePaid(ctx context.Context, allowed []string, sec secret, res proc.Result, runErr error) (llm.Response, error) {
	ev := parse(res.Stdout)
	shown := ev.redacted(sec)
	unverified := ev.unverified
	if res.StdoutTruncated {
		unverified = errors.New("the output was truncated")
	}
	badResult := ev.badResult
	if ev.results > 1 {
		badResult = fmt.Errorf("the run had %d result events, want exactly one", ev.results)
	}
	usage := ev.usage
	usage.NotionalCost = nil
	out := llm.Response{Usage: usage, Served: llm.Served{Model: shown.model}}
	cut := interrupted(ctx, res, runErr)
	wrongSource := ev.initSeen && ev.apiKeySource != subscriptionKeySource
	wrongTools := ev.initSeen && (!subset(ev.tools, allowed) || ev.noTools)
	if unverified == nil && badResult == nil && ev.results == 1 && !wrongSource {
		if c := a.charge(ev); c != nil {
			out.Usage.ReportedCost, out.Usage.CostUnit = c, llm.CostUnitCredits
		}
	}
	// A run that failed may have ended before it could give evidence.
	unproven := func(err error) error {
		if (runErr != nil || ev.isError) && !wrongSource && !wrongTools {
			return llm.MayPass(err)
		}
		return err
	}
	var err error
	switch {
	case unverified != nil:
		err = unproven(fmt.Errorf("claude code: stream could not be fully verified (%w): %w", unverified, ErrPaidUnverified))
		if cut {
			err = fmt.Errorf("%w; %w", err, runErr)
		}
	case wrongSource:
		err = fmt.Errorf("claude code: the session authenticated with apiKeySource %q, not the OpenRouter key: %w",
			llm.Redact(shown.apiKeySource), ErrPaidUnverified)
	case wrongTools:
		err = fmt.Errorf("%w: the session offered %v, not only %v", ErrToolPolicy, llm.Redact(strings.Join(shown.tools, ",")), allowed)
	case cut:
		err = fmt.Errorf("claude code: %w", runErr)
	case !ev.initSeen:
		err = unproven(fmt.Errorf("claude code: no init message: %w", ErrPaidUnverified))
	case badResult != nil:
		err = fmt.Errorf("claude code: %w", badResult)
	case ev.results == 0 && runErr != nil:
		err = fmt.Errorf("claude code: the run ended without a result event: %w", runErr)
	case ev.results == 0:
		err = errors.New("claude code: the run ended without a result event")
	case ev.isError && ev.subtype == "error_max_budget_usd":
		err = fmt.Errorf("%w: %s", ErrBudget, trim(shown.errText))
	case ev.isError:
		err = fmt.Errorf("claude code: %s", trim(shown.errText))
	case runErr != nil:
		err = fmt.Errorf("claude code: %s", trim(sec.stderrNote(res.Stderr)+" "+runErr.Error()))
	case ev.text == "":
		err = errors.New("claude code: response has no text")
	default:
		out.Text = shown.text
	}
	return out, err
}

// charge is what a paid call with one good result cost, or nil if that is not
// known: the result names another model or a larger window than asked for, or no
// model at all for a figure that is not zero.
func (a *Agent) charge(ev events) *float64 {
	total := ev.usage.NotionalCost // total_cost_usd.
	var models map[string]struct {
		ContextWindow int `json:"contextWindow"`
	}
	if total == nil || len(ev.modelUsage) > 0 && json.Unmarshal(ev.modelUsage, &models) != nil {
		return nil
	}
	if len(models) == 0 {
		// A session whose only request was refused, for lack of credit say, has an
		// empty modelUsage and the HTTP status. A timeout or a server's error does
		// not show that nothing was charged.
		refused := ev.apiStatus >= 400 && ev.apiStatus < 500 && ev.apiStatus != 408
		if ev.saysError && *total == 0 && models != nil && refused {
			return total
		}
		return nil
	}
	for name, m := range models {
		if name != a.Model || m.ContextWindow <= 0 || m.ContextWindow > MaxContextTokens {
			return nil
		}
	}
	return total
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

// classify decides from msg what the error is, and quotes shown.
func classify(msg, shown string) error {
	quota := llm.QuotaMessage(trim(msg))
	msg = trim(shown)
	if quota {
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
	// planWindow is true once any rate-limit event reported a plan usage window.
	planWindow bool
	// unverified says why the output could not be verified as a whole, if not.
	unverified error
	results    int   // Result events.
	badResult  error // What checkResult found wrong with any of them.
	// These are the result event's; only the paid mode reads them.
	subtype    string
	modelUsage json.RawMessage
	saysError  bool // is_error itself; isError is also set by the subtype.
	apiStatus  int  // The HTTP status of an API error; 0 if there is none.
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

// planWindows are the names of the subscription plan's usage windows, as
// observed.
var planWindows = []string{"five_hour", "seven_day"}

// windowOrder fixes the order of the known windows; others follow by name.
var windowOrder = []string{"five_hour", "seven_day"}

// planWindow reports that the event has a plan usage window with a utilization
// that is not negative and a reset time above zero.
func (i rateLimitInfo) planWindow() bool {
	return slices.ContainsFunc(planWindows, func(n string) bool {
		w := i.Windows[n]
		return w.Utilization != nil && *w.Utilization >= 0 && w.ResetsAt != nil && *w.ResetsAt > 0
	})
}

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
func parse(out []byte) events { return parseStream(bytes.NewReader(out)) }

// parseStream reads every line it can, so that a limit is seen even in output
// that does not verify, and records in unverified why it does not.
func parseStream(r io.Reader) events {
	var ev events
	fail := func(err error) {
		if ev.unverified == nil {
			ev.unverified = err
		}
	}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64<<10), outputLimit)
	for sc.Scan() {
		line := sc.Bytes()
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		if err := strictjson.CheckObject(line); err != nil {
			fail(err)
			if !json.Valid(line) {
				continue
			}
		}
		// Only the events read below need to have the expected shape.
		var head struct {
			Type    string `json:"type"`
			Subtype string `json:"subtype"`
		}
		if json.Unmarshal(line, &head) != nil {
			fail(errors.New("an event could not be decoded"))
			continue
		}
		if head.Type != "result" && head.Type != "rate_limit_event" && (head.Type != "system" || head.Subtype != "init") {
			continue
		}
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
			TotalCost  json.RawMessage `json:"total_cost_usd"`
			ModelUsage json.RawMessage `json:"modelUsage"`
			// Raw for the same reason.
			APIStatus json.RawMessage `json:"api_error_status"`
			Info      *rateLimitInfo  `json:"rate_limit_info"`
			Usage     *struct {
				// Pointers: an absent count is unknown, never 0.
				Input      *int `json:"input_tokens"`
				Output     *int `json:"output_tokens"`
				CacheRead  *int `json:"cache_read_input_tokens"`
				CacheWrite *int `json:"cache_creation_input_tokens"`
			} `json:"usage"`
		}
		if json.Unmarshal(line, &e) != nil {
			fail(errors.New("an init, rate-limit or result event could not be decoded"))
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
			ev.planWindow = ev.planWindow || e.Info.planWindow()
			q, reset := e.Info.quota()
			// An event without windows updates the status, not the windows.
			if len(q.Windows) == 0 && ev.quota != nil {
				q.Windows = ev.quota.Windows
			}
			if q.Reached {
				// A rejected window and its reset time are kept: a later,
				// allowed event (another window) must not overwrite them.
				ev.limited, ev.resetsAt = true, reset
				ev.quota = q
			} else if !ev.limited {
				ev.quota = q
			}
		case e.Type == "result":
			ev.results++
			if err := checkResult(line); err != nil {
				ev.badResult = err
			}
			ev.resultSeen, ev.isError = true, e.IsError || e.Subtype != "success"
			ev.subtype, ev.modelUsage, ev.saysError, ev.apiStatus = e.Subtype, e.ModelUsage, e.IsError, 0
			if json.Unmarshal(e.APIStatus, &ev.apiStatus) != nil {
				ev.apiStatus = 0
			}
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
	if err := sc.Err(); err != nil {
		fail(fmt.Errorf("the output could not be read to its end: %w", err))
	}
	return ev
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

func deref(p *int) int {
	if p == nil {
		return 0
	}
	return *p
}
