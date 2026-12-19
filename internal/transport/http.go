// Package transport adapts the application service to external protocols.
package transport

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/rustyeddy/agency/internal/service"
	"github.com/rustyeddy/agency/internal/workflow"
)

// Handler exposes the manager namespace. Runs are synchronous
// and request-scoped; this initial service does not retain run history.
func Handler(s *service.Service) http.Handler {
	c := s.Config()
	mux := http.NewServeMux()
	// The catalog lists tools by ID and description only: command paths and
	// environment names stay out of an unauthenticated API.
	type toolInfo struct {
		ID          string `json:"id"`
		Description string `json:"description"`
	}
	tools := []toolInfo{}
	for _, t := range c.Tools {
		tools = append(tools, toolInfo{t.ID, t.Description})
	}
	mux.HandleFunc("GET /api/health", func(w http.ResponseWriter, r *http.Request) {
		write(w, http.StatusOK, map[string]any{"ok": true, "mode": "dry-run"})
	})
	for name, value := range map[string]any{"agents": c.Agents, "skills": c.Skills, "tools": tools, "workflows": c.Workflows} {
		mux.HandleFunc("GET /api/manager/"+name, func(w http.ResponseWriter, r *http.Request) { write(w, http.StatusOK, value) })
	}
	mux.HandleFunc("POST /api/manager/runs", func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Workflow  string `json:"workflow"`
			Objective string `json:"objective"`
		}
		d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
		d.DisallowUnknownFields()
		if err := d.Decode(&request); err != nil {
			write(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		if err := d.Decode(new(any)); err != io.EOF {
			write(w, http.StatusBadRequest, map[string]string{"error": "expected one JSON request"})
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), time.Minute)
		defer cancel()

		run, err := s.Run(ctx, request.Workflow, request.Objective)
		if errors.Is(err, workflow.ErrUnknownWorkflow) {
			write(w, http.StatusNotFound, map[string]string{"error": err.Error()})
			return
		}
		if err != nil {
			write(w, http.StatusInternalServerError, run)
			return
		}
		write(w, http.StatusOK, run)
	})
	return mux
}

func write(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}
