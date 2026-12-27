package service

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rustyeddy/agency/internal/workflow"
)

func TestServicePlanRun(t *testing.T) {
	c := workflow.Config{
		Agents:    []workflow.Agent{{ID: "analyst", Role: "Analyst"}},
		Workflows: []workflow.Workflow{{ID: "research", Agents: []string{"analyst"}}},
	}
	engine, err := workflow.New(c, workflow.DryRun{}, nil, "dry-run")
	if err != nil {
		t.Fatal(err)
	}
	s := New(c, engine)
	plan, err := s.Plan("research")
	if err != nil || len(plan) != 1 {
		t.Fatalf("plan: %v, %v", plan, err)
	}
	run, err := s.Run(context.Background(), "research", "evaluate")
	if err != nil || run.Status != "succeeded" || len(run.Results) != 1 {
		t.Fatalf("run: %+v, %v", run, err)
	}
}

func TestOpenRefusals(t *testing.T) {
	const example = "../../examples/document-review/workflow.json"
	const sdlc = "../../workflows/sdlc/workflow.json"

	// A copy of the example that names no journal.
	data, err := os.ReadFile(example)
	if err != nil {
		t.Fatal(err)
	}
	var c map[string]any
	if err := json.Unmarshal(data, &c); err != nil {
		t.Fatal(err)
	}
	if c["skills_dir"], err = filepath.Abs(filepath.Join(filepath.Dir(example), "skills")); err != nil {
		t.Fatal(err)
	}
	delete(c, "journal_dir")
	if data, err = json.Marshal(c); err != nil {
		t.Fatal(err)
	}
	noJournal := filepath.Join(t.TempDir(), "workflow.json")
	if err := os.WriteFile(noJournal, data, 0o600); err != nil {
		t.Fatal(err)
	}

	is := func(target error) func(error) bool { return func(err error) bool { return errors.Is(err, target) } }
	for name, tc := range map[string]struct {
		options Options
		want    func(error) bool
	}{
		"no journal": {Options{Config: noJournal, Models: true}, is(ErrNoJournal)},
		"no repository": {Options{Config: sdlc, Record: true}, func(err error) bool {
			var need *NeedRepoError
			return errors.As(err, &need) && len(need.Tools) > 0
		}},
		"no tool for the repository":    {Options{Config: example, Record: true, Repo: t.TempDir()}, is(ErrNoRepoTool)},
		"a base without the repository": {Options{Config: sdlc, Base: "main"}, is(ErrRepoOptions)},
	} {
		s, err := Open(context.Background(), tc.options)
		if s != nil || err == nil || !tc.want(err) {
			t.Errorf("%s: %v", name, err)
			continue
		}
		// The caller may have no flags.
		if strings.Contains(err.Error(), "--") {
			t.Errorf("%s: %s", name, err)
		}
	}
}
