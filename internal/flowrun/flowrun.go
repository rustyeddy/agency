// Package flowrun runs one workflow of the catalog, its agents and approvals,
// from start to end in this process, and journals every step. It asks and prints
// nothing: the caller decides an approval and shows the progress. See
// docs/catalog.md.
package flowrun

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"sync/atomic"

	"github.com/rustyeddy/agency/engine"
	"github.com/rustyeddy/agency/engine/flow"
	"github.com/rustyeddy/agency/internal/catalog"
	"github.com/rustyeddy/agency/internal/journal"
	"github.com/rustyeddy/agency/internal/model"
	"github.com/rustyeddy/agency/internal/repo"
	"github.com/rustyeddy/agency/internal/tool"
	"github.com/rustyeddy/agency/internal/workflow"
)

// Options say what to run.
type Options struct {
	Catalog  catalog.Catalog
	Workflow string
	Journal  string          // Directory; required.
	Input    json.RawMessage // May be empty.
	Checkout string          // Of the target repository; empty means none.
	GitHub   string          // OWNER/NAME that Checkout must be a clone of.

	// Approve asks the operator. It is required if the workflow has an approval.
	Approve  func(context.Context, Approval) (Decision, error)
	Progress func(Event) // May be nil. Called from one goroutine.

	// Seams for tests: to point providers at a local server, and to make the
	// journal fail.
	onRuntime   func(*model.Runtime)
	wrapJournal func(journal.Journal) journal.Journal
}

// Approval is what the operator is asked to decide.
type Approval struct {
	Name, State string
	Step        uint64
	Outcomes    []string
	Input       json.RawMessage
	Outputs     map[string]json.RawMessage
}

// Decision is what the operator decided.
type Decision struct{ Outcome, Reason string }

// The statuses of a run.
const (
	statusRunning  = "running"
	statusFinished = "finished" // An end state was entered, whichever it is.
	statusFailed   = "failed"
	statusCanceled = "canceled"
)

// Result is what a run came to.
type Result struct {
	RunID      string                     `json:"run_id"`
	Workflow   string                     `json:"workflow"`
	Version    string                     `json:"workflow_version"`
	Status     string                     `json:"status"`      // finished, failed or canceled.
	FinalState string                     `json:"final_state"` // The last state entered.
	Steps      uint64                     `json:"steps"`       // Agent and approval steps begun.
	Outputs    map[string]json.RawMessage `json:"outputs"`     // Latest, by state.
	Error      string                     `json:"error,omitempty"`
}

// ErrNotAnswered is returned by Approve when the operator gave no decision.
var ErrNotAnswered = errors.New("the approval was not answered")

// Run runs a workflow. It returns a Result with an empty RunID and the error if
// the run was refused before it began. After that, it returns the result
// together with the error of a failed or canceled run.
func Run(ctx context.Context, o Options) (Result, error) {
	r, cleanup, err := prepare(ctx, o)
	defer cleanup()
	if err != nil {
		return Result{}, err
	}
	return r.run(ctx)
}

// runner is a run that nothing refused.
type runner struct {
	o       Options
	bundle  catalog.Bundle
	def     *engine.Definition[flow.Data]
	runtime *model.Runtime
	tools   map[string]workflow.ToolFunc
	journal *watched
	session *repo.Session // Nil without a repository.
}

// watched is the run's journal. It remembers the first write that failed, which
// fails the run whatever else went wrong, and whoever wrote the record.
type watched struct {
	journal.Journal
	failed atomic.Pointer[error]
}

func (w *watched) Append(rec journal.Record) error {
	err := w.Journal.Append(rec)
	if err != nil {
		first := err // Only a failed write puts an error on the heap.
		w.failed.CompareAndSwap(nil, &first)
	}
	return err
}

// err is the first write that failed, or nil.
func (w *watched) err() error {
	if err := w.failed.Load(); err != nil {
		return *err
	}
	return nil
}

// prepare does everything that can refuse a run, before anything is written to
// the journal or a model is called. The caller calls cleanup, also on error.
func prepare(ctx context.Context, o Options) (_ *runner, cleanup func(), err error) {
	cleanup = func() {}
	i := slices.IndexFunc(o.Catalog.Bundles, func(b catalog.Bundle) bool { return b.Workflow.ID == o.Workflow })
	if i < 0 {
		return nil, cleanup, fmt.Errorf("no workflow %q in the catalog", o.Workflow)
	}
	r := &runner{o: o, bundle: o.Catalog.Bundles[i]}
	states := r.bundle.Workflow.States
	approval := false
	for _, name := range slices.Sorted(maps.Keys(states)) {
		do := states[name].Do
		if do == nil {
			continue
		}
		if do.Worker != "" {
			return nil, cleanup, fmt.Errorf("workflow %q cannot run yet: state %q needs worker %q", o.Workflow, name, do.Worker)
		}
		approval = approval || do.Approval != ""
	}
	switch {
	case approval && o.Approve == nil:
		return nil, cleanup, fmt.Errorf("workflow %q has an approval step, and there is nobody to ask", o.Workflow)
	case o.Journal == "":
		return nil, cleanup, errors.New("a journal directory is required")
	case len(o.Input) > 0 && !json.Valid(o.Input):
		return nil, cleanup, errors.New("the input is not valid JSON")
	}
	if r.def, err = r.bundle.Workflow.Compile(); err != nil {
		return nil, cleanup, err
	}

	// The catalog was validated already, and there is no ordered workflow to
	// validate the configuration with.
	c := config(o.Catalog.Operator, r.bundle)
	workDir := ""
	if o.Checkout != "" {
		local, err := repo.Open(ctx, o.Checkout)
		if err != nil {
			return nil, cleanup, err
		}
		if err := local.OnlyOrigin(ctx, "github.com/"+o.GitHub); err != nil {
			return nil, cleanup, err
		}
		if r.session, err = repo.Prepare(ctx, repo.Options{Path: o.Checkout}); err != nil {
			return nil, cleanup, err
		}
		if err := r.session.CheckJournal(o.Journal); err != nil {
			return nil, cleanup, err
		}
		c.Context = r.session.Objective
		// A plan provider's CLI reads the pinned commit, never the checkout.
		if c.UsesPlanProvider() {
			dir, remove, err := r.session.Snapshot(ctx)
			if err != nil {
				return nil, cleanup, err
			}
			workDir, cleanup = dir, remove
		}
	}
	if r.runtime, err = model.NewIn(c, os.Getenv, workDir); err != nil {
		return nil, cleanup, fmt.Errorf("model runtime: %w", err)
	}
	var target *tool.Repo
	if r.session != nil {
		target = r.session.ToolRepo()
		r.runtime.Vars = target.Vars
	}
	if r.tools, err = tool.BuildIn(c, os.LookupEnv, target); err != nil {
		return nil, cleanup, fmt.Errorf("tools: %w", err)
	}
	if r.session != nil {
		for id, fn := range r.tools {
			r.tools[id] = r.session.Observe(id, fn)
		}
	}
	files, err := journal.Open(o.Journal)
	if err != nil {
		return nil, cleanup, err
	}
	r.journal = &watched{Journal: files}
	if o.wrapJournal != nil {
		r.journal.Journal = o.wrapJournal(files)
	}
	r.runtime.Journal = r.journal
	if o.onRuntime != nil {
		o.onRuntime(r.runtime)
	}
	return r, cleanup, nil
}

// config is the model runtime's configuration: what the operator decides, and
// the bundle's agents and skills.
func config(o catalog.Operator, b catalog.Bundle) workflow.Config {
	c := workflow.Config{Authority: o.Authority, LLM: o.LLM, Roles: o.Roles, Limits: o.Limits, Tools: o.Tools}
	for _, name := range slices.Sorted(maps.Keys(b.Agents)) {
		a := b.Agents[name]
		c.Agents = append(c.Agents, workflow.Agent{ID: name, Role: a.Role, Skills: a.Skills, Tools: a.Tools})
	}
	for _, id := range slices.Sorted(maps.Keys(b.Skills)) {
		c.Skills = append(c.Skills, b.Skills[id])
	}
	return c
}

// run runs the workflow to an end state, an error or a cancellation.
func (r *runner) run(ctx context.Context) (Result, error) {
	sw := workflow.StartStopwatch(nil)
	res := Result{RunID: rand.Text(), Workflow: r.o.Workflow, Version: r.bundle.Workflow.Version,
		Status: statusRunning, Outputs: map[string]json.RawMessage{}}
	rec := r.runRecord(res.RunID, sw)
	if err := r.append("run", res.RunID, 1, sw.Started, rec); err != nil {
		return Result{}, err // The run did not begin.
	}
	defer r.runtime.FinishRun(res.RunID)
	r.progress(RunStarted{RunID: res.RunID, Limits: r.runtime.Limits()})

	err := r.drive(ctx, &res)
	switch {
	case err == nil:
		res.Status = statusFinished
	case r.journal.err() == nil && (ctx.Err() != nil || errors.Is(err, ErrNotAnswered)):
		res.Status, res.Error = statusCanceled, err.Error()
	default:
		res.Status, res.Error = statusFailed, err.Error()
	}
	rec.FinishedAt, rec.ElapsedNS = sw.Stop()
	rec.Status, rec.Error = res.Status, res.Error
	rec.FinalState, rec.Steps = res.FinalState, &res.Steps
	if jerr := r.append("run", res.RunID, 2, rec.FinishedAt, rec); jerr != nil {
		err = errors.Join(err, jerr)
		res.Status, res.Error = statusFailed, err.Error()
	}
	return res, err
}

// drive gives the machine one event after another until it enters an end state.
func (r *runner) drive(ctx context.Context, res *Result) error {
	machine := r.def.New(flow.StateNew, flow.Data{})
	event := engine.Event{Type: flow.EventStart, Data: r.o.Input}
	for revision := uint64(0); ; revision++ {
		d, err := machine.Decide(event, revision)
		if err != nil {
			return err
		}
		if !d.Handled {
			return fmt.Errorf("internal error: state %q does not handle event %q", d.From, event.Type)
		}
		if err := machine.Commit(d); err != nil {
			return err
		}
		res.FinalState = string(d.To)
		maps.Copy(res.Outputs, d.Data.Outputs)
		if r.bundle.Workflow.States[res.FinalState].End {
			return nil
		}
		if len(d.Actions) != 1 {
			return fmt.Errorf("internal error: state %q requested %d actions", res.FinalState, len(d.Actions))
		}
		var req flow.Request
		if err := json.Unmarshal(d.Actions[0].Data, &req); err != nil {
			return fmt.Errorf("internal error: request of state %q: %w", res.FinalState, err)
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		res.Steps++
		outcome, output, err := r.step(ctx, res.RunID, d.Actions[0].Type, req)
		if err != nil {
			return fmt.Errorf("step %d (%s): %w", req.Step, req.State, err)
		}
		data, err := json.Marshal(flow.Report{Step: req.Step, Output: output})
		if err != nil {
			return err
		}
		event = engine.Event{Type: engine.EventType(outcome), Data: data}
	}
}

func (r *runner) runRecord(id string, sw workflow.Stopwatch) runRecord {
	rec := runRecord{
		Run: workflow.Run{ID: id, Workflow: r.o.Workflow, Objective: objective(r.o.Input), Mode: "catalog",
			Status: statusRunning, StartedAt: sw.Started, Results: []workflow.Result{}},
		Version: r.bundle.Workflow.Version,
	}
	if s := r.session; s != nil {
		rec.Repository, rec.Branch, rec.Base = s.Repo.Remote, s.Branch, s.Base
	}
	return rec
}

// objective is the input as text: a JSON string's own, else compact JSON. It is
// empty without an input.
func objective(input json.RawMessage) string {
	if len(input) == 0 {
		return ""
	}
	var s *string // Stays nil for null, which is not a string.
	if json.Unmarshal(input, &s) == nil && s != nil {
		return *s
	}
	var b bytes.Buffer
	if json.Compact(&b, input) != nil {
		return string(input)
	}
	return b.String()
}
