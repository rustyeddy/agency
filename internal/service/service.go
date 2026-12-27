package service

import (
	"context"
	"errors"

	"github.com/rustyeddy/agency/internal/journal"
	"github.com/rustyeddy/agency/internal/repo"
	"github.com/rustyeddy/agency/internal/workflow"
)

// Service is the transport-neutral application boundary. It coordinates
// agent workflows, while CLI/REST/(future MCP) adapt inputs and results.
type Service struct {
	config workflow.Config
	engine *workflow.Engine

	// Set by Open only.
	session   *repo.Session
	journal   journal.Journal
	objective string
	cleanup   func()
}

func New(c workflow.Config, engine *workflow.Engine) *Service {
	return &Service{config: c, engine: engine}
}

func (s *Service) Plan(id string) ([]workflow.Agent, error) {
	return s.engine.Plan(id)
}

func (s *Service) Run(ctx context.Context, id, objective string) (workflow.Run, error) {
	return s.engine.Run(ctx, id, objective)
}

func (s *Service) Config() workflow.Config { return s.config }

// Close removes what Open made for the run. It is safe on any Service.
func (s *Service) Close() {
	if s.cleanup != nil {
		s.cleanup()
	}
}

// Session is the target repository, or nil without one.
func (s *Service) Session() *repo.Session { return s.session }

// Result is a run and, for one on a repository, the report on it.
type Result struct {
	Run  workflow.Run
	Repo *repo.Report // Nil without a repository, or if the run has no ID.
}

// RunTask runs a workflow on the objective and the repository that Open
// was given.
func (s *Service) RunTask(ctx context.Context, id string) (Result, error) {
	result, runErr := s.Run(ctx, id, taskObjective(s.session, s.objective))
	if result.ID == "" || s.session == nil {
		return Result{Run: result}, runErr
	}
	// A repository run is judged again once it ends: stale head,
	// truncated reads. The report is journaled and returned with the run.
	report, ferr := s.session.Finish(ctx, result, s.journal)
	return Result{Run: result, Repo: &report}, errors.Join(runErr, ferr)
}

// taskObjective is what the run is given: the operator's objective, or, for a
// repository run, the pinned task, settings and instructions followed by it.
func taskObjective(s *repo.Session, objective string) string {
	if s == nil {
		return objective
	}
	return s.Objective
}
