// Package openai implements llm.Agent using the OpenAI Responses API.
package openai

import (
	"context"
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
	payload := struct {
		Model           string `json:"model"`
		Instructions    string `json:"instructions"`
		Input           string `json:"input"`
		MaxOutputTokens int    `json:"max_output_tokens,omitempty"`
	}{a.Model, input.Instructions, input.Prompt, max(a.MaxTokens, 0)}
	var decoded struct {
		llm.Envelope
		Status            string    `json:"status"`
		Usage             llm.Usage `json:"usage"`
		IncompleteDetails *struct {
			Reason string `json:"reason"`
		} `json:"incomplete_details"`
		Output []struct {
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"output"`
	}
	headers := map[string]string{"Authorization": "Bearer " + a.Key}
	if err := llm.PostJSON(ctx, a.Client, provider, endpoint, headers, payload, &decoded); err != nil {
		return llm.Response{}, err
	}
	if err := decoded.Err(provider); err != nil {
		return llm.Response{}, err
	}
	// Fail closed: only a completed response is a finished answer.
	if decoded.Status != "completed" {
		reason := decoded.Status
		if decoded.IncompleteDetails != nil && decoded.IncompleteDetails.Reason != "" {
			reason += ": " + decoded.IncompleteDetails.Reason
		}
		if reason == "" {
			return llm.Response{}, errors.New("openai: response missing status")
		}
		return llm.Response{}, fmt.Errorf("openai: incomplete response: status %s", reason)
	}
	var parts []string
	for _, item := range decoded.Output {
		for _, c := range item.Content {
			if c.Type == "output_text" {
				parts = append(parts, c.Text)
			}
		}
	}
	return llm.TextResponse(provider, "output_text", parts, decoded.Usage)
}
