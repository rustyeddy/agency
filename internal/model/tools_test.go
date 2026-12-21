package model

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/rustyeddy/agency/internal/journal"
	"github.com/rustyeddy/agency/internal/llm"
	"github.com/rustyeddy/agency/internal/workflow"
)

// script replies with each step in turn; a step is a response or an error.
type step struct {
	res llm.Response
	err error
}

func script(steps ...step) *fakeAgent {
	i := 0
	return &fakeAgent{run: func(context.Context, llm.Request) (llm.Response, error) {
		s := steps[min(i, len(steps)-1)]
		i++
		if !s.res.Usage.Reported() && s.err == nil {
			s.res.Usage = llm.Usage{InputTokens: llm.Count(100), OutputTokens: llm.Count(50)}
		}
		return s.res, s.err
	}}
}

func asks(ids ...string) step {
	var calls []llm.ToolCall
	for _, id := range ids {
		calls = append(calls, llm.ToolCall{ID: id, Name: "read", Input: json.RawMessage(`{"file":"a"}`)})
	}
	return step{res: llm.Response{Calls: calls, State: json.RawMessage(`[{"state":"` + strings.Join(ids, ",") + `"}]`)}}
}

func final() step { return step{res: llm.Response{Text: goodJSON}} }

func toolTask() workflow.Task {
	t := task("R")
	t.Agent.Tools = []string{"read"}
	return t
}

func toolRT(t *testing.T, a llm.Agent) (*Runtime, journal.Journal) {
	t.Helper()
	j, err := journal.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r := runtimeWith("R", a)
	r.Journal = j
	r.tools = map[string]llm.ToolDef{"read": {Name: "read", Description: "reads", Schema: json.RawMessage(`{"type":"object"}`)},
		"other": {Name: "other"}}
	return r, j
}

func toolRecord_(t *testing.T, j journal.Journal, n int) map[string]any {
	t.Helper()
	rec, err := j.Latest("tool_call", fmt.Sprintf("run1/analyst/tool-%d", n))
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(rec.Payload, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestToolLoopRunsToolsAndJournalsThem(t *testing.T) {
	a := script(asks("c1", "c2"), final())
	r, j := toolRT(t, a)
	var got []string
	callTool := func(_ context.Context, id string, in json.RawMessage) (json.RawMessage, error) {
		got = append(got, id+string(in))
		if len(got) == 2 {
			return json.RawMessage(`{"exit_code":3,"stdout":"x","stdout_truncated":true}`), errors.New("command exited with status 3")
		}
		return json.RawMessage(`{"exit_code":0,"stdout":"hi"}`), nil
	}
	out, err := r.Execute(context.Background(), toolTask(), callTool)
	if err != nil || !strings.Contains(out, `"ready"`) {
		t.Fatalf("%s, %v", out, err)
	}
	if len(got) != 2 || got[0] != `read{"file":"a"}` {
		t.Fatalf("tool calls = %v", got)
	}
	first, second := a.reqs[0], a.reqs[1]
	if len(first.Tools) != 1 || first.Tools[0].Name != "read" || len(first.History) != 0 || !strings.Contains(first.Instructions, "untrusted evidence") {
		t.Fatalf("first request = %+v", first)
	}
	h := second.History
	if len(h) != 1 || string(h[0].State) != `[{"state":"c1,c2"}]` || len(h[0].Results) != 2 || h[0].Results[0].CallID != "c1" || h[0].Results[1].CallID != "c2" {
		t.Fatalf("history = %+v", h)
	}
	if res := h[0].Results[0]; res.IsError || !strings.Contains(res.Content, "untrusted evidence") || !strings.Contains(res.Content, `"hi"`) {
		t.Fatalf("result 1 = %+v", res)
	}
	if res := h[0].Results[1]; !res.IsError || !strings.Contains(res.Content, "status 3") || !strings.Contains(res.Content, `"stdout":"x"`) {
		t.Fatalf("result 2 = %+v", res)
	}
	m1, m2 := toolRecord_(t, j, 1), toolRecord_(t, j, 2)
	if m1["status"] != "ok" || m1["tool"] != "read" || m1["model_call"] != float64(1) || m1["call_id"] != "c1" || m1["exit_code"] != float64(0) ||
		len(m1["output_sha256"].(string)) != 64 || m1["output_bytes"] != float64(len(`{"exit_code":0,"stdout":"hi"}`)) || m1["arguments"].(map[string]any)["file"] != "a" || m1["duration_ms"] == nil {
		t.Fatalf("record 1 = %v", m1)
	}
	if m2["status"] != "failed" || m2["exit_code"] != float64(3) || m2["truncated"] != true || !strings.Contains(m2["error"].(string), "status 3") {
		t.Fatalf("record 2 = %v", m2)
	}
	if ids, _ := j.List("model_call"); len(ids) != 2 {
		t.Fatalf("model calls = %v", ids)
	}
}

func TestOnlyDeclaredToolsAreOffered(t *testing.T) {
	a := script(final())
	r, _ := toolRT(t, a)
	tk := task("R") // Declares no tools.
	if _, err := r.Execute(context.Background(), tk, nil); err != nil {
		t.Fatal(err)
	}
	if len(a.reqs[0].Tools) != 0 || strings.Contains(a.reqs[0].Instructions, "Tool output") {
		t.Fatalf("request = %+v", a.reqs[0])
	}
}

func TestRefusedCallsAreRecordedAndReturnedAsErrors(t *testing.T) {
	a := script(asks("c1"), final())
	r, j := toolRT(t, a)
	refuse := func(context.Context, string, json.RawMessage) (json.RawMessage, error) {
		return nil, fmt.Errorf("%w: not allowed", workflow.ErrToolRefused)
	}
	if _, err := r.Execute(context.Background(), toolTask(), refuse); err != nil {
		t.Fatal(err)
	}
	if res := a.reqs[1].History[0].Results[0]; !res.IsError || !strings.Contains(res.Content, "not allowed") {
		t.Fatalf("result = %+v", res)
	}
	if m := toolRecord_(t, j, 1); m["status"] != "refused" || m["output_bytes"] != float64(0) {
		t.Fatalf("record = %v", m)
	}
}

func TestRefusalsCountTowardTheToolCallCap(t *testing.T) {
	a := script(asks("c1"), asks("c2"), asks("c3"), asks("c4"), final())
	r, j := toolRT(t, a)
	r.limits.MaxToolCallsPerRun = 2
	var n atomic.Int32
	refuse := func(context.Context, string, json.RawMessage) (json.RawMessage, error) {
		n.Add(1)
		return nil, fmt.Errorf("%w: no", workflow.ErrToolRefused)
	}
	_, err := r.Execute(context.Background(), toolTask(), refuse)
	if !errors.Is(err, ErrBudgetExceeded) || n.Load() != 2 || len(a.reqs) != 3 {
		t.Fatalf("err=%v calls=%d requests=%d", err, n.Load(), len(a.reqs))
	}
	if ids, _ := j.List("tool_call"); len(ids) != 2 {
		t.Fatalf("records = %v", ids)
	}
}

func TestBatchOverTheCapRunsNothing(t *testing.T) {
	r, _ := toolRT(t, script(asks("c1", "c2", "c3")))
	r.limits.MaxToolCallsPerRun = 2
	var n int
	_, err := r.Execute(context.Background(), toolTask(), func(context.Context, string, json.RawMessage) (json.RawMessage, error) { n++; return nil, nil })
	if !errors.Is(err, ErrBudgetExceeded) || n != 0 {
		t.Fatalf("err=%v ran=%d", err, n)
	}
}

func TestLoopModelCallsCountTowardTheCallLimit(t *testing.T) {
	a := script(asks("c1"), asks("c2"), asks("c3"), final())
	r, _ := toolRT(t, a)
	r.limits.MaxCallsPerRun = 2
	_, err := r.Execute(context.Background(), toolTask(), func(context.Context, string, json.RawMessage) (json.RawMessage, error) {
		return json.RawMessage(`{}`), nil
	})
	if !errors.Is(err, ErrBudgetExceeded) || len(a.reqs) != 2 {
		t.Fatalf("err=%v requests=%d", err, len(a.reqs))
	}
}

func TestLoopTokensCountTowardTheTokenLimit(t *testing.T) {
	a := script(asks("c1"), asks("c2"), final())
	r, _ := toolRT(t, a)
	r.limits.MaxTokensPerRun = 250 // 150 per call: the third call is refused.
	_, err := r.Execute(context.Background(), toolTask(), func(context.Context, string, json.RawMessage) (json.RawMessage, error) {
		return json.RawMessage(`{}`), nil
	})
	if !errors.Is(err, ErrBudgetExceeded) {
		t.Fatalf("err=%v", err)
	}
}

func TestRetryNeverReexecutesATool(t *testing.T) {
	busy := &llm.StatusError{Provider: "claude", Status: 503, Body: "busy"}
	a := script(asks("c1"), step{err: busy}, step{err: busy}, final())
	r, _ := toolRT(t, a)
	r.roles["R"] = entry{agent: a, timeout: r.roles["R"].timeout, retries: 2}
	var n int
	if _, err := r.Execute(context.Background(), toolTask(), func(context.Context, string, json.RawMessage) (json.RawMessage, error) {
		n++
		return json.RawMessage(`{}`), nil
	}); err != nil {
		t.Fatal(err)
	}
	if n != 1 || len(a.reqs) != 4 {
		t.Fatalf("tool ran %d times over %d requests", n, len(a.reqs))
	}
}

type failKind struct {
	journal.Journal
	kind string
}

func (f failKind) Append(rec journal.Record) error {
	if rec.Kind == f.kind {
		return errors.New("disk full")
	}
	return f.Journal.Append(rec)
}

func TestToolJournalFailureEndsTheRun(t *testing.T) {
	a := script(asks("c1"), final())
	r, j := toolRT(t, a)
	r.Journal = failKind{j, "tool_call"}
	_, err := r.Execute(context.Background(), toolTask(), func(context.Context, string, json.RawMessage) (json.RawMessage, error) {
		return json.RawMessage(`{}`), nil
	})
	if err == nil || !strings.Contains(err.Error(), "disk full") || len(a.reqs) != 1 {
		t.Fatalf("err=%v requests=%d", err, len(a.reqs))
	}
}

func TestCancellationDuringAToolEndsTheRun(t *testing.T) {
	a := script(asks("c1", "c2"), final())
	r, j := toolRT(t, a)
	ctx, cancel := context.WithCancel(context.Background())
	var n int
	_, err := r.Execute(ctx, toolTask(), func(ctx context.Context, _ string, _ json.RawMessage) (json.RawMessage, error) {
		n++
		cancel()
		return nil, ctx.Err()
	})
	if !errors.Is(err, context.Canceled) || n != 1 || len(a.reqs) != 1 {
		t.Fatalf("err=%v ran=%d requests=%d", err, n, len(a.reqs))
	}
	if m := toolRecord_(t, j, 1); m["status"] != "canceled" {
		t.Fatalf("record = %v", m)
	}
}

func TestAgentWithoutCommandToolIsRejectedAtStartup(t *testing.T) {
	c := workflow.Config{Authority: "a", LLM: &workflow.LLM{Provider: "claude", Model: "m"},
		Agents: []workflow.Agent{{ID: "a", Role: "R", Tools: []string{"t"}}}, Tools: []workflow.Tool{{ID: "t", Description: "d"}}}
	_, err := New(c, func(string) string { return "k" })
	if err == nil || !strings.Contains(err.Error(), "has no command") {
		t.Fatalf("err = %v", err)
	}
}
