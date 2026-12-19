package service

import (
	"context"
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
