// Package openai implements llm.Agent using the OpenAI Responses API.
package openai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/rustyeddy/agency/internal/llm"
)

const (
	provider   = "openai"
	defaultURL = "https://api.openai.com/v1/responses"
)

type Agent struct {
	Key    string
	Model  string
	Client *http.Client
	// Endpoint is intended for local tests and compatible gateways.
	Endpoint string
	// MaxTokens bounds output tokens per call when positive.
	MaxTokens int
}

var _ llm.Agent = (*Agent)(nil)

func New(key, model string) *Agent { return &Agent{Key: key, Model: model} }

func (a *Agent) Run(ctx context.Context, input llm.Request) (llm.Response, error) {
	if a.Key == "" || a.Model == "" {
		return llm.Response{}, errors.New("openai: key and model required")
	}
	endpoint := a.Endpoint
	if endpoint == "" {
		endpoint = defaultURL
	}
	// A text-only call sends the prompt as a string; with history, the input
	// is a list that replays the model's output items exactly as received
	// (reasoning items included) followed by the function outputs.
	var input2 any = input.Prompt
	if len(input.History) > 0 {
		items := []any{map[string]string{"role": "user", "content": input.Prompt}}
		for _, r := range input.History {
			var out []json.RawMessage
			if err := json.Unmarshal(r.State, &out); err != nil {
				return llm.Response{}, fmt.Errorf("openai: replay state: %w", err)
			}
			for _, it := range out {
				items = append(items, it)
			}
			for _, tr := range r.Results {
				items = append(items, map[string]string{"type": "function_call_output", "call_id": tr.CallID, "output": tr.Content})
			}
		}
		input2 = items
	}
	type toolDef struct {
		Type        string          `json:"type"`
		Name        string          `json:"name"`
		Description string          `json:"description"`
		Parameters  json.RawMessage `json:"parameters"`
		Strict      bool            `json:"strict"`
	}
	var tools []toolDef
	for _, t := range input.Tools {
		tools = append(tools, toolDef{"function", t.Name, t.Description, t.Schema, false})
	}
	payload := struct {
		Model           string    `json:"model"`
		Instructions    string    `json:"instructions"`
		Input           any       `json:"input"`
		MaxOutputTokens int       `json:"max_output_tokens,omitempty"`
		Tools           []toolDef `json:"tools,omitempty"`
	}{a.Model, input.Instructions, input2, max(a.MaxTokens, 0), tools}
	var decoded struct {
		llm.Envelope
		Status            string    `json:"status"`
		Usage             llm.Usage `json:"usage"`
		IncompleteDetails *struct {
			Reason string `json:"reason"`
		} `json:"incomplete_details"`
		Output json.RawMessage `json:"output"`
	}
	headers := map[string]string{"Authorization": "Bearer " + a.Key}
	if err := llm.PostJSON(ctx, a.Client, provider, endpoint, headers, payload, &decoded); err != nil {
		return llm.Response{}, err
	}
	if err := decoded.Err(provider); err != nil {
		return llm.Refused(decoded.Usage, err)
	}
	// Fail closed: only a completed response is a finished answer.
	if decoded.Status != "completed" {
		reason := decoded.Status
		if decoded.IncompleteDetails != nil && decoded.IncompleteDetails.Reason != "" {
			reason += ": " + decoded.IncompleteDetails.Reason
		}
		if reason == "" {
			return llm.Refused(decoded.Usage, errors.New("openai: response missing status"))
		}
		return llm.Refused(decoded.Usage, fmt.Errorf("openai: incomplete response: status %s", reason))
	}
	var items []struct {
		Type      string `json:"type"`
		CallID    string `json:"call_id"`
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
		Content   []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if len(decoded.Output) > 0 {
		if err := json.Unmarshal(decoded.Output, &items); err != nil {
			return llm.Refused(decoded.Usage, fmt.Errorf("openai: decode output: %w", err))
		}
	}
	var parts []string
	var calls []llm.ToolCall
	for _, item := range items {
		if item.Type == "function_call" {
			args := item.Arguments
			if args == "" {
				args = "{}"
			}
			calls = append(calls, llm.ToolCall{ID: item.CallID, Name: item.Name, Input: json.RawMessage(args)})
		}
		for _, c := range item.Content {
			if c.Type == "output_text" {
				parts = append(parts, c.Text)
			}
		}
	}
	if len(calls) > 0 {
		if err := llm.CheckCalls(provider, calls); err != nil {
			return llm.Refused(decoded.Usage, err)
		}
		return llm.Response{Calls: calls, State: decoded.Output, Usage: decoded.Usage}, nil
	}
	return llm.TextResponse(provider, "output_text", parts, decoded.Usage)
}
