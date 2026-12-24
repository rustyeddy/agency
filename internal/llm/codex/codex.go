// Package codex runs a role through the Codex CLI (`codex exec`) on the
// operator's ChatGPT plan. The CLI is read-only here: its sandbox is
// read-only, agency's tools are not offered, and API credentials are never
// passed on. Nothing here reads a credential file; the CLI authenticates
// itself.
package codex

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/rustyeddy/agency/internal/llm"
	"github.com/rustyeddy/agency/internal/proc"
	"github.com/rustyeddy/agency/internal/strictjson"
)

const (
	outputLimit = 8 << 20
	errExcerpt  = 400
)

// EnvNames are the only variables the CLI receives, when set. API keys
// (OPENAI_API_KEY, CODEX_API_KEY and the like) are not among them, so the CLI
// can only use the plan login it holds itself.
var EnvNames = []string{"PATH", "HOME", "USER", "LOGNAME", "LANG", "LC_ALL", "TMPDIR", "CODEX_HOME",
	"XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME", "XDG_CACHE_HOME",
	"SSL_CERT_FILE", "SSL_CERT_DIR", "HTTPS_PROXY", "HTTP_PROXY", "NO_PROXY", "https_proxy", "http_proxy", "no_proxy"}

// Agent runs one model through `codex exec`.
type Agent struct {
	Path  string // Absolute path of the codex executable.
	Model string
	Dir   string   // Working directory; empty means a fresh temporary directory per call.
	Env   []string // KEY=value, already minimal (see EnvNames).
	// ToolFree asks the CLI to run with no tools, and refuses the result of a
	// run whose output shows anything but messages, reasoning and errors, or an
	// event of an unknown type (see ErrToolUse). An error item, the known
	// warning apart, fails the run without being tool use. Both halves have
	// limits: the flags are the CLI's to honour, and the output is looked at
	// after the call, when a tool has already run. It is off by default.
	ToolFree bool

	// Getenv reads the calling environment, only to find the session logs.
	Getenv func(string) string
	Now    func() time.Time
}

// chatGPTLogin is what `codex login status` prints for a ChatGPT (plan) login;
// an API-key login prints a different line. Anything else is not trusted.
const chatGPTLogin = "Logged in using ChatGPT"

// ErrAPIBilling is wrapped by the error of a call refused because Codex is not
// affirmatively signed in with a ChatGPT plan, so it might bill an API account.
var ErrAPIBilling = fmt.Errorf("codex is not confirmed to be signed in with a ChatGPT plan: %w", llm.ErrRefused)

// ErrToolUse is wrapped by the error of a ToolFree call whose output shows
// something other than messages, reasoning and errors, or cannot be read in
// full.
var ErrToolUse = fmt.Errorf("codex: the run was not confirmed to be tool-free: %w", llm.ErrRefused)

// toolFeatures are the CLI features a ToolFree call disables.
var toolFeatures = []string{"shell_tool", "unified_exec", "code_mode_host", "apps", "plugins", "browser_use",
	"browser_use_external", "computer_use", "image_generation", "multi_agent", "view_image", "hooks", "goals",
	"sleep_tool", "tool_suggest"}

// codeModeOff starts the warning that codex-cli 0.179.0 prints as an "error" item
// in every ToolFree run, because code_mode_host is disabled. It reports that a
// tool is missing, not that one was used. Any other error item fails the run.
const codeModeOff = "Code Mode is unavailable because code-mode host is disabled."

// checkLogin asks the CLI how it is signed in, with the minimal environment,
// before every call: a login can change between calls, and each call is only
// billed to the plan if this one says so.
// It makes no model call, and never reads a credential file.
func (a *Agent) checkLogin(ctx context.Context, dir string) error {
	res, err := proc.Run(ctx, proc.Spec{Path: a.Path, Dir: dir, Env: a.Env, Limit: 1 << 16, Timeout: 20 * time.Second,
		Args: []string{"login", "status"}})
	if ctx.Err() != nil {
		return ctx.Err()
	}
	for _, line := range strings.Split(string(res.Stdout)+"\n"+string(res.Stderr), "\n") {
		if err == nil && strings.TrimSpace(line) == chatGPTLogin {
			return nil
		}
	}
	// No model call was made, so this may pass.
	return llm.MayPass(fmt.Errorf("codex: `codex login status` did not report %q; refusing to run: %w", chatGPTLogin, ErrAPIBilling))
}

var (
	_ llm.Agent       = (*Agent)(nil)
	_ llm.QuotaReader = (*Agent)(nil)
)

// New returns an agent for the executable at path.
func New(path, model, dir string, getenv func(string) string) *Agent {
	return &Agent{Path: path, Model: model, Dir: dir, Env: proc.Env(getenv, EnvNames), Getenv: getenv, Now: time.Now}
}

func (a *Agent) workdir() (dir string, cleanup func(), err error) {
	if a.Dir != "" {
		return a.Dir, func() {}, nil
	}
	d, err := os.MkdirTemp("", "agency-codex-")
	if err != nil {
		return "", nil, err
	}
	return d, func() { _ = os.RemoveAll(d) }, nil
}

// Run sends the instructions and prompt on standard input and returns the
// last agent message. Tool calls are not supported.
func (a *Agent) Run(ctx context.Context, req llm.Request) (llm.Response, error) {
	if len(req.Tools) > 0 || len(req.History) > 0 {
		return llm.Response{}, errors.New("codex: agency tools are not available through the Codex CLI provider")
	}
	dir, cleanup, err := a.workdir()
	if err != nil {
		return llm.Response{}, err
	}
	defer cleanup()
	if err := a.checkLogin(ctx, dir); err != nil {
		return llm.Response{}, err
	}
	// The prompt goes on stdin ("-"), not argv: no length limit and not visible
	// in the process list.
	args := []string{"exec", "-m", a.Model, "-s", "read-only", "-c", `web_search="disabled"`, "-c", "sandbox_workspace_write.network_access=false", "--ephemeral", "--skip-git-repo-check",
		"--ignore-user-config", "--ignore-rules", "--color", "never", "--json"}
	if a.ToolFree {
		args = append(args, "-c", `approval_policy="never"`, "--no-subagents")
		for _, f := range toolFeatures {
			args = append(args, "--disable", f)
		}
	}
	res, runErr := proc.Run(ctx, proc.Spec{Path: a.Path, Dir: dir, Env: a.Env, Limit: outputLimit,
		Stdin: req.Instructions + "\n\n" + req.Prompt,
		Args:  append(args, "-C", dir, "-")})
	ev := parse(res.Stdout)
	out := llm.Response{Billing: llm.BillingPlan, Usage: ev.usage}
	if a.ToolFree {
		// Decided first: a refusal is terminal, whatever else the output says.
		failure, err := checkToolFree(res.Stdout)
		if res.StdoutTruncated {
			err = errors.New("the output was truncated")
		}
		if err != nil {
			err = fmt.Errorf("%w: %w", ErrToolUse, err)
			if runErr != nil {
				err = fmt.Errorf("%w; %w", err, runErr)
			}
			if runErr != nil && !res.StdoutTruncated && onlyLastLineCut(res.Stdout) {
				err = llm.MayPass(err)
			}
			return out, err
		}
		// A limit reported by either is kept.
		if failure != "" && (ev.failure == "" || llm.QuotaMessage(failure)) {
			ev.failure = failure
		}
	}
	switch {
	case ev.failure != "":
		return out, classify(ev.failure)
	case runErr != nil:
		if errors.Is(runErr, proc.ErrTimeout) || ctx.Err() != nil {
			return out, runErr
		}
		return out, classify(excerpt(res.Stderr) + " " + runErr.Error())
	case !ev.completed:
		return out, errors.New("codex: the run ended without a completed turn")
	case ev.text == "":
		return out, errors.New("codex: response has no agent message")
	}
	out.Text = ev.text
	return out, nil
}

// onlyLastLineCut reports whether the last non-empty line of out is not whole
// JSON and everything before it passes checkToolFree.
func onlyLastLineCut(out []byte) bool {
	out = bytes.TrimSpace(out)
	i := bytes.LastIndexByte(out, '\n') + 1
	if len(out) == 0 || json.Valid(out[i:]) {
		return false
	}
	_, err := checkToolFree(out[:i])
	return err == nil
}

// eventTypes are the events a ToolFree run may print, true for those that carry
// an item.
var eventTypes = map[string]bool{"thread.started": false, "turn.started": false, "turn.completed": false,
	"turn.failed": false, "error": false, "item.started": true, "item.updated": true, "item.completed": true}

// checkToolFree fails unless every non-empty line of out is a JSON object of a
// known event type and every item in them is a message, reasoning or an error.
// failure is the message of the first error item other than the codeModeOff
// warning: it is not tool use, but the run failed. The error quotes nothing of
// out.
func checkToolFree(out []byte) (failure string, err error) {
	for _, line := range bytes.Split(out, []byte("\n")) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		if err := strictjson.CheckObject(line); err != nil {
			return "", err
		}
		var e map[string]json.RawMessage
		var typ string
		if json.Unmarshal(line, &e) != nil || json.Unmarshal(e["type"], &typ) != nil {
			return "", errors.New("an event has no type")
		}
		hasItem, known := eventTypes[typ] // A null type decodes as "", unknown.
		if !known {
			return "", errors.New("the output has an event of an unknown type")
		}
		raw, ok := e["item"]
		if !hasItem {
			if ok {
				return "", errors.New("an event that is not about an item has one")
			}
			continue
		}
		var item struct {
			Type     string `json:"type"`
			Message  string `json:"message"`
			Severity string `json:"severity"`
		}
		if json.Unmarshal(raw, &item) != nil {
			return "", errors.New("an item could not be read")
		}
		switch item.Type {
		case "agent_message", "reasoning":
		case "error":
			// Read on: tool use later in the output matters more.
			if failure == "" && !(item.Severity == "warning" && strings.HasPrefix(item.Message, codeModeOff)) {
				if failure = item.Message; failure == "" {
					failure = "the run reported an error"
				}
			}
		default:
			return "", errors.New("the output has an item that is neither a message nor reasoning")
		}
	}
	return failure, nil
}

func classify(msg string) error {
	msg = strings.TrimSpace(llm.Redact(msg))
	if len(msg) > errExcerpt {
		msg = msg[:errExcerpt]
	}
	if llm.QuotaMessage(msg) {
		return fmt.Errorf("codex: %w: %s", llm.ErrQuota, msg)
	}
	return fmt.Errorf("codex: %s", msg)
}

func excerpt(b []byte) string {
	s := strings.TrimSpace(llm.Redact(string(b)))
	if len(s) > errExcerpt {
		s = s[len(s)-errExcerpt:]
	}
	return s
}

type events struct {
	text      string
	usage     llm.Usage
	completed bool
	failure   string
}

// parse reads the `--json` event stream: the last agent message, the usage of
// the completed turn, and the first failure. Lines that are not events are
// ignored.
func parse(out []byte) events {
	var ev events
	sc := bufio.NewScanner(bytes.NewReader(out))
	sc.Buffer(make([]byte, 0, 64<<10), outputLimit)
	for sc.Scan() {
		var e struct {
			Type    string `json:"type"`
			Message string `json:"message"`
			Error   *struct {
				Message string `json:"message"`
			} `json:"error"`
			Item *struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"item"`
			Usage *struct {
				// Pointers: an absent count is unknown, never 0.
				Input      *int `json:"input_tokens"`
				Cached     *int `json:"cached_input_tokens"`
				CacheWrite *int `json:"cache_write_input_tokens"`
				Output     *int `json:"output_tokens"`
				Reasoning  *int `json:"reasoning_output_tokens"`
			} `json:"usage"`
		}
		if json.Unmarshal(sc.Bytes(), &e) != nil {
			continue
		}
		switch e.Type {
		case "item.completed":
			if e.Item != nil && e.Item.Type == "agent_message" {
				ev.text = e.Item.Text
			}
		case "turn.completed":
			ev.completed = true
			if u := e.Usage; u != nil {
				// Like OpenAI, input includes cached tokens and output includes
				// reasoning tokens; the details are parts, never added again.
				ev.usage = llm.Usage{InputTokens: u.Input, OutputTokens: u.Output,
					CacheReadTokens: u.Cached, CacheWriteTokens: u.CacheWrite, ReasoningTokens: u.Reasoning}
			}
		case "turn.failed", "error":
			if ev.failure == "" {
				ev.failure = e.Message
				if e.Error != nil {
					ev.failure = e.Error.Message
				}
				if ev.failure == "" {
					ev.failure = "the turn failed"
				}
			}
		}
	}
	return ev
}
