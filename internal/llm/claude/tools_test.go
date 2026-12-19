package claude

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/rustyeddy/agency/internal/llm"
)

const toolTurn = `{"stop_reason":"tool_use","usage":{"input_tokens":5,"output_tokens":6},"content":[
{"type":"thinking","thinking":"hm","signature":"sig"},
{"type":"text","text":"let me look"},
{"type":"tool_use","id":"toolu_1","name":"read","input":{"file":"a"}},
{"type":"tool_use","id":"toolu_2","name":"read","input":{"file":"b"}}]}`

func TestToolUseRoundTrip(t *testing.T) {
	var req map[string]any
	schema := json.RawMessage(`{"type":"object","properties":{"file":{"type":"string"}}}`)
	tools := []llm.ToolDef{{Name: "read", Description: "reads", Schema: schema}}
	res, err := serve(t, 200, toolTurn, &req).Run(context.Background(), llm.Request{Prompt: "go", Tools: tools})
	if err != nil || len(res.Calls) != 2 || res.Text != "" || res.Calls[1].ID != "toolu_2" || res.Calls[0].Name != "read" || string(res.Calls[0].Input) != `{"file":"a"}` {
		t.Fatalf("%+v, %v", res, err)
	}
	ts, _ := req["tools"].([]any)
	if len(ts) != 1 || ts[0].(map[string]any)["name"] != "read" || ts[0].(map[string]any)["input_schema"] == nil {
		t.Fatalf("tools = %v", req["tools"])
	}
	// Replay: the assistant turn comes back byte for byte (thinking block
	// included), followed by one user message holding every result.
	var req2 map[string]any
	_, err = serve(t, 200, `{"stop_reason":"end_turn","usage":{"input_tokens":1},"content":[{"type":"text","text":"done"}]}`, &req2).Run(context.Background(), llm.Request{
		Prompt: "go", Tools: tools,
		History: []llm.Round{{State: res.State, Results: []llm.ToolResult{{CallID: "toolu_1", Content: "A"}, {CallID: "toolu_2", Content: "refused", IsError: true}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	msgs := req2["messages"].([]any)
	if len(msgs) != 3 {
		t.Fatalf("messages = %v", msgs)
	}
	got, _ := json.Marshal(msgs[1].(map[string]any)["content"])
	var want any
	_ = json.Unmarshal(res.State, &want)
	wantJSON, _ := json.Marshal(want)
	if msgs[1].(map[string]any)["role"] != "assistant" || string(got) != string(wantJSON) || !strings.Contains(string(got), `"signature":"sig"`) {
		t.Fatalf("assistant turn = %s", got)
	}
	results := msgs[2].(map[string]any)["content"].([]any)
	r0, r1 := results[0].(map[string]any), results[1].(map[string]any)
	if msgs[2].(map[string]any)["role"] != "user" || r0["type"] != "tool_result" || r0["tool_use_id"] != "toolu_1" || r0["is_error"] != nil || r1["tool_use_id"] != "toolu_2" || r1["is_error"] != true {
		t.Fatalf("results = %v", results)
	}
}

func TestToolUseFailsClosed(t *testing.T) {
	use := `{"type":"tool_use","id":"t1","name":"read","input":{}}`
	for name, tc := range map[string]struct{ body, want string }{
		"stop without block": {`{"stop_reason":"tool_use","content":[{"type":"text","text":"x"}]}`, "without a tool_use block"},
		"block with end":     {`{"stop_reason":"end_turn","content":[` + use + `]}`, "did not stop for tool use"},
		"truncated":          {`{"stop_reason":"max_tokens","content":[` + use + `]}`, "incomplete response"},
		"pause":              {`{"stop_reason":"pause_turn","content":[` + use + `]}`, "incomplete response"},
		"duplicate id":       {`{"stop_reason":"tool_use","content":[` + use + `,` + use + `]}`, "duplicate tool call id"},
		"no id":              {`{"stop_reason":"tool_use","content":[{"type":"tool_use","name":"read","input":{}}]}`, "without id or name"},
	} {
		t.Run(name, func(t *testing.T) {
			res, err := serve(t, 200, tc.body, nil).Run(context.Background(), llm.Request{Prompt: "p"})
			if err == nil || !strings.Contains(err.Error(), tc.want) || len(res.Calls) != 0 {
				t.Fatalf("%+v, %v; want %q", res, err, tc.want)
			}
		})
	}
}
