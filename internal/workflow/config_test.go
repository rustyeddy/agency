package workflow

import (
	"strings"
	"testing"
)

func TestLLMConfigValidation(t *testing.T) {
	base := `"agents":[{"id":"a","role":"Analyst"}],"workflows":[{"id":"w","agents":["a"]}]`
	for name, tc := range map[string]struct{ extra, want string }{
		"valid default":    {`"llm":{"provider":"claude","model":"m"},`, ""},
		"valid role":       {`"roles":{"Analyst":{"provider":"openai","model":"m","api_key_env":"K"}},`, ""},
		"valid openrouter": {`"llm":{"provider":"openrouter","model":"anthropic/claude-sonnet-5.5"},`, ""},
		"foreign key env":  {`"llm":{"provider":"openrouter","model":"m","api_key_env":"ANTHROPIC_API_KEY"},`, "belongs to provider"},
		"unknown provider": {`"llm":{"provider":"acme","model":"m"},`, "unknown llm provider"},
		"missing model":    {`"llm":{"provider":"claude"},`, "model is required"},
		"negative timeout": {`"llm":{"provider":"claude","model":"m","timeout_seconds":-1},`, "must not be negative"},
		"unknown role":     {`"roles":{"Nobody":{"provider":"claude","model":"m"}},`, `no agent has role "Nobody"`},
		"inline secret":    {`"llm":{"provider":"claude","model":"m","api_key":"sk-x"},`, "unknown field"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Decode(strings.NewReader("{" + tc.extra + base + "}"))
			switch {
			case tc.want == "" && err != nil:
				t.Fatal(err)
			case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestSafeguardConfigValidation(t *testing.T) {
	base := `"agents":[{"id":"a","role":"R"}],"workflows":[{"id":"w","agents":["a"]}]`
	for name, tc := range map[string]struct{ extra, want string }{
		"valid": {`"limits":{"max_calls_per_run":5,"max_tokens_per_run":1000,"max_cost_usd_per_run":1.5},` +
			`"llm":{"provider":"claude","model":"m","max_retries":0,"input_usd_per_mtok":3,"output_usd_per_mtok":15},`, ""},
		"negative limit":   {`"limits":{"max_calls_per_run":-1},`, "limits must not be negative"},
		"too many retries": {`"llm":{"provider":"claude","model":"m","max_retries":6},`, "max_retries must be between"},
		"negative retries": {`"llm":{"provider":"claude","model":"m","max_retries":-1},`, "max_retries must be between"},
		"negative price":   {`"llm":{"provider":"claude","model":"m","input_usd_per_mtok":-1},`, "must not be negative"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Decode(strings.NewReader("{" + tc.extra + base + "}"))
			switch {
			case tc.want == "" && err != nil:
				t.Fatal(err)
			case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

// Workflow configuration decodes strictly: a section the engine does not
// define is an error, not ignored.
func TestUnknownSectionIsAnError(t *testing.T) {
	base := `"agents":[{"id":"a","role":"R"}],"workflows":[{"id":"w","agents":["a"]}]`
	for name, tc := range map[string]struct{ extra, want string }{
		"prompt text": {`"authority":"A","team":"T","context":"C",`, ""},
		"unknown":     {`"settings":{"base_url":"http://127.0.0.1:8080"},`, `unknown field "settings"`},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Decode(strings.NewReader("{" + tc.extra + base + "}"))
			switch {
			case tc.want == "" && err != nil:
				t.Fatal(err)
			case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

func planConfig(mod func(*Config)) Config {
	c := Config{Agents: []Agent{{ID: "a", Role: "R"}}, Workflows: []Workflow{{ID: "w", Agents: []string{"a"}}},
		LLM: &LLM{Provider: "codex", Model: "m", Fallback: &LLM{Provider: "openrouter", Model: "fb", InputUSDPerMTok: 1, OutputUSDPerMTok: 2}}}
	if mod != nil {
		mod(&c)
	}
	return c
}

func TestPlanProvidersAndFallbackValidation(t *testing.T) {
	if err := planConfig(nil).Validate(); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"codex", "claude-code"} {
		if err := planConfig(func(c *Config) { c.LLM.Provider = p }).Validate(); err != nil {
			t.Fatalf("%s: %v", p, err)
		}
	}
	for name, mod := range map[string]func(*Config){
		"api key env":     func(c *Config) { c.LLM.APIKeyEnv = "SOME_VAR" },
		"max tokens":      func(c *Config) { c.LLM.MaxTokens = 10 },
		"prices":          func(c *Config) { c.LLM.InputUSDPerMTok = 1 },
		"switch over 100": func(c *Config) { c.LLM.QuotaSwitchPercent = 101 },
		"switch negative": func(c *Config) { c.LLM.QuotaSwitchPercent = -1 },
		"plan fallback":   func(c *Config) { c.LLM.Fallback = &LLM{Provider: "claude-code", Model: "x"} },
		"nested fallback": func(c *Config) { c.LLM.Fallback.Fallback = &LLM{Provider: "claude", Model: "x"} },
		"bad fallback":    func(c *Config) { c.LLM.Fallback.Model = "" },
		"fallback on api": func(c *Config) {
			c.LLM = &LLM{Provider: "claude", Model: "m", Fallback: &LLM{Provider: "openrouter", Model: "x"}}
		},
		"switch on api": func(c *Config) { c.LLM = &LLM{Provider: "claude", Model: "m", QuotaSwitchPercent: 80} },
		"tools on plan without fallback": func(c *Config) {
			c.LLM.Fallback = nil
			c.Tools = []Tool{{ID: "t"}}
			c.Agents[0].Tools = []string{"t"}
		},
		"tools on plan role without fallback": func(c *Config) {
			c.LLM = &LLM{Provider: "claude", Model: "m"}
			c.Roles = map[string]LLM{"R": {Provider: "codex", Model: "m"}}
			c.Tools = []Tool{{ID: "t"}}
			c.Agents[0].Tools = []string{"t"}
		},
		"fallback cap negative": func(c *Config) { c.LLM.Fallback.MaxCostUSD = -1 },
		"fallback cap no prices": func(c *Config) {
			c.LLM.Fallback.MaxCostUSD = 2
			c.LLM.Fallback.InputUSDPerMTok = 0
		},
		"cap on a primary":              func(c *Config) { c.LLM = &LLM{Provider: "claude", Model: "m", MaxCostUSD: 2} },
		"fallback without prices":       func(c *Config) { c.LLM.Fallback.InputUSDPerMTok, c.LLM.Fallback.OutputUSDPerMTok = 0, 0 },
		"fallback without output price": func(c *Config) { c.LLM.Fallback.OutputUSDPerMTok = 0 },
	} {
		if err := planConfig(mod).Validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestPlanFieldsAreStrictlyDecoded(t *testing.T) {
	const ok = `{"llm":{"provider":"codex","model":"m","quota_switch_percent":80,"fallback":{"provider":"openrouter","model":"x","input_usd_per_mtok":1,"output_usd_per_mtok":2}},` +
		`"agents":[{"id":"a","role":"R"}],"skills":[],"tools":[],"workflows":[{"id":"w","agents":["a"]}]}`
	if _, err := Decode(strings.NewReader(ok)); err != nil {
		t.Fatal(err)
	}
	if _, err := Decode(strings.NewReader(strings.Replace(ok, `"quota_switch_percent"`, `"quota_percent"`, 1))); err == nil {
		t.Error("an unknown field must be refused")
	}
}

func TestPlanRoleMayListToolsForItsFallback(t *testing.T) {
	c := planConfig(func(c *Config) {
		c.Tools = []Tool{{ID: "t"}}
		c.Agents[0].Tools = []string{"t"}
		c.LLM.Fallback.MaxCostUSD = 2
	})
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestEvidenceDeclarationsAreValidated(t *testing.T) {
	tool := Tool{ID: "t", Description: "d", Command: &CommandSpec{ReadOnly: true, Executable: "echo", WorkDir: ".",
		Params: []Param{{Name: "number", Type: "integer", Description: "n", Required: true}}}}
	mk := func(ev Evidence) Config {
		c := planConfig(func(c *Config) { c.Tools = []Tool{tool}; c.Agents[0].Tools = []string{"t"} })
		c.Agents[0].Evidence = []Evidence{ev}
		return c
	}
	if err := mk(Evidence{Tool: "t", Args: map[string]string{"number": "{issue}"}}).Validate(); err != nil {
		t.Fatal(err)
	}
	for name, ev := range map[string]Evidence{
		"not the agent's tool": {Tool: "other"},
		"unknown parameter":    {Tool: "t", Args: map[string]string{"nope": "1"}},
		"unknown variable":     {Tool: "t", Args: map[string]string{"number": "{secret}"}},
	} {
		if err := mk(ev).Validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
