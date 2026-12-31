package model

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/rustyeddy/agency/internal/journal"
	"github.com/rustyeddy/agency/internal/llm"
	"github.com/rustyeddy/agency/internal/workflow"
)

// reserveTools counts k requested tool calls against the run's cap before any
// of them runs, and returns the run-wide number of the first. Refused calls
// count too, so a model cannot loop on refusals.
func (r *Runtime) reserveTools(runID string, k int) (first int, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	l := r.ledgerLocked(runID)
	if l.toolCalls+k > r.limits.MaxToolCallsPerRun {
		return 0, fmt.Errorf("%w: %d tool calls requested with %d of %d used", ErrBudgetExceeded, k, l.toolCalls, r.limits.MaxToolCallsPerRun)
	}
	l.toolCalls += k
	return l.toolCalls - k + 1, nil
}

// runTools executes one model response's tool calls in order, only through
// callTool. A refused, invalid or failed call is journaled and returned to the
// model as an error result. A journal failure, cancellation or an exceeded
// cap ends the run.
func (r *Runtime) runTools(ctx context.Context, task job, modelCall int, calls []llm.ToolCall, callTool workflow.CallTool, serves *servedBy) ([]llm.ToolResult, error) {
	first, err := r.reserveTools(task.RunID, len(calls))
	if err != nil {
		return nil, fmt.Errorf("agent %s: %w", task.Agent.ID, err)
	}
	results := make([]llm.ToolResult, len(calls))
	for i, c := range calls {
		sw := workflow.StartStopwatch(r.Clock)
		var out json.RawMessage
		if callTool == nil {
			err = fmt.Errorf("%w: no tool caller", workflow.ErrToolRefused)
		} else {
			out, err = callTool(ctx, c.Name, c.Input)
		}
		rec := toolRecord{RunID: task.RunID, AgentID: task.Agent.ID, Step: task.step, State: task.state, Tool: c.Name, ModelCall: modelCall, ToolCall: first + i,
			CallID: c.ID, Arguments: c.Input, Status: "ok", StartedAt: sw.Started}
		if serves != nil {
			rec.Evidence, rec.Billing, rec.Provider, rec.Model, rec.Role = true, serves.billing, serves.provider, serves.model, task.Agent.Role
		}
		switch {
		case ctx.Err() != nil:
			rec.Status, err = "canceled", ctx.Err()
		case errors.Is(err, workflow.ErrToolRefused):
			rec.Status = "refused"
		case err != nil:
			rec.Status = "failed"
		}
		if err != nil {
			rec.Error = err.Error()
		}
		if len(out) > 0 {
			sum := sha256.Sum256(out)
			rec.OutputSHA256, rec.OutputBytes = hex.EncodeToString(sum[:]), len(out)
			var cr struct {
				ExitCode        *int `json:"exit_code"`
				StdoutTruncated bool `json:"stdout_truncated"`
				StderrTruncated bool `json:"stderr_truncated"`
			}
			if json.Unmarshal(out, &cr) == nil {
				rec.ExitCode, rec.Truncated = cr.ExitCode, cr.StdoutTruncated || cr.StderrTruncated
			}
		}
		rec.FinishedAt, rec.ElapsedNS = sw.Stop()
		if rec.ElapsedNS != nil {
			ms := *rec.ElapsedNS / int64(time.Millisecond)
			rec.DurationMS = &ms
		}
		if jerr := r.journalTool(rec); jerr != nil {
			return nil, errors.Join(err, jerr)
		}
		if rec.Status == "canceled" {
			return nil, err
		}
		slog.Info("tool call", "run", task.RunID, "agent", task.Agent.ID, "tool", c.Name, "status", rec.Status, "elapsed_ns", orUnknown(rec.ElapsedNS))
		results[i] = toolResult(c.ID, out, err)
	}
	return results, nil
}

// toolResult formats what the model sees. Output of a command is labeled as
// untrusted evidence; errors are the engine's own messages.
func toolResult(id string, out json.RawMessage, err error) llm.ToolResult {
	res := llm.ToolResult{CallID: id, IsError: err != nil}
	if len(out) > 0 {
		res.Content = untrustedNote + string(out)
	}
	if err != nil {
		if res.Content != "" {
			res.Content += "\n"
		}
		res.Content += "error: " + err.Error()
	}
	return res
}

// toolRecord is the payload of a tool_call journal record. Environment
// values are never recorded.
type toolRecord struct {
	RunID        string          `json:"run_id"`
	AgentID      string          `json:"agent_id"`
	Step         uint64          `json:"step,omitempty"`  // Of an Answer's workflow step.
	State        string          `json:"state,omitempty"` // Likewise.
	Tool         string          `json:"tool"`
	ModelCall    int             `json:"model_call"` // The model call that requested it.
	ToolCall     int             `json:"tool_call"`  // Nth tool call of the run.
	CallID       string          `json:"call_id"`    // The provider's ID for the call.
	Arguments    json.RawMessage `json:"arguments"`
	Status       string          `json:"status"` // ok, failed, refused or canceled.
	Error        string          `json:"error,omitempty"`
	ExitCode     *int            `json:"exit_code,omitempty"`
	OutputSHA256 string          `json:"output_sha256,omitempty"`
	OutputBytes  int             `json:"output_bytes"`
	Truncated    bool            `json:"truncated,omitempty"`
	StartedAt    time.Time       `json:"started_at"`
	FinishedAt   time.Time       `json:"finished_at"`
	// DurationMS is ElapsedNS in whole milliseconds, null when unknown. In
	// records without elapsed_ns it was the difference of the two timestamps.
	DurationMS *int64 `json:"duration_ms"`
	// ElapsedNS is the call's duration on a monotonic clock, in nanoseconds.
	ElapsedNS *int64 `json:"elapsed_ns,omitempty"`

	// Evidence is true for a read agency made itself, before a plan provider's
	// call, for the CLI (model_call is then 0). Billing, Provider, Model and
	// Role say which plan call it served, so metrics can attribute it.
	Evidence bool   `json:"evidence,omitempty"`
	Billing  string `json:"billing,omitempty"`
	Provider string `json:"provider,omitempty"`
	Model    string `json:"model,omitempty"`
	Role     string `json:"role,omitempty"`
}

// servedBy names the plan call a pre-read is for.
type servedBy struct{ billing, provider, model string }

func (r *Runtime) journalTool(p toolRecord) error {
	if r.Journal == nil {
		return nil
	}
	data, err := json.Marshal(p)
	if err != nil {
		return err
	}
	id := fmt.Sprintf("%s/%s/tool-%d", p.RunID, p.AgentID, p.ToolCall)
	return r.Journal.Append(journal.Record{ID: id, Kind: "tool_call", Revision: 1, RevisionID: journal.RevisionID(id, 1),
		SchemaVersion: journal.SchemaVersion, CreatedAt: p.StartedAt, Payload: data})
}
