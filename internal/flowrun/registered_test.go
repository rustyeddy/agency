//go:build unix

package flowrun

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rustyeddy/agency/internal/catalog"
)

const (
	leaveBoth = `, "registered": {"roles": ["Writer", "Reviewer"]}`
	toolT     = `, "tools": [{"id": "t", "description": "d", "command": {"read_only": true, "executable": "true"}}]`
)

// elsewhere is a catalog whose one workflow is "v", so that "w" can be
// registered.
func elsewhere(t *testing.T, extra string) catalog.Catalog {
	t.Helper()
	c := load(t, spec{extra: extra})
	c.Bundles[0].Workflow.ID = "v"
	return c
}

// value is a bundle to register, with the agents of load that states names.
func value(t *testing.T, id, version, states string, writerTools ...string) []byte {
	t.Helper()
	agents := map[string]any{
		"writer":   map[string]any{"role": "Writer", "instructions": "WRITER-INSTRUCTIONS", "skills": []string{"s"}, "tools": writerTools},
		"reviewer": map[string]any{"role": "Reviewer", "instructions": "REVIEWER-INSTRUCTIONS"},
	}
	for name := range agents {
		if !strings.Contains(states, `"agent": "`+name+`"`) {
			delete(agents, name)
		}
	}
	data, err := json.Marshal(map[string]any{
		"description": "Registered " + version,
		"workflow":    map[string]any{"id": id, "version": version, "initial": "drafting", "states": json.RawMessage(states)},
		"agents":      agents,
		"skills":      map[string]string{"s": "---\nname: s\ndescription: A skill.\n---\n" + skillText + "\n"},
	})
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func register(t *testing.T, h *Host, data []byte) WorkflowRef {
	t.Helper()
	ref, created, err := h.Register(context.Background(), data)
	if err != nil || !created {
		t.Fatalf("Register: %v, %v", created, err)
	}
	return ref
}

func startRegistered(t *testing.T, h *Host, ref WorkflowRef) string {
	t.Helper()
	id, err := h.StartRegistered(context.Background(), ref, json.RawMessage(`"x"`))
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func TestRegisteredToTheEnd(t *testing.T) {
	for name, restart := range map[string]bool{"one host": false, "restarted": true} {
		t.Run(name, func(t *testing.T) {
			m, o := hosting(t, elsewhere(t, leaveBoth), nil)
			h := openHost(t, o)
			again := func() {
				if restart {
					closeHost(t, h)
					h = openHost(t, o)
				}
			}
			ref := register(t, h, value(t, "w", "1", reviewStates))
			if ref != (WorkflowRef{ID: "w", Version: "1"}) {
				t.Fatalf("ref = %+v", ref)
			}
			again()
			id := startRegistered(t, h, ref)
			if r := until(t, h, id, statusWaiting); !r.Registered || r.Workflow != "w" || r.Version != "1" {
				t.Errorf("run = %+v", r)
			}
			again()
			if r := summary(t, h, id); !r.Registered || r.Status != statusWaiting {
				t.Errorf("run = %+v", r)
			}
			grant(t, h, id)
			if r := summary(t, h, id); !r.Registered || r.State != "done" {
				t.Errorf("run = %+v", r)
			}
			if s := m.of(0); !strings.Contains(s.system, skillText) || !strings.Contains(s.system, "WRITER-INSTRUCTIONS") {
				t.Errorf("system = %q", s.system)
			}

			for revision := 1; revision <= revisions(t, o.Journal, "run", id); revision++ {
				if p := payload(t, o.Journal, "run", id, revision); p["registered"] != true || p["mode"] != "hosted" {
					t.Errorf("revision %d = %v", revision, p)
				}
			}
			if got := records(t, o.Journal, "workflow"); !slices.Equal(got, []string{"w@1"}) {
				t.Errorf("records = %v", got)
			}
			if n := revisions(t, o.Journal, "workflow", "w@1"); n != 1 {
				t.Errorf("%d revisions", n)
			}
			p := payload(t, o.Journal, "workflow", "w@1", 1)
			if p["description"] != "Registered 1" || p["workflow"] == nil || p["agents"] == nil || p["skills"] == nil {
				t.Errorf("record = %v", p)
			}
		})
	}
}

// A run of the catalog says nothing of registering.
func TestCatalogRunsAreNotRegistered(t *testing.T) {
	_, o := hosting(t, load(t, spec{extra: leaveBoth}), nil)
	h := openHost(t, o)
	id := start(t, h, "x")
	if r := until(t, h, id, statusWaiting); r.Registered {
		t.Errorf("run = %+v", r)
	}
	if p := payload(t, o.Journal, "run", id, 1); p["registered"] != nil {
		t.Errorf("record = %v", p)
	}
}

// reversed encodes a decoded value with the keys of every object in reverse
// order, which json.Marshal cannot do.
func reversed(t *testing.T, v any) []byte {
	t.Helper()
	marshal := func(v any) []byte {
		data, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	var parts [][]byte
	switch v := v.(type) {
	case map[string]any:
		keys := slices.Sorted(maps.Keys(v))
		slices.Reverse(keys)
		for _, k := range keys {
			parts = append(parts, slices.Concat(marshal(k), []byte(":"), reversed(t, v[k])))
		}
		return slices.Concat([]byte("{"), bytes.Join(parts, []byte(",")), []byte("}"))
	case []any:
		for _, item := range v {
			parts = append(parts, reversed(t, item))
		}
		return slices.Concat([]byte("["), bytes.Join(parts, []byte(",")), []byte("]"))
	}
	return marshal(v)
}

func TestRegisterAgain(t *testing.T) {
	_, o := hosting(t, elsewhere(t, leaveBoth), nil)
	h := openHost(t, o)
	ctx := context.Background()
	data := value(t, "w", "1", reviewStates)
	ref := register(t, h, data)

	var object map[string]any
	if err := json.Unmarshal(data, &object); err != nil {
		t.Fatal(err)
	}
	// The keys of every object in the opposite order, and other white space.
	var reordered bytes.Buffer
	if err := json.Indent(&reordered, reversed(t, object), "", "    "); err != nil {
		t.Fatal(err)
	}
	// value gives "agents" first and "workflow" last.
	if s := reordered.String(); strings.Index(s, `"workflow"`) > strings.Index(s, `"agents"`) {
		t.Fatalf("the keys are in the same order: %s", s)
	}
	for _, same := range [][]byte{data, reordered.Bytes()} {
		got, created, err := h.Register(ctx, same)
		if err != nil || created || got != ref {
			t.Errorf("Register: %+v, %v, %v", got, created, err)
		}
	}
	other := bytes.Replace(data, []byte("Registered 1"), []byte("Changed"), 1)
	if _, created, err := h.Register(ctx, other); !errors.Is(err, ErrRegistered) || created {
		t.Errorf("Register: %v, %v", created, err)
	}
	if p := payload(t, o.Journal, "workflow", "w@1", 1); p["description"] != "Registered 1" {
		t.Errorf("record = %v", p)
	}
}

func TestRegisterAtOnce(t *testing.T) {
	_, o := hosting(t, elsewhere(t, leaveBoth), nil)
	h := openHost(t, o)
	data := value(t, "w", "1", reviewStates)
	var created atomic.Int32
	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() {
			_, did, err := h.Register(context.Background(), data)
			if err != nil {
				t.Error(err)
			}
			if did {
				created.Add(1)
			}
		})
	}
	wg.Wait()
	if created.Load() != 1 {
		t.Errorf("%d created", created.Load())
	}
}

func TestRegisterRefused(t *testing.T) {
	for name, tc := range map[string]struct {
		extra string
		data  func(*testing.T) []byte
		want  string
		is    error
	}{
		"no leave": {"", func(t *testing.T) []byte { return value(t, "r", "1", reviewStates) }, "allows no registered", nil},
		"role": {`, "registered": {"roles": ["Writer"]}`,
			func(t *testing.T) []byte { return value(t, "r", "1", reviewStates) }, `role "Reviewer" is not allowed`, nil},
		"tool": {toolT + leaveBoth,
			func(t *testing.T) []byte { return value(t, "r", "1", reviewStates, "t") }, `tool "t" is not allowed`, nil},
		"ID of the catalog": {leaveBoth,
			func(t *testing.T) []byte { return value(t, "w", "1", reviewStates) }, "catalog", ErrReserved},
		"not a bundle": {leaveBoth, func(*testing.T) []byte { return []byte(`{}`) }, "bundle", nil},
	} {
		t.Run(name, func(t *testing.T) {
			_, o := hosting(t, load(t, spec{extra: tc.extra}), nil)
			h := openHost(t, o)
			before := files(t, o.Journal)
			_, created, err := h.Register(context.Background(), tc.data(t))
			if err == nil || created || !strings.Contains(err.Error(), tc.want) || tc.is != nil && !errors.Is(err, tc.is) {
				t.Errorf("Register: %v, %v", created, err)
			}
			if got := records(t, o.Journal, "workflow"); len(got) != 0 {
				t.Errorf("records = %v", got)
			}
			if after := files(t, o.Journal); len(after) != len(before) {
				t.Error("something was written")
			}
		})
	}
}

func TestRegisteredKeepsNoGrantOfTheCatalog(t *testing.T) {
	m, o := hosting(t, elsewhere(t, toolT+leaveBoth), nil)
	h := openHost(t, o)
	ctx := context.Background()
	data := value(t, "w", "1", reviewStates)
	ref := register(t, h, data)
	id := startRegistered(t, h, ref)
	until(t, h, id, statusWaiting)
	closeHost(t, h)

	// The catalog now has a workflow "w", which is granted the tool.
	later := o
	later.Catalog = load(t, spec{writerTools: []string{"t"}, extra: toolT + leaveBoth + `, "grants": {"w": ["t"]}`})
	h = openHost(t, later)
	if r := summary(t, h, id); r.Status != statusWaiting || !r.Registered {
		t.Fatalf("run = %+v", r)
	}
	calls := m.calls()
	if err := h.Decide(ctx, id, 3, Decision{Outcome: "changes"}); err != nil {
		t.Fatal(err)
	}
	await(t, h, id, func(r HostedRun) bool { return r.Step == 6 && r.Status == statusWaiting })
	for n := calls; n < m.calls(); n++ {
		if strings.Contains(m.of(n).body, `"name":"t"`) {
			t.Errorf("call %d offers the tool: %s", n, m.of(n).body)
		}
	}
	// The same request of a run of the catalog does offer it.
	calls = m.calls()
	until(t, h, start(t, h, "catalog"), statusWaiting)
	if !strings.Contains(m.of(calls).body, `"name":"t"`) {
		t.Errorf("the catalog run has no tool: %s", m.of(calls).body)
	}

	if _, err := h.StartRegistered(ctx, ref, nil); !errors.Is(err, ErrReserved) {
		t.Errorf("StartRegistered: %v", err)
	}
	if _, _, err := h.Register(ctx, data); !errors.Is(err, ErrReserved) {
		t.Errorf("Register: %v", err)
	}
	if b, err := h.Bundle(ref); err != nil || b.Workflow.ID != "w" || b.Workflow.Version != "1" || b.Dir != "" {
		t.Errorf("Bundle = %+v, %v", b, err)
	}
	list, err := h.Workflows()
	if err != nil || len(list) != 1 || list[0].Registered {
		t.Errorf("Workflows = %+v, %v", list, err)
	}
	if err := h.Decide(ctx, id, 6, granted("ok")); err != nil {
		t.Fatal(err)
	}
	until(t, h, id, statusFinished)
}

func TestRegisteredRoleWithdrawn(t *testing.T) {
	_, o := hosting(t, load(t, spec{extra: leaveBoth}), nil)
	h := openHost(t, o)
	ctx := context.Background()
	ref := register(t, h, value(t, "r", "1", reviewStates))
	id := startRegistered(t, h, ref)
	ofCatalog := start(t, h, "catalog")
	until(t, h, id, statusWaiting)
	until(t, h, ofCatalog, statusWaiting)
	closeHost(t, h)

	less := o
	less.Catalog = load(t, spec{extra: `, "registered": {"roles": ["Writer"]}`})
	h = openHost(t, less)
	if r := summary(t, h, id); r.Status != statusFailed || !strings.Contains(r.Error, `role "Reviewer" is not allowed`) {
		t.Errorf("run = %+v", r)
	}
	if err := h.Resume(ctx, id); err == nil {
		t.Error("resumed")
	}
	if _, err := h.StartRegistered(ctx, ref, nil); err == nil || !strings.Contains(err.Error(), "not allowed") {
		t.Errorf("StartRegistered: %v", err)
	}
	if list, err := h.Workflows(); err != nil || len(list) != 2 {
		t.Errorf("Workflows = %+v, %v", list, err)
	}
	// A run of the catalog is not checked as a registered one.
	grant(t, h, ofCatalog)
	closeHost(t, h)

	h = openHost(t, o)
	if r := summary(t, h, id); r.Status != statusWaiting || r.Error != "" {
		t.Errorf("run = %+v", r)
	}
	grant(t, h, id)
}

func TestHostWorkflows(t *testing.T) {
	_, o := hosting(t, load(t, spec{extra: leaveBoth}), nil)
	h := openHost(t, o)
	ctx := context.Background()
	two := register(t, h, value(t, "r", "2", reviewStates))
	one := register(t, h, value(t, "r", "1", reviewStates))
	ofCatalog := WorkflowRef{ID: "w", Version: "7"}

	list, err := h.Workflows()
	if err != nil || len(list) != 3 {
		t.Fatalf("Workflows = %+v, %v", list, err)
	}
	for i, want := range []WorkflowRef{two, one, ofCatalog} { // By ID, then by time.
		got := list[i]
		registered := want.ID == "r"
		if got.WorkflowRef != want || got.Registered != registered || got.RegisteredAt.IsZero() == registered {
			t.Errorf("workflow %d = %+v", i, got)
		}
		if registered && got.Description != "Registered "+want.Version {
			t.Errorf("description = %q", got.Description)
		}
		b, err := h.Bundle(want)
		if err != nil || b.Workflow.ID != want.ID || b.Workflow.Version != want.Version || (b.Dir == "") != registered {
			t.Errorf("Bundle(%+v) = %+v, %v", want, b, err)
		}
	}
	for _, ref := range []WorkflowRef{{"r", "3"}, {"nope", "1"}, {"w", "8"}, {"r@1", ""}, {"", ""},
		{"r", strings.Repeat("x", 300)}} {
		if _, err := h.Bundle(ref); !errors.Is(err, ErrNoWorkflow) {
			t.Errorf("Bundle(%+v): %v", ref, err)
		}
		if id, err := h.StartRegistered(ctx, ref, nil); id != "" || !errors.Is(err, ErrNoWorkflow) {
			t.Errorf("StartRegistered(%+v): %q, %v", ref, id, err)
		}
	}
	if _, err := h.StartRegistered(ctx, ofCatalog, nil); !errors.Is(err, ErrNoWorkflow) {
		t.Errorf("StartRegistered of the catalog: %v", err)
	}
	if _, err := h.Start(ctx, "r", nil); err == nil {
		t.Error("Start began a registered workflow")
	}
	for _, ref := range []WorkflowRef{one, two} {
		if r := until(t, h, startRegistered(t, h, ref), statusWaiting); r.Version != ref.Version {
			t.Errorf("run = %+v", r)
		}
	}
	closeHost(t, h)
	if _, err := h.Workflows(); !errors.Is(err, ErrHostClosed) {
		t.Errorf("Workflows: %v", err)
	}
	if _, _, err := h.Register(ctx, nil); !errors.Is(err, ErrHostClosed) {
		t.Errorf("Register: %v", err)
	}
}

func TestRegisteredWorkerWithAttempts(t *testing.T) {
	_, o := hosting(t, elsewhere(t, leaveBoth), nil)
	h := openHost(t, o)
	ref := register(t, h, value(t, "w", "1", workStates(`, "attempts": 2`)))
	id := startRegistered(t, h, ref)
	offered(t, h, id, 2)
	closeHost(t, h)
	h = openHost(t, o)
	offered(t, h, id, 2)
	take(t, h, id, 2, brief)
	offered(t, h, id, 2) // The claim expired, and an attempt is left.
	a := take(t, h, id, 2, time.Minute)
	if a.Attempt != 2 {
		t.Errorf("attempt = %d", a.Attempt)
	}
	deliver(t, h, a, built())
	until(t, h, id, statusWaiting)
	grant(t, h, id)
}
