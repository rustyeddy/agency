// Package workflow defines and runs ordered agent workflows independently of
// its CLI, HTTP transport, and model provider.
package workflow

import (
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
)

type Agent struct {
	ID     string   `json:"id"`
	Role   string   `json:"role"`
	Skills []string `json:"skills"`
	Tools  []string `json:"tools"`
	// Evidence names the tool reads agency makes itself, before a plan
	// provider's call, to hand the CLI the pinned evidence (the CLI cannot call
	// agency's tools). Without it, every parameterless tool of the agent is read.
	// Used only when a plan provider serves the call.
	Evidence []Evidence `json:"evidence,omitempty"`
}

// Evidence is one pre-read: a tool of the agent, and its arguments. A value may
// be a run variable in braces: {pr}, {issue}, {base} or {head}.
type Evidence struct {
	Tool string            `json:"tool"`
	Args map[string]string `json:"args,omitempty"`
}

// EvidenceVars are the run variables an Evidence argument may use.
var EvidenceVars = []string{"pr", "issue", "base", "head"}

type Skill struct {
	ID           string `json:"id"`
	Description  string `json:"description,omitempty"`
	Instructions string `json:"instructions,omitempty"`
}

// Tool is a capability declaration. A tool with a Command can be offered to
// models; one without is only listed, and no runtime can invoke it.
type Tool struct {
	ID          string       `json:"id"`
	Description string       `json:"description"`
	Command     *CommandSpec `json:"command,omitempty"`
}

type Workflow struct {
	ID     string   `json:"id"`
	Agents []string `json:"agents"`
}

// LLM selects the model provider and model a role runs on. Credentials are
// never stored in configuration: APIKeyEnv names the environment variable that
// holds the key (default OPENAI_API_KEY, ANTHROPIC_API_KEY or OPENROUTER_API_KEY).
type LLM struct {
	Provider       string `json:"provider"`
	Model          string `json:"model"`
	APIKeyEnv      string `json:"api_key_env,omitempty"`
	MaxTokens      int    `json:"max_tokens,omitempty"`      // Claude and OpenRouter.
	TimeoutSeconds int    `json:"timeout_seconds,omitempty"` // Per model call attempt; default 60.
	// MaxRetries bounds retries of transient provider errors (rate limits,
	// 5xx, connection failures); default 2, at most MaxRetriesLimit. Invalid
	// or truncated output and timeouts are never retried.
	MaxRetries *int `json:"max_retries,omitempty"`
	// Prices in USD per million tokens; required for every LLM when
	// limits.max_cost_usd_per_run is set.
	InputUSDPerMTok  float64 `json:"input_usd_per_mtok,omitempty"`
	OutputUSDPerMTok float64 `json:"output_usd_per_mtok,omitempty"`
	// Fallback is used instead of a plan provider (codex, claude-code) when its
	// quota is at QuotaSwitchPercent or the plan reports its limit reached. It
	// must be an API provider with its own prices. Plan providers only.
	Fallback *LLM `json:"fallback,omitempty"`
	// QuotaSwitchPercent is the usage of any plan window at which the fallback
	// takes over, in (0, 100]; default DefaultQuotaSwitchPercent.
	QuotaSwitchPercent float64 `json:"quota_switch_percent,omitempty"`
	// MaxCostUSD caps what this fallback may spend per run, summed over every
	// agent of the role that names it. Fallback only; the run-wide
	// limits.max_cost_usd_per_run still applies on top. Needs prices.
	MaxCostUSD float64 `json:"max_cost_usd,omitempty"`
}

// DefaultQuotaSwitchPercent is the plan usage at which a fallback takes over.
const DefaultQuotaSwitchPercent = 90.0

// MaxRetriesLimit caps LLM.MaxRetries.
const MaxRetriesLimit = 5

// Limits bound model usage for one run. Zero means the model runtime default
// (calls and tokens) or no cost limit. Every attempt, including retries, counts
// as a call. Limits are best-effort caps on observed usage, not hard ceilings:
// they are checked before each call against usage the providers have already
// reported, so one call can overshoot by its input plus output tokens (input
// size is not bounded), and a failed attempt that was billed but returned no
// usage is not counted in tokens or cost.
type Limits struct {
	MaxCallsPerRun   int     `json:"max_calls_per_run,omitempty"`
	MaxTokensPerRun  int     `json:"max_tokens_per_run,omitempty"`
	MaxCostUSDPerRun float64 `json:"max_cost_usd_per_run,omitempty"`
	// MaxToolCallsPerRun caps the tool calls a model requests in one run,
	// refused ones included; zero means DefaultMaxToolCalls. Exceeding it
	// fails the run.
	MaxToolCallsPerRun int `json:"max_tool_calls_per_run,omitempty"`
}

// DefaultMaxToolCalls is the tool call cap when the configuration sets none.
const DefaultMaxToolCalls = 20

// Providers are the model providers roles can run on.
var Providers = []string{"claude", "openai", "openrouter", "codex", "claude-code"}

// PlanProviders run a role through an official CLI on the operator's
// subscription plan, not a metered API: no API key, no agency tools.
var PlanProviders = []string{"codex", "claude-code"}

// IsPlan reports whether the LLM runs on a subscription plan through a CLI.
func (l LLM) IsPlan() bool { return slices.Contains(PlanProviders, l.Provider) }

// KeyEnvs are the default API-key environment variables by provider.
var KeyEnvs = map[string]string{"openai": "OPENAI_API_KEY", "claude": "ANTHROPIC_API_KEY", "openrouter": "OPENROUTER_API_KEY"}

func (l LLM) validate(where string, fallback bool) error {
	if !slices.Contains(Providers, l.Provider) {
		return fmt.Errorf("%s: unknown llm provider %q (want one of %v)", where, l.Provider, Providers)
	}
	// A key goes only to its own provider's host.
	for p, env := range KeyEnvs {
		if l.APIKeyEnv == env && l.Provider != p {
			return fmt.Errorf("%s: api_key_env %s belongs to provider %q, not %q", where, env, p, l.Provider)
		}
	}
	if strings.TrimSpace(l.Model) == "" {
		return fmt.Errorf("%s: llm model is required", where)
	}
	if l.MaxTokens < 0 || l.TimeoutSeconds < 0 || l.InputUSDPerMTok < 0 || l.OutputUSDPerMTok < 0 {
		return fmt.Errorf("%s: llm max_tokens, timeout_seconds and prices must not be negative", where)
	}
	if l.MaxRetries != nil && (*l.MaxRetries < 0 || *l.MaxRetries > MaxRetriesLimit) {
		return fmt.Errorf("%s: llm max_retries must be between 0 and %d", where, MaxRetriesLimit)
	}
	if l.MaxCostUSD < 0 || (l.MaxCostUSD != 0 && !fallback) {
		return fmt.Errorf("%s: max_cost_usd must not be negative, and applies only to a fallback", where)
	}
	if l.MaxCostUSD > 0 && (l.InputUSDPerMTok <= 0 || l.OutputUSDPerMTok <= 0) {
		return fmt.Errorf("%s: max_cost_usd needs positive input_usd_per_mtok and output_usd_per_mtok", where)
	}
	// A fallback's calls are metered: without prices their cost is unknown and
	// no dollar cap could ever apply to them, so every fallback names its own.
	if fallback && (l.InputUSDPerMTok <= 0 || l.OutputUSDPerMTok <= 0) {
		return fmt.Errorf("%s: a fallback needs positive input_usd_per_mtok and output_usd_per_mtok", where)
	}
	return l.validatePlan(where)
}

// Validate checks a role's LLM, or the default one. where names it in errors.
func (l LLM) Validate(where string) error { return l.validate(where, false) }

// Validate refuses negative limits.
func (l Limits) Validate() error {
	if l.MaxCallsPerRun < 0 || l.MaxTokensPerRun < 0 || l.MaxCostUSDPerRun < 0 || l.MaxToolCallsPerRun < 0 {
		return fmt.Errorf("limits must not be negative")
	}
	return nil
}

// Validate checks a tool that has a command; one without has nothing to check.
// The ID's form and uniqueness are for whoever holds the list of tools.
func (t Tool) Validate() error {
	if t.Command == nil {
		return nil
	}
	if strings.TrimSpace(t.Description) == "" {
		return fmt.Errorf("tool %q: a command tool needs a description for the model", t.ID)
	}
	return t.Command.validate(t.ID)
}

// Resolve makes the paths of the tool's command, if it has one, absolute
// against base.
func (t Tool) Resolve(base string) {
	if t.Command != nil {
		t.Command.resolve(base)
	}
}

// validatePlan checks the settings that only make sense for plan providers,
// and the fallback they may name.
func (l LLM) validatePlan(where string) error {
	if !l.IsPlan() {
		if l.Fallback != nil || l.QuotaSwitchPercent != 0 {
			return fmt.Errorf("%s: fallback and quota_switch_percent apply only to plan providers %v", where, PlanProviders)
		}
		return nil
	}
	if l.APIKeyEnv != "" || l.MaxTokens != 0 || l.InputUSDPerMTok != 0 || l.OutputUSDPerMTok != 0 {
		return fmt.Errorf("%s: provider %s runs on a plan through its CLI: api_key_env, max_tokens and prices do not apply", where, l.Provider)
	}
	if l.QuotaSwitchPercent < 0 || l.QuotaSwitchPercent > 100 {
		return fmt.Errorf("%s: quota_switch_percent must be in (0, 100]", where)
	}
	f := l.Fallback
	if f == nil {
		return nil
	}
	if f.IsPlan() || f.Fallback != nil || f.QuotaSwitchPercent != 0 {
		return fmt.Errorf("%s: a fallback must be an API provider (claude, openai or openrouter) with no fallback of its own", where)
	}
	return f.validate(where+".fallback", true)
}

// SwitchPercent is the plan usage at which the fallback takes over.
func (l LLM) SwitchPercent() float64 {
	if l.QuotaSwitchPercent > 0 {
		return l.QuotaSwitchPercent
	}
	return DefaultQuotaSwitchPercent
}

type Config struct {
	SkillsDir string `json:"skills_dir,omitempty"`
	// JournalDir is the journal directory (relative paths are resolved
	// against the config file by Load). Runs record to it when set, and the
	// model runtime refuses to run without a journal.
	JournalDir string `json:"journal_dir,omitempty"`
	// LLM is the default model for roles without an entry in Roles. Both are
	// used only by the model runtime; the dry-run runtime ignores them.
	LLM    *LLM           `json:"llm,omitempty"`
	Roles  map[string]LLM `json:"roles,omitempty"` // Agent role name -> LLM.
	Limits Limits         `json:"limits,omitzero"`
	// Authority, Team and Context are the text the model runtime sends with
	// every role's request; the engine itself never reads them. Authority is
	// the statement of what every role may and may not do, and is required to
	// run models. Team completes the sentence "You are the <role> on <team>."
	// in the instructions, and Context is input shared by every role, sent
	// after the objective. Team and Context are optional.
	Authority string     `json:"authority,omitempty"`
	Team      string     `json:"team,omitempty"`
	Context   string     `json:"context,omitempty"`
	Agents    []Agent    `json:"agents"`
	Skills    []Skill    `json:"skills"`
	Tools     []Tool     `json:"tools"`
	Workflows []Workflow `json:"workflows"`
}

func (c Config) validateEvidence(a Agent, ev Evidence) error {
	if !slices.Contains(a.Tools, ev.Tool) {
		return fmt.Errorf("agent %q: evidence tool %q is not one of its tools", a.ID, ev.Tool)
	}
	i := slices.IndexFunc(c.Tools, func(t Tool) bool { return t.ID == ev.Tool })
	if c.Tools[i].Command == nil {
		return fmt.Errorf("agent %q: evidence tool %q has no command", a.ID, ev.Tool)
	}
	for name, v := range ev.Args {
		if !slices.ContainsFunc(c.Tools[i].Command.Params, func(p Param) bool { return p.Name == name }) {
			return fmt.Errorf("agent %q: evidence tool %q has no parameter %q", a.ID, ev.Tool, name)
		}
		for _, m := range evidenceVar.FindAllString(v, -1) {
			if !slices.Contains(EvidenceVars, m[1:len(m)-1]) {
				return fmt.Errorf("agent %q: evidence argument %q uses unknown variable %s (want one of %v)", a.ID, name, m, EvidenceVars)
			}
		}
	}
	return nil
}

var evidenceVar = regexp.MustCompile(`\{[a-z]+\}`)

// UsesPlanProvider reports whether any agent's role runs on a plan provider.
func (c Config) UsesPlanProvider() bool {
	return slices.ContainsFunc(c.Agents, func(a Agent) bool { l, ok := c.llmFor(a.Role); return ok && l.IsPlan() })
}

// llmFor is the LLM a role runs on: its own entry, else the default.
func (c Config) llmFor(role string) (LLM, bool) {
	if l, ok := c.Roles[role]; ok {
		return l, true
	}
	if c.LLM != nil {
		return *c.LLM, true
	}
	return LLM{}, false
}

func Decode(r io.Reader) (Config, error) {
	c, err := decode(r)
	if err != nil {
		return c, err
	}
	return c, c.Validate()
}

func decode(r io.Reader) (Config, error) {
	var c Config
	d := json.NewDecoder(r)
	d.DisallowUnknownFields()
	if err := d.Decode(&c); err != nil {
		return c, err
	}
	if err := d.Decode(new(any)); err != io.EOF {
		return c, fmt.Errorf("expected a single JSON configuration")
	}
	return c, nil
}

func (c Config) Validate() error {
	agents, skills, tools, workflows := map[string]bool{}, map[string]bool{}, map[string]bool{}, map[string]bool{}
	add := func(m map[string]bool, kind, id string) error {
		if strings.TrimSpace(id) == "" || strings.TrimSpace(id) != id {
			return fmt.Errorf("invalid %s id %q", kind, id)
		}
		if m[id] {
			return fmt.Errorf("duplicate %s %q", kind, id)
		}
		m[id] = true
		return nil
	}
	for _, s := range c.Skills {
		if !validSkillID(s.ID) {
			return fmt.Errorf("invalid skill id %q", s.ID)
		}
		if err := add(skills, "skill", s.ID); err != nil {
			return err
		}
		if strings.TrimSpace(s.Instructions) == "" {
			return fmt.Errorf("skill %q has no instructions", s.ID)
		}
	}
	for _, t := range c.Tools {
		if err := add(tools, "tool", t.ID); err != nil {
			return err
		}
		if err := t.Validate(); err != nil {
			return err
		}
	}
	for _, a := range c.Agents {
		if err := add(agents, "agent", a.ID); err != nil {
			return err
		}
		if strings.TrimSpace(a.Role) == "" {
			return fmt.Errorf("agent %q has no role", a.ID)
		}
		for _, id := range a.Skills {
			if !skills[id] {
				return fmt.Errorf("agent %q references unknown skill %q", a.ID, id)
			}
		}
		for _, id := range a.Tools {
			if !tools[id] {
				return fmt.Errorf("agent %q references unknown tool %q", a.ID, id)
			}
		}
		for _, ev := range a.Evidence {
			if err := c.validateEvidence(a, ev); err != nil {
				return err
			}
		}
	}
	if err := c.Limits.Validate(); err != nil {
		return err
	}
	if c.LLM != nil {
		if err := c.LLM.Validate("llm"); err != nil {
			return err
		}
	}
	for role, l := range c.Roles {
		if !slices.ContainsFunc(c.Agents, func(a Agent) bool { return a.Role == role }) {
			return fmt.Errorf("roles: no agent has role %q", role)
		}
		if err := l.Validate(fmt.Sprintf("roles[%q]", role)); err != nil {
			return err
		}
	}
	// A plan provider's CLI has its own tools, not agency's: tools a plan role
	// lists go to its API fallback only, so the role needs one.
	for _, a := range c.Agents {
		if l, ok := c.llmFor(a.Role); ok && l.IsPlan() && len(a.Tools) > 0 && l.Fallback == nil {
			return fmt.Errorf("agent %q declares tools, but its role %q runs on plan provider %q, which cannot call agency tools: add a fallback, which receives them", a.ID, a.Role, l.Provider)
		}
	}
	if len(c.Workflows) == 0 {
		return fmt.Errorf("at least one workflow is required")
	}
	for _, w := range c.Workflows {
		if err := add(workflows, "workflow", w.ID); err != nil {
			return err
		}
		if len(w.Agents) == 0 {
			return fmt.Errorf("workflow %q has no agents", w.ID)
		}
		for _, id := range w.Agents {
			if !agents[id] {
				return fmt.Errorf("workflow %q references unknown agent %q", w.ID, id)
			}
		}
	}
	return nil
}
