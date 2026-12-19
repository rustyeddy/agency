package service

import (
	"context"

	"github.com/rustyeddy/agency/internal/workflow"
)

// Service is the transport-neutral application boundary. It coordinates
// agent workflows, while CLI/REST/(future MCP) adapt inputs and results.
type Service struct {
	config workflow.Config
	engine *workflow.Engine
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
