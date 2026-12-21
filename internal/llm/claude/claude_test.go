package claude

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/rustyeddy/agency/internal/llm"
)

// serve returns a client-ready Agent backed by a server that replies with body
// and records the decoded request.
func serve(t *testing.T, status int, body string, got *map[string]any) *Agent {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.Header.Get("x-api-key") != "test" || r.Header.Get("anthropic-version") == "" || r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("unexpected request: %s %v", r.Method, r.Header)
		}
		if got != nil {
			if err := json.NewDecoder(r.Body).Decode(got); err != nil {
				t.Errorf("request body: %v", err)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	a := New("test", "test-model")
	a.Endpoint, a.Client = server.URL, server.Client()
	return a
}

func TestRunSendsRequestAndReturnsText(t *testing.T) {
	var req map[string]any
	a := serve(t, 200, `{"stop_reason":"end_turn","usage":{"input_tokens":11,"output_tokens":7},"content":[{"type":"text","text":"research"},{"type":"text","text":"result"}]}`, &req)
	a.MaxTokens = 77
	got, err := a.Run(context.Background(), llm.Request{Instructions: "analyst", Prompt: "evaluate"})
	if err != nil || got.Text != "research\nresult" || (got.Usage.InputTokens == nil || *got.Usage.InputTokens != 11) || (got.Usage.OutputTokens == nil || *got.Usage.OutputTokens != 7) {
		t.Fatalf("Run = %+v, %v", got, err)
	}
	msgs, _ := req["messages"].([]any)
	if req["model"] != "test-model" || req["system"] != "analyst" || req["max_tokens"] != float64(77) || len(msgs) != 1 {
		t.Fatalf("request = %v", req)
	}
	if m := msgs[0].(map[string]any); m["role"] != "user" || m["content"] != "evaluate" {
		t.Fatalf("message = %v", m)
	}
}

func TestRunFailsClosed(t *testing.T) {
	text := `"content":[{"type":"text","text":"partial"}]`
	for name, tc := range map[string]struct {
		status int
		body   string
		want   string
	}{
		"max_tokens":     {200, `{"stop_reason":"max_tokens",` + text + `}`, `incomplete response: stop_reason "max_tokens"`},
		"refusal":        {200, `{"stop_reason":"refusal",` + text + `}`, `stop_reason "refusal"`},
		"missing reason": {200, `{` + text + `}`, "missing stop_reason"},
		"no text":        {200, `{"stop_reason":"end_turn","content":[]}`, "no text"},
		"malformed":      {200, `{"stop_reason":`, "decode"},
		"error envelope": {200, `{"error":{"message":"overloaded"}}`, "claude: overloaded"},
		"http error":     {503, `unavailable`, "HTTP 503"},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := serve(t, tc.status, tc.body, nil).Run(context.Background(), llm.Request{Prompt: "test"})
			if err == nil || !strings.Contains(err.Error(), tc.want) || got.Text != "" {
				t.Fatalf("got %+v, %v; want error containing %q", got, err, tc.want)
			}
		})
	}
}

func TestRunHonorsContextCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := serve(t, 200, `{}`, nil).Run(ctx, llm.Request{Prompt: "test"})
	if err == nil || !strings.Contains(err.Error(), "context canceled") {
		t.Fatalf("err = %v", err)
	}
}

func TestRequiresKeyAndModel(t *testing.T) {
	if _, err := New("", "m").Run(context.Background(), llm.Request{}); err == nil {
		t.Fatal("expected error for missing key")
	}
	if _, err := New("k", "").Run(context.Background(), llm.Request{}); err == nil {
		t.Fatal("expected error for missing model")
	}
}

// A response that was decoded but refused is still billed, so its usage comes
// back with the error; a refusal without usage returns none.
func TestRunReturnsUsageOfRefusedResponses(t *testing.T) {
	use := `"usage":{"input_tokens":11,"output_tokens":7}`
	text := `"content":[{"type":"text","text":"partial"}]`
	tool := `"content":[{"type":"tool_use","id":"","name":"x","input":{}}]`
	for name, body := range map[string]string{
		"max_tokens":    `{"stop_reason":"max_tokens",` + use + `,` + text + `}`,
		"refusal":       `{"stop_reason":"refusal",` + use + `,` + text + `}`,
		"pause":         `{"stop_reason":"pause_turn",` + use + `,` + text + `}`,
		"missing":       `{` + use + `,` + text + `}`,
		"no text":       `{"stop_reason":"end_turn",` + use + `,"content":[]}`,
		"bad tool call": `{"stop_reason":"tool_use",` + use + `,` + tool + `}`,
		"no tool block": `{"stop_reason":"tool_use",` + use + `,` + text + `}`,
		"stray tool":    `{"stop_reason":"end_turn",` + use + `,"content":[{"type":"tool_use","id":"a","name":"x","input":{}}]}`,
		"bad content":   `{"stop_reason":"end_turn",` + use + `,"content":{}}`,
		"api error":     `{"error":{"message":"overloaded"},` + use + `}`,
	} {
		t.Run(name, func(t *testing.T) {
			got, err := serve(t, 200, body, nil).Run(context.Background(), llm.Request{Prompt: "test"})
			if err == nil || got.Text != "" || got.Calls != nil || !reflect.DeepEqual(got.Usage, llm.Usage{InputTokens: llm.Count(11), OutputTokens: llm.Count(7)}) {
				t.Fatalf("got %+v, %v", got, err)
			}
		})
	}
	t.Run("without usage", func(t *testing.T) {
		got, err := serve(t, 200, `{"stop_reason":"max_tokens",`+text+`}`, nil).Run(context.Background(), llm.Request{Prompt: "test"})
		if err == nil || got.Usage.Reported() {
			t.Fatalf("got %+v, %v", got, err)
		}
	})
}
