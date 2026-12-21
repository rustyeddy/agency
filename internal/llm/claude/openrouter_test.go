package claude

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/rustyeddy/agency/internal/llm"
)

// serveGateway returns an OpenRouter agent backed by a server that replies with
// body, checks the request's headers and records the decoded request.
func serveGateway(t *testing.T, status int, body string, got *map[string]any) *Agent {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := r.Header
		if r.Method != http.MethodPost || h.Get("Authorization") != "Bearer or-key" || h.Get("Content-Type") != "application/json" {
			t.Errorf("unexpected request: %s %v", r.Method, h)
		}
		for _, name := range []string{"x-api-key", "anthropic-version", "HTTP-Referer", "X-Title"} {
			if h.Get(name) != "" {
				t.Errorf("header %s must not be sent: %v", name, h)
			}
		}
		if got != nil {
			if err := json.NewDecoder(r.Body).Decode(got); err != nil {
				t.Errorf("request body: %v", err)
			}
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	a := NewOpenRouter("or-key", "anthropic/claude-sonnet-5.5")
	a.Endpoint, a.Client = server.URL, server.Client()
	return a
}

func TestOpenRouterRequestAndText(t *testing.T) {
	var req map[string]any
	body := `{"id":"gen-1","model":"anthropic/claude-sonnet-5.5","provider":"Anthropic","stop_reason":"end_turn","usage":{"input_tokens":3,"output_tokens":2,"cost":0.001,"is_byok":false},"content":[{"type":"text","text":"hi"}]}`
	got, err := serveGateway(t, 200, body, &req).Run(context.Background(), llm.Request{Instructions: "sys", Prompt: "q"})
	if err != nil || got.Text != "hi" {
		t.Fatalf("%+v, %v", got, err)
	}
	if req["model"] != "anthropic/claude-sonnet-5.5" || req["system"] != "sys" {
		t.Fatalf("request = %v", req)
	}
	c, ok := got.Usage.TrustedCost()
	if !ok || c != 0.001 || got.Usage.CostUnit != llm.CostUnitCredits || *got.Usage.BYOK {
		t.Fatalf("usage = %+v", got.Usage)
	}
	if got.Served != (llm.Served{Model: "anthropic/claude-sonnet-5.5", Provider: "Anthropic", ID: "gen-1"}) {
		t.Fatalf("served = %+v", got.Served)
	}
}

func TestOpenRouterDefaultEndpointAndKeyIsolation(t *testing.T) {
	var gotURL, gotAuth string
	a := NewOpenRouter("or-key", "m")
	a.Client = &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		gotURL, gotAuth = r.URL.String(), r.Header.Get("Authorization")
		return nil, errors.New("stop")
	})}
	_, _ = a.Run(context.Background(), llm.Request{Prompt: "p"})
	if gotURL != "https://openrouter.ai/api/v1/messages" || gotAuth != "Bearer or-key" {
		t.Fatalf("url %q auth %q", gotURL, gotAuth)
	}
	// The direct agent never sends a bearer token or reaches OpenRouter.
	d := New("anthropic-key", "m")
	d.Client = &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		gotURL, gotAuth = r.URL.Host, r.Header.Get("Authorization")
		return nil, errors.New("stop")
	})}
	_, _ = d.Run(context.Background(), llm.Request{Prompt: "p"})
	if gotURL != "api.anthropic.com" || gotAuth != "" {
		t.Fatalf("host %q auth %q", gotURL, gotAuth)
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestOpenRouterToolUseRoundTrip(t *testing.T) {
	turn := `{"id":"gen-2","model":"anthropic/claude-sonnet-5.5","stop_reason":"tool_use","usage":{"input_tokens":5,"output_tokens":6},"content":[
{"type":"thinking","thinking":"hm","signature":"sig"},{"type":"tool_use","id":"toolu_1","name":"read","input":{"file":"a"}}]}`
	tools := []llm.ToolDef{{Name: "read", Description: "reads", Schema: json.RawMessage(`{"type":"object"}`)}}
	res, err := serveGateway(t, 200, turn, nil).Run(context.Background(), llm.Request{Prompt: "go", Tools: tools})
	if err != nil || len(res.Calls) != 1 || res.Calls[0].ID != "toolu_1" {
		t.Fatalf("%+v, %v", res, err)
	}
	var req map[string]any
	_, err = serveGateway(t, 200, `{"stop_reason":"end_turn","usage":{"input_tokens":1},"content":[{"type":"text","text":"done"}]}`, &req).Run(context.Background(), llm.Request{
		Prompt: "go", Tools: tools,
		History: []llm.Round{{State: res.State, Results: []llm.ToolResult{{CallID: "toolu_1", Content: "A"}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	msgs := req["messages"].([]any)
	blocks := msgs[1].(map[string]any)["content"].([]any)
	if len(msgs) != 3 || blocks[0].(map[string]any)["type"] != "thinking" || blocks[0].(map[string]any)["signature"] != "sig" {
		t.Fatalf("assistant turn not replayed: %v", msgs)
	}
}

func TestOpenRouterCostAndBYOK(t *testing.T) {
	ok := func(usage string) llm.Usage {
		t.Helper()
		body := `{"stop_reason":"end_turn","usage":` + usage + `,"content":[{"type":"text","text":"x"}]}`
		got, err := serveGateway(t, 200, body, nil).Run(context.Background(), llm.Request{Prompt: "p"})
		if err != nil {
			t.Fatal(err)
		}
		return got.Usage
	}
	if u := ok(`{"input_tokens":1,"output_tokens":1,"cost":null}`); u.ReportedCost != nil || u.CostUnit != "" {
		t.Fatalf("null cost: %+v", u)
	}
	if u := ok(`{"input_tokens":1,"output_tokens":1}`); u.ReportedCost != nil || u.CostUnit != "" {
		t.Fatalf("absent cost: %+v", u)
	}
	// BYOK: the provider bills the user's own key; the reported cost is kept
	// as stated, and BYOK is recorded.
	u := ok(`{"input_tokens":1,"output_tokens":1,"cost":0,"is_byok":true}`)
	if u.BYOK == nil || !*u.BYOK || u.ReportedCost == nil || u.CostUnit != llm.CostUnitCredits {
		t.Fatalf("byok: %+v", u)
	}
}

func TestOpenRouterErrorResponses(t *testing.T) {
	// An error envelope with usage still returns the usage and served facts.
	body := `{"id":"gen-3","model":"m","provider":"P","error":{"message":"upstream failed"},"usage":{"input_tokens":4,"output_tokens":0,"cost":0.002}}`
	got, err := serveGateway(t, 200, body, nil).Run(context.Background(), llm.Request{Prompt: "p"})
	if err == nil || !strings.Contains(err.Error(), "openrouter: upstream failed") {
		t.Fatalf("err = %v", err)
	}
	if c, ok := got.Usage.TrustedCost(); !ok || c != 0.002 || (got.Usage.InputTokens == nil || *got.Usage.InputTokens != 4) || got.Served.Provider != "P" {
		t.Fatalf("got %+v", got)
	}
	// HTTP errors name the provider and are classified as usual.
	_, err = serveGateway(t, 429, `{"type":"error","error":{"type":"rate_limit_error","message":"slow"}}`, nil).Run(context.Background(), llm.Request{Prompt: "p"})
	var se *llm.StatusError
	if !errors.As(err, &se) || se.Provider != "openrouter" || !se.Retryable() {
		t.Fatalf("err = %v", err)
	}
}
