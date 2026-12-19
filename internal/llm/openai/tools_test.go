package openai

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/rustyeddy/agency/internal/llm"
)

func serveBody(t *testing.T, body string, got *map[string]any) *Agent {
	t.Helper()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got != nil {
			_ = json.NewDecoder(r.Body).Decode(got)
		}
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(s.Close)
	a := New("k", "m")
	a.Endpoint, a.Client = s.URL, s.Client()
	return a
}

const toolTurn = `{"status":"completed","usage":{"input_tokens":5,"output_tokens":6},"output":[
{"type":"reasoning","id":"rs_1","summary":[]},
{"type":"function_call","id":"fc_1","call_id":"call_1","name":"read","arguments":"{\"file\":\"a\"}"},
{"type":"function_call","id":"fc_2","call_id":"call_2","name":"read","arguments":""}]}`

func TestFunctionCallRoundTrip(t *testing.T) {
	var req map[string]any
	tools := []llm.ToolDef{{Name: "read", Description: "reads", Schema: json.RawMessage(`{"type":"object"}`)}}
	res, err := serveBody(t, toolTurn, &req).Run(context.Background(), llm.Request{Prompt: "go", Tools: tools})
	if err != nil || len(res.Calls) != 2 || res.Calls[0].ID != "call_1" || string(res.Calls[0].Input) != `{"file":"a"}` || string(res.Calls[1].Input) != `{}` {
		t.Fatalf("%+v, %v", res, err)
	}
	ts := req["tools"].([]any)[0].(map[string]any)
	if req["input"] != "go" || ts["type"] != "function" || ts["name"] != "read" || ts["parameters"] == nil {
		t.Fatalf("request = %v", req)
	}
	var req2 map[string]any
	_, err = serveBody(t, `{"status":"completed","usage":{"input_tokens":1},"output":[{"content":[{"type":"output_text","text":"done"}]}]}`, &req2).Run(context.Background(), llm.Request{
		Prompt: "go", Tools: tools,
		History: []llm.Round{{State: res.State, Results: []llm.ToolResult{{CallID: "call_1", Content: "A"}, {CallID: "call_2", Content: "error: refused", IsError: true}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	items := req2["input"].([]any)
	// user prompt, reasoning item, two calls replayed as received, two outputs.
	if len(items) != 6 {
		t.Fatalf("input = %v", items)
	}
	if items[1].(map[string]any)["type"] != "reasoning" || items[1].(map[string]any)["id"] != "rs_1" || items[2].(map[string]any)["call_id"] != "call_1" {
		t.Fatalf("replay = %v", items)
	}
	if o := items[5].(map[string]any); o["type"] != "function_call_output" || o["call_id"] != "call_2" || o["output"] != "error: refused" {
		t.Fatalf("output = %v", o)
	}
}

func TestFunctionCallFailsClosed(t *testing.T) {
	call := `{"type":"function_call","call_id":"c","name":"read","arguments":"{}"}`
	for name, tc := range map[string]struct{ body, want string }{
		"incomplete": {`{"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"output":[` + call + `]}`, "incomplete response"},
		"duplicate":  {`{"status":"completed","output":[` + call + `,` + call + `]}`, "duplicate tool call id"},
		"bad json":   {`{"status":"completed","output":[{"type":"function_call","call_id":"c","name":"r","arguments":"{nope"}]}`, "invalid arguments"},
		"no call id": {`{"status":"completed","output":[{"type":"function_call","name":"r","arguments":"{}"}]}`, "without id or name"},
	} {
		t.Run(name, func(t *testing.T) {
			res, err := serveBody(t, tc.body, nil).Run(context.Background(), llm.Request{Prompt: "p"})
			if err == nil || !strings.Contains(err.Error(), tc.want) || len(res.Calls) != 0 {
				t.Fatalf("%+v, %v; want %q", res, err, tc.want)
			}
		})
	}
}
