//go:build unix

package model

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/rustyeddy/agency/internal/journal"
	"github.com/rustyeddy/agency/internal/llm/claude"
	"github.com/rustyeddy/agency/internal/tool"
	"github.com/rustyeddy/agency/internal/workflow"
)

// TestToolWorkflowEndToEnd runs the tool-use example through the real engine,
// model runtime, Claude adapter (against a local stub), command tool and
// journal. No network and no model are involved.
func TestToolWorkflowEndToEnd(t *testing.T) {
	c, err := workflow.Load("../../examples/tool-use/workflow.json")
	if err != nil {
		t.Fatal(err)
	}
	var bodies []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(b))
		if len(bodies) == 1 {
			_, _ = w.Write([]byte(`{"stop_reason":"tool_use","usage":{"input_tokens":10,"output_tokens":5},"content":[
{"type":"tool_use","id":"toolu_1","name":"read-note","input":{"file":"release-notes.txt"}},
{"type":"tool_use","id":"toolu_2","name":"read-note","input":{"file":"../../../etc/passwd"}}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"stop_reason":"end_turn","usage":{"input_tokens":20,"output_tokens":5},"content":[{"type":"text","text":"{\"status\":\"ready\",\"reason\":\"consistent\",\"findings\":[]}"}]}`))
	}))
	defer server.Close()

	rt, err := New(c, func(string) string { return "test-key" })
	if err != nil {
		t.Fatal(err)
	}
	a := claude.New("test-key", "m")
	a.Endpoint = server.URL
	for role, e := range rt.roles {
		e.agent = a
		rt.roles[role] = e
	}
	j, err := journal.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	rt.Journal = j
	t.Setenv("ANTHROPIC_API_KEY", "must-not-reach-the-tool")
	tools, err := tool.Build(c, os.LookupEnv)
	if err != nil {
		t.Fatal(err)
	}
	e, err := workflow.New(c, rt, tools, "research")
	if err != nil {
		t.Fatal(err)
	}
	e.WithObserver(journal.NewObserver(j))
	run, err := e.Run(context.Background(), "check", "check the notes")
	if err != nil || run.Status != "succeeded" {
		t.Fatalf("%+v, %v", run, err)
	}
	if len(bodies) != 2 || !strings.Contains(bodies[0], `"input_schema"`) || !strings.Contains(bodies[1], `"tool_use_id":"toolu_1"`) ||
		!strings.Contains(bodies[1], "UTF-8 by default") || !strings.Contains(bodies[1], "untrusted evidence") || !strings.Contains(bodies[1], `"is_error":true`) {
		t.Fatalf("requests = %q", bodies)
	}
	status := func(n string) string {
		rec, err := j.Latest("tool_call", run.ID+"/checker/tool-"+n)
		if err != nil {
			t.Fatal(err)
		}
		var p struct{ Status string }
		_ = json.Unmarshal(rec.Payload, &p)
		return p.Status
	}
	if status("1") != "ok" || status("2") != "refused" {
		t.Fatalf("statuses %s %s", status("1"), status("2"))
	}
}
