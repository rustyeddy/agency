package flowrun

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/rustyeddy/agency/engine/flow"
	"github.com/rustyeddy/agency/internal/journal"
	"github.com/rustyeddy/agency/internal/model"
	"github.com/rustyeddy/agency/internal/workflow"
)

// Event is the progress of a run: a RunStarted, a StepStarted or a StepEnded.
// None holds text of a model.
type Event interface{ event() }

// RunStarted is sent once, after the run's first record was written and before
// its first step.
type RunStarted struct {
	RunID  string
	Limits workflow.Limits // In force, with the defaults filled in.
}

// StepStarted is sent before a step is carried out.
type StepStarted struct {
	RunID string
	Step  uint64
	State string
	Name  string // Of the agent or approval.
	// Of an agent, and its route; all empty for an approval.
	Role, Provider, Model string
}

// StepEnded is sent after a step, once its record was written or could not be.
type StepEnded struct {
	Step    uint64
	State   string
	Name    string
	Outcome string // Empty if it failed.
	Failed  bool
	Elapsed time.Duration
}

func (RunStarted) event()  {}
func (StepStarted) event() {}
func (StepEnded) event()   {}

// The statuses of a step, besides canceled.
const (
	stepSucceeded = "succeeded"
	kindAgent     = "agent"
	kindApproval  = "approval"
)

// runRecord is the payload of a run record.
type runRecord struct {
	workflow.Run
	Version    string  `json:"workflow_version"`
	FinalState string  `json:"final_state,omitempty"`
	Steps      *uint64 `json:"steps,omitempty"` // Set at the end.
	Repository string  `json:"repository,omitempty"`
	Branch     string  `json:"base_branch,omitempty"`
	Base       string  `json:"base_commit,omitempty"`
}

// stepRecord is the payload of a step record.
type stepRecord struct {
	RunID  string               `json:"run_id"`
	Step   uint64               `json:"step"`
	State  string               `json:"state"`
	Kind   string               `json:"kind"` // agent or approval.
	Name   string               `json:"name"`
	Role   string               `json:"role,omitempty"`
	Skills *[]workflow.SkillRef `json:"skills,omitempty"` // Of an agent.

	Status     string          `json:"status"` // succeeded, failed or canceled.
	Outcome    string          `json:"outcome,omitempty"`
	Reason     *string         `json:"reason,omitempty"` // Of a succeeded step, even if empty.
	Output     json.RawMessage `json:"output,omitempty"`
	Error      string          `json:"error,omitempty"`
	StartedAt  time.Time       `json:"started_at"`
	FinishedAt time.Time       `json:"finished_at"`
	ElapsedNS  *int64          `json:"elapsed_ns,omitempty"`
}

// step carries out one action and records it. It returns the outcome and output
// to report to the machine, only if the record was written.
func (r *runner) step(ctx context.Context, runID, action string, req flow.Request) (string, json.RawMessage, error) {
	sw := workflow.StartStopwatch(nil)
	rec := stepRecord{RunID: runID, Step: req.Step, State: req.State, Name: req.Name, StartedAt: sw.Started}
	started := StepStarted{RunID: runID, Step: req.Step, State: req.State, Name: req.Name}

	var carryOut func() error
	switch action {
	case flow.ActionAgent:
		a := r.bundle.Agents[req.Name]
		llm, _, _ := r.o.Catalog.Operator.Route(a.Role)
		started.Role, started.Provider, started.Model = a.Role, llm.Provider, llm.Model
		skills, refs := []workflow.Skill{}, []workflow.SkillRef{}
		for _, id := range a.Skills {
			s := r.bundle.Skills[id]
			sum := sha256.Sum256([]byte(s.Instructions))
			skills = append(skills, s)
			refs = append(refs, workflow.SkillRef{ID: s.ID, SHA256: hex.EncodeToString(sum[:])})
		}
		rec.Kind, rec.Role, rec.Skills = kindAgent, a.Role, &refs
		carryOut = func() error {
			answer, err := r.runtime.Answer(ctx, model.AgentStep{
				RunID: runID, Step: req.Step, State: req.State,
				Agent:        workflow.Agent{ID: req.Name, Role: a.Role, Skills: a.Skills, Tools: a.Tools},
				Instructions: a.Instructions, Skills: skills,
				Outcomes: req.Outcomes, Input: req.Input, Outputs: req.Outputs,
			}, r.callTool)
			if err != nil {
				return err
			}
			rec.Outcome, rec.Reason = answer.Outcome, &answer.Reason
			rec.Output, err = json.Marshal(answer)
			return err
		}
	case flow.ActionApproval:
		rec.Kind = kindApproval
		carryOut = func() error {
			d, err := r.o.Approve(ctx, Approval{Name: req.Name, State: req.State, Step: req.Step,
				Outcomes: slices.Clone(req.Outcomes), Input: req.Input, Outputs: req.Outputs})
			if err != nil {
				return err
			}
			if !slices.Contains(req.Outcomes, d.Outcome) {
				return fmt.Errorf("approval %s: outcome %q is not one of %q", req.Name, d.Outcome, req.Outcomes)
			}
			rec.Outcome, rec.Reason = d.Outcome, &d.Reason
			rec.Output, err = json.Marshal(struct {
				Outcome string `json:"outcome"`
				Reason  string `json:"reason"`
			}{d.Outcome, d.Reason})
			return err
		}
	default:
		return "", nil, fmt.Errorf("internal error: unknown action %q", action)
	}

	r.progress(started)
	err := carryOut()
	if err == nil {
		err = ctx.Err()
	}
	// A record of the step's calls that was not written fails it, even if
	// the step itself went on.
	broken := r.journal.err()
	if broken != nil && !errors.Is(err, broken) {
		err = errors.Join(err, fmt.Errorf("journal: %w", broken))
	}
	rec.FinishedAt, rec.ElapsedNS = sw.Stop()
	rec.Status = stepSucceeded
	if err != nil {
		rec.Status, rec.Error = statusFailed, err.Error()
		if broken == nil && (ctx.Err() != nil || errors.Is(err, ErrNotAnswered)) {
			rec.Status = statusCanceled
		}
		rec.Outcome, rec.Reason, rec.Output = "", nil, nil
	}
	if jerr := r.append("step", fmt.Sprintf("%s/step-%d", runID, req.Step), 1, rec.StartedAt, rec); jerr != nil {
		err = errors.Join(err, jerr)
	}
	ended := StepEnded{Step: req.Step, State: req.State, Name: req.Name, Failed: err != nil}
	if err == nil {
		ended.Outcome = rec.Outcome
	}
	if rec.ElapsedNS != nil {
		ended.Elapsed = time.Duration(*rec.ElapsedNS)
	}
	r.progress(ended)
	if err != nil {
		return "", nil, err
	}
	return rec.Outcome, rec.Output, nil
}

// callTool runs a tool of the run. The runtime refuses those an agent does not
// declare.
func (r *runner) callTool(ctx context.Context, id string, in json.RawMessage) (json.RawMessage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	fn, ok := r.tools[id]
	if !ok {
		return nil, fmt.Errorf("%w: tool %q is not connected", workflow.ErrToolRefused, id)
	}
	return fn(ctx, in)
}

func (r *runner) progress(e Event) {
	if r.o.Progress != nil {
		r.o.Progress(e)
	}
}

// append writes one record of the run.
func (r *runner) append(kind, id string, revision int, at time.Time, payload any) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	rec := journal.Record{ID: id, Kind: kind, Revision: revision, RevisionID: journal.RevisionID(id, revision),
		SchemaVersion: journal.SchemaVersion, CreatedAt: at, Payload: data}
	if revision > 1 {
		rec.SupersedesRevisionID = journal.RevisionID(id, revision-1)
	}
	if err := r.journal.Append(rec); err != nil {
		return fmt.Errorf("journal: %w", err)
	}
	return nil
}
