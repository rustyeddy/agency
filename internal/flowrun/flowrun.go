// Package flowrun runs one workflow of the catalog, its agents and approvals,
// in this process, and journals every step. The state of a run is saved, so one
// that did not finish can be resumed. It asks and prints nothing: the caller
// decides an approval and shows the progress. See docs/catalog.md.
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
	"path/filepath"
	"slices"
	"sync/atomic"

	"github.com/rustyeddy/agency/engine"
	"github.com/rustyeddy/agency/engine/durable"
	"github.com/rustyeddy/agency/engine/flow"
	"github.com/rustyeddy/agency/internal/catalog"
	"github.com/rustyeddy/agency/internal/content"
	"github.com/rustyeddy/agency/internal/journal"
	"github.com/rustyeddy/agency/internal/model"
	"github.com/rustyeddy/agency/internal/repo"
	"github.com/rustyeddy/agency/internal/tool"
	"github.com/rustyeddy/agency/internal/workflow"
)

// Options say what to run.
type Options struct {
	Catalog  catalog.Catalog
	Workflow string          // Ignored by Resume.
	Journal  string          // Directory; required.
	Input    json.RawMessage // May be empty. Ignored by Resume.
	Checkout string          // Of the target repository; empty means none.
	GitHub   string          // OWNER/NAME that Checkout must be a clone of.

	// Approve asks the operator. It is required if the workflow has an approval.
	Approve  func(context.Context, Approval) (Decision, error)
	Progress func(Event) // May be nil. Called from one goroutine.

	// Seams for tests: to point providers at a local server, and to make the
	// journal fail.
	onRuntime   func(*model.Runtime)
	wrapJournal func(journal.Journal) journal.Journal

	// hosted says that the run is a Host's: its approvals are decided from
	// outside, and it has a mode and a store of its own.
	hosted bool
	// countCall is given the payload of every model_call record before it is
	// written; nil unless a Host has a daily cap.
	countCall func(json.RawMessage) error
	// registered says that the workflow is a registered one, not of the catalog.
	registered bool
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

const (
	// storeDir holds the saved state of the runs, below the journal directory.
	storeDir = "catalog-runs"
	// hostedStoreDir holds that of the runs of a Host, so that those and the
	// others never take up each other's runs.
	hostedStoreDir = "hosted-runs"
	// The modes of a run record.
	modeCatalog = "catalog"
	modeHosted  = "hosted"
	// stateVersion names the form of that state.
	stateVersion = "catalog-run/1"
	startEventID = "start"
	// contentDir holds the large values of all runs, below the journal directory.
	contentDir = "content"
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
// the run was refused before it began, or if another process resumed it before
// its first step. Otherwise it returns the result together with the error of a
// failed or canceled run.
func Run(ctx context.Context, o Options) (Result, error) {
	i := bundleIndex(o.Catalog, o.Workflow)
	if i < 0 {
		return Result{}, fmt.Errorf("no workflow %q in the catalog", o.Workflow)
	}
	r, cleanup, err := prepare(ctx, o, o.Catalog.Bundles[i], repo.Options{})
	defer cleanup()
	if err != nil {
		return Result{}, err
	}

	s, err := r.begin()
	if err != nil {
		return Result{}, err // The run did not begin.
	}
	defer r.runtime.FinishRun(s.record.ID)
	if err := r.openNew(&s); err != nil {
		return Result{}, err
	}
	if s.instance != nil {
		defer func() { _ = s.instance.Close() }()
	}
	return r.carryOn(ctx, s)
}

// begin writes the first record of a new run, and returns its session, which has
// no instance yet.
func (r *runner) begin() (session, error) {
	// A large input is stored before the first record, which refers to it.
	var err error
	if r.o.Input, err = r.content.Put(r.o.Input); err != nil {
		return session{}, fmt.Errorf("the input: %w", err)
	}
	// Put returns nothing that looks like a reference but its own.
	r.inputStored = content.IsReference(r.o.Input)
	sw := workflow.StartStopwatch(nil)
	id := rand.Text()
	rec := r.runRecord(id, sw)
	first := rec
	first.Bundle, first.Input, first.InputStored = saveBundle(r.bundle), r.o.Input, r.inputStored
	first.Request = r.request
	if err := r.append("run", id, 1, sw.Started, first); err != nil {
		return session{}, err
	}
	var before int64 // No earlier session.
	return session{record: rec, watch: sw, revision: 2, before: &before}, nil
}

// openNew gives the session of begin its instance, or why there is none. The
// error says that the run is another process's: the first record makes it one
// that can be resumed, so another process may have taken it up by now. Its
// records are then that process's to write.
func (r *runner) openNew(s *session) error {
	id := s.record.ID
	inst, err := r.open(id)
	if errors.Is(err, durable.ErrLocked) {
		return errUnderWay(id)
	}
	if err == nil {
		var revision int
		if _, revision, err = latestRun(r.journal, id); err == nil && revision != 1 {
			_ = inst.Close()
			return fmt.Errorf("run %s was resumed by another process", id)
		}
	}
	s.instance, s.openErr = inst, err
	return nil
}

func bundleIndex(c catalog.Catalog, id string) int {
	return slices.IndexFunc(c.Bundles, func(b catalog.Bundle) bool { return b.Workflow.ID == id })
}

// runner is a run that nothing refused.
type runner struct {
	o       Options
	bundle  catalog.Bundle
	def     *engine.Definition[flow.Data]
	runtime *model.Runtime
	tools   map[string]workflow.ToolFunc
	journal *watched
	content content.Store
	// inputStored says that the run's input is a reference.
	inputStored bool
	// request is kept by the first record; nil unless StartOnce begins the run.
	request *requestRecord
	session *repo.Session // Nil without a repository.
	// cause is the error of an adapter, which the durable runner wraps in its
	// own texts.
	cause error

	// Of a hosted run only, else nil. admit waits until an agent step may start,
	// as the slots and the daily cap of all runs allow. stepped is called after
	// every step of the durable runner. idle waits while there is nothing to do.
	// hold keeps reports of workers out until it is released.
	admit   func(context.Context) (release func(), err error)
	stepped func()
	idle    func(context.Context) error
	hold    func() (release func())

	// interrupted says that a step was recorded as canceled.
	interrupted bool
}

// session is one call of Run or Resume, once its running record is written.
type session struct {
	record   runRecord // The running record, without bundle and input.
	watch    workflow.Stopwatch
	revision int    // Of the session's final run record.
	before   *int64 // Time of the earlier sessions; nil if unknown.
	instance *durable.Runner[flow.Data]
	openErr  error // Why there is no instance.
}

// watched is the run's journal. It remembers the first write that failed, which
// fails the run whatever else went wrong, and whoever wrote the record.
type watched struct {
	journal.Journal
	failed atomic.Pointer[error]
	count  func(json.RawMessage) error // Options.countCall; may be nil.
}

func (w *watched) Append(rec journal.Record) error {
	// A call is counted before its record is written, so that it counts even if
	// it cannot be.
	var err error
	if w.count != nil && rec.Kind == "model_call" {
		err = w.count(rec.Payload)
	}
	if err == nil {
		err = w.Journal.Append(rec)
	}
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
// the journal or a model is called. pin says which commit of the checkout to
// read; without one it is the default branch's. The caller calls cleanup, also
// on error. Its errors match ErrRefused, unless they are of the journal or of
// the context.
func prepare(ctx context.Context, o Options, bundle catalog.Bundle, pin repo.Options) (_ *runner, cleanup func(), err error) {
	cleanup = func() {}
	journaling := false
	defer func() {
		if !journaling && ctx.Err() == nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			err = refuse(err)
		}
	}()
	r := &runner{o: o, bundle: bundle, content: content.New(filepath.Join(o.Journal, contentDir))}
	states := r.bundle.Workflow.States
	approval := false
	for _, name := range slices.Sorted(maps.Keys(states)) {
		do := states[name].Do
		if do == nil {
			continue
		}
		if do.Worker != "" && !o.hosted {
			return nil, cleanup, fmt.Errorf("workflow %q cannot run yet: state %q needs worker %q", o.Workflow, name, do.Worker)
		}
		approval = approval || do.Approval != ""
	}
	switch {
	case approval && o.Approve == nil && !o.hosted:
		return nil, cleanup, fmt.Errorf("workflow %q has an approval step, and there is nobody to ask", o.Workflow)
	case o.Journal == "":
		return nil, cleanup, errors.New("a journal directory is required")
	case len(o.Input) > 0 && !json.Valid(o.Input):
		return nil, cleanup, errors.New("the input is not valid JSON")
	case content.Check(o.Input) != nil:
		return nil, cleanup, fmt.Errorf("the input: %w", content.Check(o.Input))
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
		pin.Path = o.Checkout
		if r.session, err = repo.Prepare(ctx, pin); err != nil {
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
	journaling = true
	files, err := journal.Open(o.Journal)
	if err != nil {
		return nil, cleanup, err
	}
	r.journal = &watched{Journal: files, count: o.countCall}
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

// open takes ownership of the run's saved state, creating it if there is none.
func (r *runner) open(runID string) (*durable.Runner[flow.Data], error) {
	dir := storeDir
	if r.o.hosted {
		dir = hostedStoreDir
	}
	store, err := durable.OpenStore(filepath.Join(r.o.Journal, dir))
	if err != nil {
		return nil, err
	}
	a := adapter{r: r, runID: runID}
	cfg := durable.Config[flow.Data]{
		Store: store, Instance: runID, Version: stateVersion, Definition: r.def, Initial: flow.StateNew,
		Adapters: map[string]durable.Adapter{flow.ActionAgent: a, flow.ActionApproval: a},
	}
	// A hosted approval is finished from outside, so that one that waits holds
	// nothing, and so is a worker step.
	if r.o.hosted {
		delete(cfg.Adapters, flow.ActionApproval)
		cfg.External = []string{flow.ActionApproval, flow.ActionWorker}
		cfg.Attempts = r.bundle.Workflow.Attempts
	}
	return durable.Open(cfg)
}

// carryOn takes the run to an end state, an error or a cancellation, and writes
// the session's final record.
func (r *runner) carryOn(ctx context.Context, s session) (Result, error) {
	r.progress(RunStarted{RunID: s.record.ID, Limits: r.runtime.Limits()})

	err := s.openErr
	if err == nil {
		err = r.drive(ctx, s.record.ID, s.instance)
	}
	return r.conclude(ctx, s, err)
}

// conclude writes the final record of a session that ended with err.
func (r *runner) conclude(ctx context.Context, s session, err error) (Result, error) {
	rec := s.record
	res := Result{RunID: rec.ID, Workflow: rec.Workflow, Version: rec.Version,
		Status: statusRunning, Outputs: map[string]json.RawMessage{}}
	var unread error // Of an output of the result.
	if s.openErr == nil {
		unread = r.read(&res, s.instance.Status())
	}
	switch {
	case err == nil:
		res.Status = statusFinished
	case r.journal.err() == nil && (ctx.Err() != nil || errors.Is(err, ErrNotAnswered)):
		res.Status, res.Error = statusCanceled, err.Error()
	default:
		res.Status, res.Error = statusFailed, err.Error()
	}
	if unread != nil {
		err = errors.Join(err, unread)
		res.Status, res.Error = statusFailed, err.Error()
	}
	var elapsed *int64
	rec.FinishedAt, elapsed = s.watch.Stop()
	if elapsed != nil && s.before != nil {
		total := *s.before + *elapsed
		rec.ElapsedNS = &total
	}
	rec.Status, rec.Error = res.Status, res.Error
	rec.FinalState, rec.Steps = res.FinalState, &res.Steps
	if jerr := r.append("run", res.RunID, s.revision, rec.FinishedAt, rec); jerr != nil {
		err = errors.Join(err, jerr)
		res.Status, res.Error = statusFailed, err.Error()
	}
	return res, err
}

// drive starts the run, unless it was, and does one thing after another until
// it is in an end state.
func (r *runner) drive(ctx context.Context, runID string, inst *durable.Runner[flow.Data]) error {
	status := inst.Status()
	// Only a hosted run has actions that can be lost, and it goes on.
	if status.Err != nil && !errors.Is(status.Err, durable.ErrLost) {
		return status.Err
	}
	if r.ended(status.State) {
		return nil
	}
	// Ignored by an instance that has accepted it before.
	if err := inst.Submit(ctx, engine.Event{ID: startEventID, Type: flow.EventStart, Target: runID, Data: r.o.Input}); err != nil {
		return err
	}
	for {
		state := inst.Status().State
		if r.ended(state) {
			return nil
		}
		var progressed bool
		var err error
		if r.hold != nil {
			progressed, err = r.workStep(ctx, runID, inst)
		} else {
			progressed, err = inst.Step(ctx)
		}
		switch {
		case r.cause != nil:
			return r.cause
		case err != nil:
			return err
		case !progressed && r.idle == nil:
			return fmt.Errorf("internal error: nothing left to do in state %q, which is no end state", state)
		}
		if r.stepped != nil {
			r.stepped()
		}
		if !progressed {
			if err := r.idle(ctx); err != nil {
				return err
			}
		}
	}
}

func (r *runner) ended(state engine.State) bool { return r.bundle.Workflow.States[string(state)].End }

// read fills the result from the run's saved state. An output that cannot be
// read is left out, and is an error.
func (r *runner) read(res *Result, s durable.Status[flow.Data]) error {
	if s.State != flow.StateNew {
		res.FinalState = string(s.State)
	}
	var unread []error
	for _, state := range slices.Sorted(maps.Keys(s.Data.Outputs)) {
		v, err := r.content.Get(s.Data.Outputs[state])
		if err != nil {
			unread = append(unread, fmt.Errorf("the output of state %q: %w", state, err))
			continue
		}
		res.Outputs[state] = v
	}
	res.Steps = s.Data.Step
	// Neither the entry to an end state nor an action that was not started is
	// a step that began.
	unstarted := slices.ContainsFunc(s.Actions, func(a durable.PendingAction) bool { return !a.Started })
	if res.Steps > 0 && (r.ended(s.State) || unstarted) {
		res.Steps--
	}
	return errors.Join(unread...)
}

func (r *runner) runRecord(id string, sw workflow.Stopwatch) runRecord {
	text := ""
	if !r.inputStored {
		text = objective(r.o.Input)
	}
	mode := modeCatalog
	if r.o.hosted {
		mode = modeHosted
	}
	rec := runRecord{
		Run: workflow.Run{ID: id, Workflow: r.o.Workflow, Objective: text, Mode: mode,
			Status: statusRunning, StartedAt: sw.Started, Results: []workflow.Result{}},
		Version:    r.bundle.Workflow.Version,
		Registered: r.o.registered,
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
