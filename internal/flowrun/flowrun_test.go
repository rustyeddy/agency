package flowrun

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/rustyeddy/agency/internal/catalog"
	"github.com/rustyeddy/agency/internal/journal"
	"github.com/rustyeddy/agency/internal/llm/claude"
	"github.com/rustyeddy/agency/internal/model"
	"github.com/rustyeddy/agency/internal/workflow"
)

const apiLLM = `{"provider": "claude", "model": "m"}`

const reviewStates = `{
 "drafting": {"do": {"agent": "writer"}, "on": {"ready": "reviewing"}, "max_visits": 3, "exhausted": "gave-up"},
 "reviewing": {"do": {"agent": "reviewer"}, "on": {"passed": "approval", "rejected": "drafting"}},
 "approval": {"do": {"approval": "publish"}, "on": {"changes": "drafting", "granted": "done"}},
 "done": {"end": true},
 "gave-up": {"end": true}
}`

const skillText = "Write it well."

func write(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o755); err != nil {
		t.Fatal(err)
	}
}

// spec is the catalog of a test: the workflow "w" over the writer and reviewer.
type spec struct {
	states                     string // Defaults to reviewStates.
	llm                        string // Defaults to apiLLM.
	extra                      string // More fields of the operator's file.
	writerTools, reviewerTools []string
}

func load(t *testing.T, s spec) catalog.Catalog {
	t.Helper()
	if s.states == "" {
		s.states = reviewStates
	}
	if s.llm == "" {
		s.llm = apiLLM
	}
	root := t.TempDir()
	agents := map[string]any{
		"writer":   map[string]any{"role": "Writer", "instructions": "WRITER-INSTRUCTIONS", "skills": []string{"s"}, "tools": s.writerTools},
		"reviewer": map[string]any{"role": "Reviewer", "instructions": "REVIEWER-INSTRUCTIONS", "tools": s.reviewerTools},
	}
	// Only the agents the states name may be declared.
	for name := range agents {
		if !strings.Contains(s.states, `"agent": "`+name+`"`) {
			delete(agents, name)
		}
	}
	list, err := json.Marshal(agents)
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(root, "w", "workflow.json"), fmt.Sprintf(
		`{"workflow": {"id": "w", "version": "7", "initial": "drafting", "states": %s}, "agents": %s}`, s.states, list))
	write(t, filepath.Join(root, "w", "skills", "s", "SKILL.md"), "---\nname: s\ndescription: A skill.\n---\n"+skillText+"\n")
	write(t, filepath.Join(root, "agency.json"),
		`{"version": 1, "authority": "Read only.", "llm": `+s.llm+`, "workflows": ["w"]`+s.extra+`}`)
	c, err := catalog.Load(filepath.Join(root, "agency.json"))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// sent is one request a model got.
type sent struct{ system, prompt, body string }

// models is a local Messages API that answers from a function.
type models struct {
	mu    sync.Mutex
	sent  []sent
	reply func(n int, r *http.Request) string // The text of the n-th answer, from 0.
	url   string
}

func newModels(t *testing.T, replies ...string) *models {
	t.Helper()
	t.Setenv("ANTHROPIC_API_KEY", "test-key")
	m := &models{reply: func(n int, _ *http.Request) string { return replies[min(n, len(replies)-1)] }}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req struct {
			System   string
			Messages []struct{ Content any }
		}
		_ = json.Unmarshal(body, &req)
		m.mu.Lock()
		n := len(m.sent)
		prompt, _ := req.Messages[0].Content.(string)
		m.sent = append(m.sent, sent{req.System, prompt, string(body)})
		m.mu.Unlock()
		text := m.reply(n, r)
		content := []any{map[string]any{"type": "text", "text": text}}
		stop := "end_turn"
		if tool, ok := strings.CutPrefix(text, "TOOL "); ok {
			content = []any{map[string]any{"type": "tool_use", "id": "t1", "name": tool, "input": map[string]any{}}}
			stop = "tool_use"
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"stop_reason": stop, "content": content,
			"usage": map[string]int{"input_tokens": 1, "output_tokens": 1}})
	}))
	t.Cleanup(server.Close)
	m.url = server.URL
	return m
}

// hook points the API providers of a run at m.
func (m *models) hook(r *model.Runtime) {
	for _, role := range []string{"Writer", "Reviewer"} {
		for _, fallback := range []bool{false, true} {
			if a, ok := r.AgentFor(role, fallback).(*claude.Agent); ok {
				a.Endpoint = m.url
			}
		}
	}
}

func (m *models) calls() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.sent)
}

func answer(outcome, reason, output string) string {
	b, _ := json.Marshal(model.Answer{Outcome: outcome, Reason: reason, Output: output})
	return string(b)
}

// options run "w" against m, with a new journal and no input.
func options(t *testing.T, c catalog.Catalog, m *models) Options {
	t.Helper()
	return Options{Catalog: c, Workflow: "w", Journal: filepath.Join(t.TempDir(), "journal"), onRuntime: m.hook,
		Approve: decide("granted")}
}

// decide gives the outcomes in turn.
func decide(outcomes ...string) func(context.Context, Approval) (Decision, error) {
	n := 0
	return func(context.Context, Approval) (Decision, error) {
		n++
		return Decision{Outcome: outcomes[min(n-1, len(outcomes)-1)], Reason: fmt.Sprintf("because %d", n)}, nil
	}
}

func payload(t *testing.T, dir, kind, id string, revision int) map[string]any {
	t.Helper()
	j, err := journal.OpenReadOnly(dir)
	if err != nil {
		t.Fatal(err)
	}
	r, err := j.Get(kind, id, revision)
	if err != nil {
		t.Fatal(err)
	}
	var p map[string]any
	if err := json.Unmarshal(r.Payload, &p); err != nil {
		t.Fatal(err)
	}
	return p
}

func records(t *testing.T, dir, kind string) []string {
	t.Helper()
	j, err := journal.OpenReadOnly(dir)
	if err != nil {
		t.Fatal(err)
	}
	ids, err := j.List(kind)
	if err != nil {
		t.Fatal(err)
	}
	return ids
}

func TestRunReviewAndApproval(t *testing.T) {
	c := load(t, spec{})
	m := newModels(t,
		answer("ready", "first", "DRAFT-ONE"), answer("rejected", "too thin", ""),
		answer("ready", "second", "DRAFT-TWO"), answer("passed", "good", ""),
		answer("ready", "third", "DRAFT-<THREE>"), answer("passed", "fine", ""))
	o := options(t, c, m)
	o.Input = json.RawMessage(`"the topic"`)
	var approvals []Approval
	choose := decide("changes", "granted")
	o.Approve = func(ctx context.Context, a Approval) (Decision, error) {
		approvals = append(approvals, a)
		return choose(ctx, a)
	}
	var events []Event
	o.Progress = func(e Event) { events = append(events, e) }

	res, err := Run(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	if res.RunID == "" || res.Workflow != "w" || res.Version != "7" || res.Status != "finished" || res.FinalState != "done" || res.Steps != 8 || res.Error != "" {
		t.Fatalf("result = %+v", res)
	}
	states := []string{"drafting", "reviewing", "drafting", "reviewing", "approval", "drafting", "reviewing", "approval"}
	outcomes := []string{"ready", "rejected", "ready", "passed", "changes", "ready", "passed", "granted"}
	if got := records(t, o.Journal, "step"); len(got) != len(states) {
		t.Fatalf("step records = %v", got)
	}
	// The reason and content of each step, as the models and operator gave them.
	reasons := []string{"first", "too thin", "second", "good", "because 1", "third", "fine", "because 2"}
	contents := []string{"DRAFT-ONE", "", "DRAFT-TWO", "", "", "DRAFT-<THREE>", "", ""}
	sum := sha256.Sum256([]byte(skillText))
	for i, state := range states {
		p := payload(t, o.Journal, "step", fmt.Sprintf("%s/step-%d", res.RunID, i+1), 1)
		if p["run_id"] != res.RunID || p["step"] != float64(i+1) || p["state"] != state || p["status"] != "succeeded" ||
			p["outcome"] != outcomes[i] || p["reason"] != reasons[i] ||
			p["started_at"] == nil || p["finished_at"] == nil || p["elapsed_ns"] == nil || p["error"] != nil {
			t.Errorf("step %d = %v", i+1, p)
		}
		output := map[string]any{"outcome": outcomes[i], "reason": reasons[i]}
		if state != "approval" {
			output["output"] = contents[i]
		}
		if !reflect.DeepEqual(p["output"], output) {
			t.Errorf("step %d output = %v, want %v", i+1, p["output"], output)
		}
		switch state {
		case "approval":
			if p["kind"] != "approval" || p["name"] != "publish" || p["role"] != nil || p["skills"] != nil {
				t.Errorf("step %d = %v", i+1, p)
			}
		case "drafting":
			skills, _ := json.Marshal(p["skills"])
			if p["kind"] != "agent" || p["name"] != "writer" || p["role"] != "Writer" ||
				string(skills) != `[{"id":"s","sha256":"`+hex.EncodeToString(sum[:])+`"}]` {
				t.Errorf("step %d = %v (skills %s)", i+1, p, skills)
			}
		default:
			if skills, _ := json.Marshal(p["skills"]); p["role"] != "Reviewer" || string(skills) != `[]` {
				t.Errorf("step %d = %v", i+1, p)
			}
		}
	}

	// What each agent was sent.
	if len(m.sent) != 6 {
		t.Fatalf("calls = %d", len(m.sent))
	}
	for i, s := range m.sent {
		want := "WRITER-INSTRUCTIONS"
		if i%2 == 1 {
			want = "REVIEWER-INSTRUCTIONS"
		}
		if !strings.Contains(s.system, want) || !strings.Contains(s.prompt, "Workflow input:\nthe topic\n") {
			t.Errorf("call %d: %+v", i, s)
		}
		if strings.Contains(s.system, skillText) != (i%2 == 0) {
			t.Errorf("call %d: skill", i)
		}
	}
	if strings.Contains(m.sent[0].prompt, "Outputs of earlier steps") {
		t.Errorf("first prompt: %q", m.sent[0].prompt)
	}
	for i, wants := range map[int][]string{
		1: {"DRAFT-ONE", "first"},
		2: {"DRAFT-ONE", "too thin"},
		3: {"DRAFT-TWO", "too thin"},
		4: {"DRAFT-TWO", `"state":"approval"`, "changes", "because 1"},
		5: {"THREE", "because 1"},
	} {
		for _, want := range wants {
			if !strings.Contains(m.sent[i].prompt, want) {
				t.Errorf("call %d lacks %q: %q", i, want, m.sent[i].prompt)
			}
		}
	}

	if len(approvals) != 2 {
		t.Fatalf("approvals = %v", approvals)
	}
	a := approvals[0]
	if a.Name != "publish" || a.State != "approval" || a.Step != 5 || !slices.Equal(a.Outcomes, []string{"changes", "granted"}) ||
		string(a.Input) != `"the topic"` || len(a.Outputs) != 2 {
		t.Errorf("approval = %+v", a)
	}

	for state, want := range map[string]model.Answer{
		"drafting":  {Outcome: "ready", Reason: "third", Output: "DRAFT-<THREE>"},
		"reviewing": {Outcome: "passed", Reason: "fine"},
	} {
		var out model.Answer
		if err := json.Unmarshal(res.Outputs[state], &out); err != nil || out != want {
			t.Errorf("%s = %s, %v", state, res.Outputs[state], err)
		}
	}
	var decided map[string]string
	if err := json.Unmarshal(res.Outputs["approval"], &decided); err != nil || decided["outcome"] != "granted" || decided["reason"] != "because 2" {
		t.Errorf("approval = %s, %v", res.Outputs["approval"], err)
	}
	if len(res.Outputs) != 3 {
		t.Errorf("outputs = %v", res.Outputs)
	}

	if got := records(t, o.Journal, "run"); !slices.Equal(got, []string{res.RunID}) {
		t.Fatalf("runs = %v", got)
	}
	first, last := payload(t, o.Journal, "run", res.RunID, 1), payload(t, o.Journal, "run", res.RunID, 2)
	for _, p := range []map[string]any{first, last} {
		if p["id"] != res.RunID || p["workflow"] != "w" || p["workflow_version"] != "7" || p["objective"] != "the topic" ||
			p["mode"] != "catalog" || len(p["results"].([]any)) != 0 || p["repository"] != nil || p["base_commit"] != nil {
			t.Errorf("run = %v", p)
		}
	}
	if first["status"] != "running" || first["final_state"] != nil || first["steps"] != nil || first["elapsed_ns"] != nil {
		t.Errorf("first = %v", first)
	}
	if last["status"] != "finished" || last["final_state"] != "done" || last["steps"] != float64(8) || last["elapsed_ns"] == nil || last["error"] != nil {
		t.Errorf("last = %v", last)
	}
	calls := records(t, o.Journal, "model_call")
	if len(calls) != 6 {
		t.Fatalf("model calls = %v", calls)
	}
	// One call for each agent step, under the step and state its cost counts for.
	called := map[float64]bool{}
	for _, id := range calls {
		p := payload(t, o.Journal, "model_call", id, 1)
		step, _ := p["step"].(float64)
		i := int(step) - 1
		if i < 0 || i >= len(states) || states[i] == "approval" || called[step] {
			t.Fatalf("model call %s = %v", id, p)
		}
		called[step] = true
		agent, role := "writer", "Writer"
		if states[i] == "reviewing" {
			agent, role = "reviewer", "Reviewer"
		}
		if p["run_id"] != res.RunID || p["state"] != states[i] || p["agent_id"] != agent || p["role"] != role ||
			p["provider"] != "claude" || p["model"] != "m" || p["status"] != "ok" || p["error"] != nil ||
			p["input_tokens"] != float64(1) || p["output_tokens"] != float64(1) {
			t.Errorf("model call %s = %v", id, p)
		}
	}
	if got := records(t, o.Journal, "tool_call"); len(got) != 0 {
		t.Errorf("tool calls = %v", got)
	}

	if len(events) != 17 {
		t.Fatalf("events = %v", events)
	}
	defaults := workflow.Limits{MaxCallsPerRun: 25, MaxTokensPerRun: 200_000, MaxToolCallsPerRun: workflow.DefaultMaxToolCalls}
	if s, ok := events[0].(RunStarted); !ok || s != (RunStarted{RunID: res.RunID, Limits: defaults}) {
		t.Errorf("event 0 = %+v", events[0])
	}
	for i, e := range events[1:] {
		if _, ok := e.(RunStarted); ok {
			t.Errorf("event %d = %+v", i+1, e)
		}
	}
	if s, ok := events[1].(StepStarted); !ok || s != (StepStarted{RunID: res.RunID, Step: 1, State: "drafting", Name: "writer", Role: "Writer", Provider: "claude", Model: "m"}) {
		t.Errorf("event 1 = %+v", events[1])
	}
	if s, ok := events[9].(StepStarted); !ok || s.Name != "publish" || s.Role != "" || s.Model != "" {
		t.Errorf("event 9 = %+v", events[9])
	}
	if e, ok := events[16].(StepEnded); !ok || e.Step != 8 || e.Outcome != "granted" || e.Failed {
		t.Errorf("event 16 = %+v", events[16])
	}
}

func TestRefusedRunSendsNoEvent(t *testing.T) {
	o := options(t, load(t, spec{}), newModels(t, ""))
	o.Journal = ""
	o.Progress = func(e Event) { t.Errorf("event %+v", e) }
	if res, err := Run(context.Background(), o); err == nil || res.RunID != "" {
		t.Fatalf("%+v, %v", res, err)
	}
}

func TestVisitLimitEndsInTheExhaustedState(t *testing.T) {
	c := load(t, spec{})
	var replies []string
	for range 3 {
		replies = append(replies, answer("ready", "r", "d"), answer("rejected", "no", ""))
	}
	o := options(t, c, newModels(t, replies...))
	res, err := Run(context.Background(), o)
	if err != nil || res.Status != "finished" || res.FinalState != "gave-up" || res.Steps != 6 {
		t.Fatalf("%+v, %v", res, err)
	}
	if p := payload(t, o.Journal, "run", res.RunID, 2); p["status"] != "finished" || p["final_state"] != "gave-up" {
		t.Errorf("run = %v", p)
	}
}

// failing is a journal that refuses the records of one kind.
type failing struct {
	journal.Journal
	kind     string
	revision int
}

func (f failing) Append(r journal.Record) error {
	if r.Kind == f.kind && r.Revision == f.revision {
		return errors.New("disk full")
	}
	return f.Journal.Append(r)
}

// failingStep is a journal that refuses the record of one step.
type failingStep struct {
	journal.Journal
	step string
}

func (f failingStep) Append(r journal.Record) error {
	if r.Kind == "step" && strings.HasSuffix(r.ID, "/step-"+f.step) {
		return errors.New("disk full")
	}
	return f.Journal.Append(r)
}

// A journal that fails is a failed run, also of one that was being canceled.
func TestJournalFailureOfACanceledStep(t *testing.T) {
	for _, name := range []string{"not answered", "canceled context"} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			m := newModels(t, answer("ready", "r", "d"), answer("passed", "r", ""))
			o := options(t, load(t, spec{}), m)
			o.wrapJournal = func(j journal.Journal) journal.Journal { return failingStep{j, "3"} }
			o.Approve = func(context.Context, Approval) (Decision, error) {
				if name == "canceled context" {
					cancel()
					return Decision{}, ctx.Err()
				}
				return Decision{}, ErrNotAnswered
			}
			res, err := Run(ctx, o)
			ended(t, o, res, err, "failed", "succeeded", "succeeded")
			if !strings.Contains(err.Error(), "disk full") {
				t.Errorf("%v", err)
			}
		})
	}
}

func TestInputIsKeptInTheRunRecord(t *testing.T) {
	for input, want := range map[string]string{
		"": "", `"a topic"`: "a topic", "null": "null", ` { "a": 1 } `: `{"a":1}`,
	} {
		o := options(t, load(t, spec{}), newModels(t, answer("ready", "r", "d"), answer("passed", "r", "")))
		o.Input = json.RawMessage(input)
		res, err := Run(context.Background(), o)
		if err != nil {
			t.Fatalf("%q: %v", input, err)
		}
		for revision := 1; revision <= 2; revision++ {
			if got, _ := payload(t, o.Journal, "run", res.RunID, revision)["objective"].(string); got != want {
				t.Errorf("objective of %q = %q, want %q", input, got, want)
			}
		}
	}
}

// The operator's reason is optional; an agent must give one.
func TestEmptyReasonOfAnApprovalIsRecorded(t *testing.T) {
	o := options(t, load(t, spec{}), newModels(t, answer("ready", "r", "d"), answer("passed", "r", "")))
	o.Approve = func(context.Context, Approval) (Decision, error) { return Decision{Outcome: "granted"}, nil }
	res, err := Run(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	p := payload(t, o.Journal, "step", res.RunID+"/step-3", 1)
	if reason, ok := p["reason"]; !ok || reason != "" {
		t.Errorf("step 3 = %v", p)
	}
}

// ended checks a run that did not reach an end state: its result, run record and
// the statuses of its step records, in order.
func ended(t *testing.T, o Options, res Result, err error, status string, steps ...string) {
	t.Helper()
	if err == nil || res.RunID == "" || res.Status != status || res.Error != err.Error() {
		t.Fatalf("result = %+v, %v", res, err)
	}
	p := payload(t, o.Journal, "run", res.RunID, 2)
	if p["status"] != status || p["error"] != err.Error() || p["final_state"] != res.FinalState || p["steps"] != float64(res.Steps) {
		t.Errorf("run = %v", p)
	}
	if got := records(t, o.Journal, "step"); len(got) != len(steps) {
		t.Fatalf("steps = %v, want %v", got, steps)
	}
	for i, want := range steps {
		p := payload(t, o.Journal, "step", fmt.Sprintf("%s/step-%d", res.RunID, i+1), 1)
		if p["status"] != want {
			t.Errorf("step %d = %v", i+1, p)
		}
		if want != "succeeded" && (p["error"] == nil || p["outcome"] != nil || p["output"] != nil) {
			t.Errorf("step %d = %v", i+1, p)
		}
	}
}

func TestInvalidAnswerFailsTheRun(t *testing.T) {
	m := newModels(t, answer("ready", "r", "d"), "not an answer", answer("passed", "r", ""))
	o := options(t, load(t, spec{}), m)
	res, err := Run(context.Background(), o)
	ended(t, o, res, err, "failed", "succeeded", "failed")
	if !errors.Is(err, model.ErrInvalidAnswer) || res.FinalState != "reviewing" || res.Steps != 2 || m.calls() != 2 || len(res.Outputs) != 1 {
		t.Errorf("%+v, %v, %d calls", res, err, m.calls())
	}
}

func TestExceededLimitFailsTheRun(t *testing.T) {
	m := newModels(t, answer("ready", "r", "d"))
	o := options(t, load(t, spec{extra: `, "limits": {"max_calls_per_run": 1}`}), m)
	res, err := Run(context.Background(), o)
	ended(t, o, res, err, "failed", "succeeded", "failed")
	if !errors.Is(err, model.ErrBudgetExceeded) || m.calls() != 1 {
		t.Errorf("%v, %d calls", err, m.calls())
	}
}

func TestJournalThatFails(t *testing.T) {
	for name, tc := range map[string]struct {
		kind  string
		calls int
		steps []string
	}{
		"step":       {"step", 1, nil},
		"model call": {"model_call", 1, []string{"failed"}},
	} {
		t.Run(name, func(t *testing.T) {
			m := newModels(t, answer("ready", "r", "d"))
			o := options(t, load(t, spec{}), m)
			o.wrapJournal = func(j journal.Journal) journal.Journal { return failing{j, tc.kind, 1} }
			res, err := Run(context.Background(), o)
			ended(t, o, res, err, "failed", tc.steps...)
			if !strings.Contains(err.Error(), "disk full") || m.calls() != tc.calls || len(res.Outputs) != 0 {
				t.Errorf("%+v, %v, %d calls", res, err, m.calls())
			}
		})
	}
	t.Run("start of the run", func(t *testing.T) {
		m := newModels(t, "")
		o := options(t, load(t, spec{}), m)
		o.wrapJournal = func(j journal.Journal) journal.Journal { return failing{j, "run", 1} }
		res, err := Run(context.Background(), o)
		if err == nil || res.RunID != "" || m.calls() != 0 {
			t.Fatalf("%+v, %v", res, err)
		}
	})
	t.Run("end of the run", func(t *testing.T) {
		m := newModels(t, answer("ready", "r", "d"), answer("passed", "r", ""))
		o := options(t, load(t, spec{}), m)
		o.wrapJournal = func(j journal.Journal) journal.Journal { return failing{j, "run", 2} }
		res, err := Run(context.Background(), o)
		if err == nil || res.RunID == "" || res.Status != "failed" || res.FinalState != "done" || !strings.Contains(res.Error, "disk full") {
			t.Fatalf("%+v, %v", res, err)
		}
	})
}

func TestCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m := newModels(t, "")
	m.reply = func(n int, r *http.Request) string {
		if n == 0 {
			return answer("ready", "r", "d")
		}
		cancel()
		<-r.Context().Done()
		return ""
	}
	o := options(t, load(t, spec{}), m)
	res, err := Run(ctx, o)
	ended(t, o, res, err, "canceled", "succeeded", "canceled")
	if !errors.Is(err, context.Canceled) || m.calls() != 2 {
		t.Errorf("%v, %d calls", err, m.calls())
	}
}

func TestApprovalWithoutADecision(t *testing.T) {
	for name, tc := range map[string]struct {
		approve func(context.Context, Approval) (Decision, error)
		status  string
		step    string
	}{
		"not answered": {func(context.Context, Approval) (Decision, error) { return Decision{}, ErrNotAnswered }, "canceled", "canceled"},
		"undeclared":   {decide("passed"), "failed", "failed"},
	} {
		t.Run(name, func(t *testing.T) {
			m := newModels(t, answer("ready", "r", "d"), answer("passed", "r", ""))
			o := options(t, load(t, spec{}), m)
			o.Approve = tc.approve
			res, err := Run(context.Background(), o)
			ended(t, o, res, err, tc.status, "succeeded", "succeeded", tc.step)
			if res.FinalState != "approval" || res.Steps != 3 || m.calls() != 2 || res.Outputs["approval"] != nil {
				t.Errorf("%+v, %d calls", res, m.calls())
			}
		})
	}
}

// refused checks that a run was refused: no result, record or model call.
func refused(t *testing.T, o Options, m *models, want string) {
	t.Helper()
	res, err := Run(context.Background(), o)
	if err == nil || !strings.Contains(err.Error(), want) || res.RunID != "" {
		t.Errorf("%+v, %v; want %q", res, err, want)
	}
	if m.calls() != 0 {
		t.Errorf("%d calls", m.calls())
	}
	if _, err := os.Stat(filepath.Join(o.Journal, "records")); err == nil {
		t.Errorf("journal records were written in %s", o.Journal)
	}
}

func TestRefusals(t *testing.T) {
	m := newModels(t, "")
	ok := load(t, spec{})
	worker := load(t, spec{states: `{"drafting": {"do": {"agent": "writer"}, "on": {"ready": "building"}},
		"building": {"do": {"worker": "x"}, "on": {"ok": "done"}}, "done": {"end": true}}`})
	tools := func(command string) catalog.Catalog {
		return load(t, spec{writerTools: []string{"t"}, extra: `, "tools": [{"id": "t", "description": "d", "command": ` + command + `}], "grants": {"w": ["t"]}`})
	}
	for name, tc := range map[string]struct {
		change func(*Options)
		want   string
	}{
		"unknown workflow":   {func(o *Options) { o.Workflow = "nope" }, `no workflow "nope"`},
		"worker":             {func(o *Options) { o.Catalog = worker }, `workflow "w" cannot run yet: state "building" needs worker "x"`},
		"nobody to approve":  {func(o *Options) { o.Approve = nil }, "approval"},
		"no journal":         {func(o *Options) { o.Journal = "" }, "journal directory is required"},
		"bad input":          {func(o *Options) { o.Input = json.RawMessage(`{`) }, "not valid JSON"},
		"missing executable": {func(o *Options) { o.Catalog = tools(`{"read_only": true, "executable": "no-such-program-171"}`) }, "no-such-program-171"},
		"needs a repository": {func(o *Options) {
			o.Catalog = tools(`{"read_only": true, "executable": "true", "in_repo": true}`)
		}, "pass --repo"},
	} {
		t.Run(name, func(t *testing.T) {
			o := options(t, ok, m)
			tc.change(&o)
			refused(t, o, m, tc.want)
		})
	}
	t.Run("journal is a file", func(t *testing.T) {
		o := options(t, ok, m)
		write(t, o.Journal, "x")
		refused(t, o, m, "open journal")
	})
	t.Run("missing credential", func(t *testing.T) {
		t.Setenv("ANTHROPIC_API_KEY", "")
		refused(t, options(t, ok, m), m, "ANTHROPIC_API_KEY")
	})
}
