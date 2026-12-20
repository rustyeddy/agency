// Package llm defines the provider-neutral contract for model calls. The
// workflow engine, not the model provider, owns tool authorization.
package llm

import (
	"context"
	"encoding/json"
)

type Agent interface {
	Run(context.Context, Request) (Response, error)
}

// Request is one model call. A conversation with tools is stateless: the
// caller replays History, and the adapter turns it into its provider's wire
// format.
type Request struct {
	Instructions string
	Prompt       string
	Tools        []ToolDef // Offered to the model; none means a text-only call.
	History      []Round   // Earlier tool rounds, oldest first.
}

// ToolDef describes a tool the model may call. Schema is a JSON Schema object
// describing the arguments.
type ToolDef struct {
	Name        string
	Description string
	Schema      json.RawMessage
}

// ToolCall is a tool invocation requested by the model.
type ToolCall struct {
	ID    string // Pairs the call with its result.
	Name  string
	Input json.RawMessage // A valid JSON value; the model's arguments, unvalidated.
}

// ToolResult answers one ToolCall.
type ToolResult struct {
	CallID  string
	Content string
	IsError bool
}

// Round is one model turn that requested tools, with the results returned.
// State is opaque to callers: the adapter's exact replayable record of the
// model's turn (including any reasoning content its API requires back).
type Round struct {
	State   json.RawMessage
	Results []ToolResult
}

// Response is a final answer (Text) or a request for tools (Calls and State);
// never both. Incomplete output is an error, not a Response. A response the
// adapter decoded but refused returns only Usage with its error, because the
// provider bills for it.
type Response struct {
	Text  string
	Calls []ToolCall
	State json.RawMessage
	Usage Usage
}

// Usage is the token usage a provider reported for one call.
type Usage struct {
	InputTokens  int `json:"input_tokens"`
	OutputTokens int `json:"output_tokens"`
}

// Total returns input plus output tokens.
func (u Usage) Total() int { return u.InputTokens + u.OutputTokens }

// Reported reports whether the provider reported any token usage.
func (u Usage) Reported() bool { return u.Total() > 0 }
