// Package claude implements llm.Agent using Anthropic's Messages API.
package claude

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/rustyeddy/agency/internal/llm"
)

const (
	provider   = "claude"
	defaultURL = "https://api.anthropic.com/v1/messages"
)

type Agent struct {
	Key       string
	Model     string
	Client    *http.Client
	Endpoint  string // For local tests and compatible gateways.
	MaxTokens int
}

var _ llm.Agent = (*Agent)(nil)

func New(key, model string) *Agent { return &Agent{Key: key, Model: model, MaxTokens: 1024} }

func (a *Agent) Run(ctx context.Context, input llm.Request) (llm.Response, error) {
	if a.Key == "" || a.Model == "" {
		return llm.Response{}, errors.New("claude: key and model required")
	}
	endpoint := a.Endpoint
	if endpoint == "" {
		endpoint = defaultURL
	}
	maxTokens := a.MaxTokens
	if maxTokens <= 0 {
		maxTokens = 1024
	}
	messages := []any{map[string]string{"role": "user", "content": input.Prompt}}
	for _, r := range input.History {
		results := make([]map[string]any, len(r.Results))
		for i, tr := range r.Results {
			results[i] = map[string]any{"type": "tool_result", "tool_use_id": tr.CallID, "content": tr.Content}
			if tr.IsError {
				results[i]["is_error"] = true
			}
		}
		// The assistant turn is replayed exactly as received (thinking
		// blocks included); the results follow in one user message.
		messages = append(messages, map[string]any{"role": "assistant", "content": r.State},
			map[string]any{"role": "user", "content": results})
	}
	type toolDef struct {
		Name        string          `json:"name"`
		Description string          `json:"description"`
		InputSchema json.RawMessage `json:"input_schema"`
	}
	var tools []toolDef
	for _, t := range input.Tools {
		tools = append(tools, toolDef{t.Name, t.Description, t.Schema})
	}
	payload := struct {
		Model     string    `json:"model"`
		System    string    `json:"system,omitempty"`
		MaxTokens int       `json:"max_tokens"`
		Messages  []any     `json:"messages"`
		Tools     []toolDef `json:"tools,omitempty"`
	}{a.Model, input.Instructions, maxTokens, messages, tools}
	var decoded struct {
		llm.Envelope
		ID         string          `json:"id"`
		Model      string          `json:"model"`
		Provider   string          `json:"provider"` // OpenRouter extension; absent from Anthropic's API.
		StopReason string          `json:"stop_reason"`
		Usage      wireUsage       `json:"usage"`
		Content    json.RawMessage `json:"content"`
	}
	headers := map[string]string{"x-api-key": a.Key, "anthropic-version": "2023-06-01"}
	if err := llm.PostJSON(ctx, a.Client, provider, endpoint, headers, payload, &decoded); err != nil {
		return llm.Response{}, err
	}
	usage := decoded.Usage.normalize()
	served := llm.Served{Model: decoded.Model, Provider: decoded.Provider, ID: decoded.ID}
	if err := decoded.Err(provider); err != nil {
		return llm.Refused(usage, served, err)
	}
	var blocks []struct {
		Type  string          `json:"type"`
		Text  string          `json:"text"`
		ID    string          `json:"id"`
		Name  string          `json:"name"`
		Input json.RawMessage `json:"input"`
	}
	if len(decoded.Content) > 0 {
		if err := json.Unmarshal(decoded.Content, &blocks); err != nil {
			return llm.Refused(usage, served, fmt.Errorf("claude: decode content: %w", err))
		}
	}
	var parts []string
	var calls []llm.ToolCall
	for _, b := range blocks {
		switch b.Type {
		case "text":
			parts = append(parts, b.Text)
		case "tool_use":
			calls = append(calls, llm.ToolCall{ID: b.ID, Name: b.Name, Input: b.Input})
		}
	}
	// Fail closed: only a natural stop is a complete answer, and only
	// "tool_use" with tool calls is a complete request for tools. "max_tokens"
	// is truncated; "refusal" and "pause_turn" are not final text.
	switch decoded.StopReason {
	case "end_turn", "stop_sequence":
		if len(calls) > 0 {
			return llm.Refused(usage, served, errors.New("claude: tool_use block in a response that did not stop for tool use"))
		}
	case "tool_use":
		if len(calls) == 0 {
			return llm.Refused(usage, served, errors.New("claude: stop_reason tool_use without a tool_use block"))
		}
		if err := llm.CheckCalls(provider, calls); err != nil {
			return llm.Refused(usage, served, err)
		}
		return llm.Response{Calls: calls, State: decoded.Content, Usage: usage, Served: served}, nil
	case "":
		return llm.Refused(usage, served, errors.New("claude: response missing stop_reason"))
	default:
		return llm.Refused(usage, served, fmt.Errorf("claude: incomplete response: stop_reason %q", decoded.StopReason))
	}
	return llm.TextResponse(provider, "text", parts, usage, served)
}

// wireUsage is Anthropic's usage object. Its input_tokens EXCLUDES cache reads
// and writes, which are reported separately. The cost and is_byok fields are
// OpenRouter extensions (its Messages endpoint); Anthropic's API omits them.
type wireUsage struct {
	InputTokens   int      `json:"input_tokens"`
	OutputTokens  int      `json:"output_tokens"`
	CacheCreation *int     `json:"cache_creation_input_tokens"`
	CacheRead     *int     `json:"cache_read_input_tokens"`
	Cost          *float64 `json:"cost"`
	IsBYOK        *bool    `json:"is_byok"`
}

// normalize converts to llm.Usage, whose InputTokens includes cache reads and
// writes, so the token limit does not understate what was processed.
func (w wireUsage) normalize() llm.Usage {
	u := llm.Usage{
		InputTokens:      w.InputTokens + max(deref(w.CacheCreation), 0) + max(deref(w.CacheRead), 0),
		OutputTokens:     w.OutputTokens,
		CacheReadTokens:  w.CacheRead,
		CacheWriteTokens: w.CacheCreation,
		ReportedCost:     w.Cost,
		BYOK:             w.IsBYOK,
	}
	if w.Cost != nil {
		u.CostUnit = llm.CostUnitCredits
	}
	return u
}

func deref(p *int) int {
	if p == nil {
		return 0
	}
	return *p
}
