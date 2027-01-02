package flowrun

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/rustyeddy/agency/engine"
	"github.com/rustyeddy/agency/engine/durable"
	"github.com/rustyeddy/agency/engine/flow"
	"github.com/rustyeddy/agency/internal/catalog"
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
	kindWorker    = "worker"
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
	// Registered says that the run, which is a Host's, is of a registered
	// workflow. It decides how the run is checked when it is taken up again.
	Registered bool `json:"registered,omitempty"`
	// Of revision 1 only: what a resumed run needs besides the fields above.
	Bundle *savedBundle    `json:"bundle,omitempty"`
	Input  json.RawMessage `json:"input,omitempty"`
	// InputStored says that Input is a reference. A run saved before content
	// was stored has its input inline, and it may look like one.
	InputStored bool `json:"input_stored,omitempty"`
	// Request is the one of StartOnce that began the run.
	Request *requestRecord `json:"request,omitempty"`
}

// savedBundle is a catalog.Bundle as a run record keeps it.
type savedBundle struct {
	Description string                    `json:"description"`
	Workflow    flow.Definition           `json:"workflow"`
	Agents      map[string]catalog.Agent  `json:"agents"`
	Skills      map[string]workflow.Skill `json:"skills"`
}

func saveBundle(b catalog.Bundle) *savedBundle {
	return &savedBundle{Description: b.Description, Workflow: b.Workflow, Agents: b.Agents, Skills: b.Skills}
}

func (b savedBundle) bundle(dir string) catalog.Bundle {
	return catalog.Bundle{Dir: dir, Description: b.Description, Workflow: b.Workflow, Agents: b.Agents, Skills: b.Skills}
}

// stepRecord is the payload of a step record.
type stepRecord struct {
	RunID  string               `json:"run_id"`
	Step   uint64               `json:"step"`
	State  string               `json:"state"`
	Kind   string               `json:"kind"` // agent, approval or worker.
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

	// Of a worker step only.
	Worker      string             `json:"worker,omitempty"`  // Who claimed it last.
	Attempt     int                `json:"attempt,omitempty"` // Of that claim.
	Settlements []recordSettlement `json:"settlements,omitempty"`
}

// adapter carries out the agent and approval actions of one run.
type adapter struct {
	r     *runner
	runID string
}

// Execute carries out the step and records it.
func (a adapter) Execute(ctx context.Context, action engine.ScheduledAction) (durable.Completion, error) {
	req, err := a.request(action)
	if err != nil {
		return durable.Completion{}, err
	}
	// The wait for the daily cap and for a slot is before the step, so it is in
	// no record, and a run canceled while it waits has no step record.
	if a.r.admit != nil && action.Action.Type == flow.ActionAgent {
		release, err := a.r.admit(ctx)
		if err != nil {
			return durable.Completion{}, err
		}
		defer release()
	}
	outcome, output, err := a.r.step(ctx, a.runID, action.Action.Type, req, a.r.o.Approve)
	if err != nil {
		return durable.Completion{}, a.fail(req, err)
	}
	return a.completion(req, outcome, output)
}

// Reconcile looks for the record of a step that succeeded: the process ended
// between that record and the commit. Any other step is carried out again,
// which is safe, as agent tools only read and an approval has no effect of its
// own.
func (a adapter) Reconcile(_ context.Context, action engine.ScheduledAction) (durable.Reconciliation, error) {
	var none durable.Reconciliation
	req, err := a.request(action)
	if err != nil {
		return none, err
	}
	last, err := a.r.journal.Latest("step", stepID(a.runID, req.Step))
	if errors.Is(err, journal.ErrNotFound) {
		return durable.Reconciliation{Outcome: durable.NotDone}, nil
	}
	var rec stepRecord
	if err == nil {
		err = json.Unmarshal(last.Payload, &rec)
	}
	if err != nil {
		return none, a.fail(req, fmt.Errorf("journal: %w", err))
	}
	if rec.Status != stepSucceeded {
		return durable.Reconciliation{Outcome: durable.NotDone}, nil
	}
	c, err := a.completion(req, rec.Outcome, rec.Output)
	if err != nil {
		return none, err
	}
	return durable.Reconciliation{Outcome: durable.Done, Completion: c}, nil
}

func (a adapter) request(action engine.ScheduledAction) (flow.Request, error) {
	var req flow.Request
	if err := json.Unmarshal(action.Action.Data, &req); err != nil {
		a.r.cause = fmt.Errorf("internal error: request of action %q: %w", action.ID, err)
		return req, a.r.cause
	}
	return req, nil
}

// fail keeps the error of a step, which is the run's.
func (a adapter) fail(req flow.Request, err error) error {
	a.r.cause = fmt.Errorf("step %d (%s): %w", req.Step, req.State, err)
	return a.r.cause
}

// completion reports the outcome of a step to the machine.
func (a adapter) completion(req flow.Request, outcome string, output json.RawMessage) (durable.Completion, error) {
	c, err := completionOf(req, outcome, output)
	if err != nil {
		return c, a.fail(req, err)
	}
	return c, nil
}

// StateResult is the result of a worker or approval step, as the outputs of a
// run keep it by state. That of an agent step is a model.Answer, which has the
// same members.
type StateResult struct {
	Outcome string          `json:"outcome"`
	Reason  string          `json:"reason"`
	Output  json.RawMessage `json:"output,omitempty"`
}

func completionOf(req flow.Request, outcome string, output json.RawMessage) (durable.Completion, error) {
	data, err := json.Marshal(flow.Report{Step: req.Step, Output: output})
	if err != nil {
		return durable.Completion{}, err
	}
	return durable.Completion{Result: engine.Result{Type: engine.EventType(outcome), Data: data}}, nil
}

func stepID(runID string, step uint64) string { return fmt.Sprintf("%s/step-%d", runID, step) }

// step carries out one action and records it. It returns the outcome and output
// to report to the machine, only if the record was written. approve answers an
// approval.
func (r *runner) step(ctx context.Context, runID, action string, req flow.Request,
	approve func(context.Context, Approval) (Decision, error)) (string, json.RawMessage, error) {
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
			input, outputs, err := r.values(req)
			if err != nil {
				return err
			}
			answer, err := r.runtime.Answer(ctx, model.AgentStep{
				RunID: runID, Step: req.Step, State: req.State,
				Agent:        workflow.Agent{ID: req.Name, Role: a.Role, Skills: a.Skills, Tools: a.Tools},
				Instructions: a.Instructions, Skills: skills,
				Outcomes: req.Outcomes, Input: input, Outputs: outputs,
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
			input, outputs, err := r.values(req)
			if err != nil {
				return err
			}
			d, err := approve(ctx, Approval{Name: req.Name, State: req.State, Step: req.Step,
				Outcomes: slices.Clone(req.Outcomes), Input: input, Outputs: outputs})
			if err != nil {
				return err
			}
			if !slices.Contains(req.Outcomes, d.Outcome) {
				return fmt.Errorf("approval %s: outcome %q is not one of %q", req.Name, d.Outcome, req.Outcomes)
			}
			rec.Outcome, rec.Reason = d.Outcome, &d.Reason
			rec.Output, err = json.Marshal(StateResult{Outcome: d.Outcome, Reason: d.Reason})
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
	// From here on the output is what the record and the machine keep: a
	// reference if it is large.
	if err == nil {
		if rec.Output, err = r.content.Put(rec.Output); err != nil {
			err = fmt.Errorf("the output of state %q: %w", req.State, err)
		}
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
			r.interrupted = true
		}
		rec.Outcome, rec.Reason, rec.Output = "", nil, nil
	}
	if jerr := r.appendStep(stepID(runID, req.Step), rec); jerr != nil {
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

// values are the input and outputs of a request, with what is stored read. They
// are for an agent or the operator only: no record or state holds them.
func (r *runner) values(req flow.Request) (json.RawMessage, map[string]json.RawMessage, error) {
	input := req.Input
	if r.inputStored {
		var err error
		if input, err = r.content.Get(input); err != nil {
			return nil, nil, fmt.Errorf("the input: %w", err)
		}
	}
	// An output is always an object of an agent's or approval's own members, so
	// an inline one of an older run cannot look like a reference.
	outputs := maps.Clone(req.Outputs)
	for _, state := range slices.Sorted(maps.Keys(outputs)) {
		var err error
		if outputs[state], err = r.content.Get(outputs[state]); err != nil {
			return nil, nil, fmt.Errorf("the output of state %q: %w", state, err)
		}
	}
	return input, outputs, nil
}

// appendStep writes a step's record: the first revision of its ID, or the next
// one if the step was carried out before.
func (r *runner) appendStep(id string, rec stepRecord) error {
	revision := 1
	switch last, err := r.journal.Latest("step", id); {
	case err == nil:
		revision = last.Revision + 1
	case !errors.Is(err, journal.ErrNotFound):
		return fmt.Errorf("journal: %w", err)
	}
	return r.append("step", id, revision, rec.StartedAt, rec)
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
