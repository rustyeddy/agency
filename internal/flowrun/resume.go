package flowrun

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/rustyeddy/agency/engine/durable"
	"github.com/rustyeddy/agency/engine/flow"
	"github.com/rustyeddy/agency/internal/catalog"
	"github.com/rustyeddy/agency/internal/journal"
	"github.com/rustyeddy/agency/internal/repo"
	"github.com/rustyeddy/agency/internal/workflow"
)

// Saved describes a run of the journal that can be listed, and resumed unless it
// is finished.
type Saved struct {
	RunID     string    `json:"run_id"`
	Workflow  string    `json:"workflow"`
	Version   string    `json:"workflow_version"`
	Status    string    `json:"status"` // Of the latest run record.
	State     string    `json:"state"`  // Empty if no state was entered.
	StartedAt time.Time `json:"started_at"`
	GitHub    string    `json:"repository,omitempty"` // OWNER/NAME.

	// NeedsApproval reports whether the workflow has an approval step.
	NeedsApproval bool `json:"-"`
}

// errNotSaved is of a run of `agency run` or of an older version.
var errNotSaved = errors.New("has no saved state: it cannot be resumed")

// errHosted is of a run of a Host.
var errHosted = errors.New("belongs to the workflow host: it cannot be resumed here")

// List returns the saved runs of a journal, oldest first, without those of a
// Host. It writes nothing.
func List(journalDir string) ([]Saved, error) {
	files, err := openSaved(journalDir)
	if err != nil {
		return nil, err
	}
	ids, err := files.List("run")
	if err != nil {
		return nil, err
	}
	list := []Saved{}
	for _, id := range ids {
		s, _, err := readSaved(files, journalDir, id)
		// A run that is just beginning may have no record yet.
		if errors.Is(err, errNotSaved) || errors.Is(err, errHosted) || errors.Is(err, journal.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		list = append(list, s)
	}
	slices.SortStableFunc(list, func(a, b Saved) int {
		return cmp.Or(a.StartedAt.Compare(b.StartedAt), strings.Compare(a.RunID, b.RunID))
	})
	return list, nil
}

// Load describes one saved run. It writes nothing.
func Load(journalDir, runID string) (Saved, error) {
	s, _, err := loadRun(journalDir, runID)
	return s, err
}

func openSaved(journalDir string) (*journal.Files, error) {
	if journalDir == "" {
		return nil, errors.New("a journal directory is required")
	}
	return journal.OpenReadOnly(journalDir)
}

// loadRun is Load, which also returns revision 1 of the run record.
func loadRun(journalDir, runID string) (Saved, runRecord, error) {
	files, err := openSaved(journalDir)
	if err != nil {
		return Saved{}, runRecord{}, err
	}
	s, first, err := readSaved(files, journalDir, runID)
	if errors.Is(err, journal.ErrNotFound) {
		err = fmt.Errorf("no run %s in the journal", runID)
	}
	return s, first, err
}

// readFirst reads revision 1 of a run record. Its error matches
// journal.ErrNotFound if there is none, and errNotSaved if it has no bundle.
func readFirst(files *journal.Files, runID string) (runRecord, error) {
	var first runRecord
	if runID == "" {
		return first, journal.ErrNotFound
	}
	rec, err := files.Get("run", runID, 1)
	if err != nil {
		return first, err
	}
	// Looked at first: a record of another kind of run need not decode.
	var probe struct {
		Bundle json.RawMessage `json:"bundle"`
	}
	if err := json.Unmarshal(rec.Payload, &probe); err != nil || len(probe.Bundle) == 0 {
		return first, fmt.Errorf("run %s %w", runID, errNotSaved)
	}
	if err := json.Unmarshal(rec.Payload, &first); err != nil {
		return first, fmt.Errorf("run %s: decode its record: %w", runID, err)
	}
	if first.Bundle == nil {
		return first, fmt.Errorf("run %s %w", runID, errNotSaved)
	}
	return first, nil
}

// readSaved reads one run. Its errors are those of readFirst, and errHosted.
func readSaved(files *journal.Files, journalDir, runID string) (Saved, runRecord, error) {
	var none Saved
	first, err := readFirst(files, runID)
	if err != nil {
		return none, first, err
	}
	if first.Mode == modeHosted {
		return none, first, fmt.Errorf("run %s %w", runID, errHosted)
	}
	latest, _, err := latestRun(files, runID)
	if err != nil {
		return none, first, err
	}
	s := Saved{RunID: runID, Workflow: first.Workflow, Version: first.Version, Status: latest.Status,
		StartedAt: first.StartedAt, GitHub: strings.TrimPrefix(first.Repository, "github.com/")}
	for _, state := range first.Bundle.Workflow.States {
		s.NeedsApproval = s.NeedsApproval || state.Do != nil && state.Do.Approval != ""
	}
	saved, found, err := durable.Peek[flow.Data](filepath.Join(journalDir, storeDir), runID)
	if err != nil {
		return none, first, fmt.Errorf("run %s: %w", runID, err)
	}
	if found && saved.State != flow.StateNew {
		s.State = string(saved.State)
	}
	return s, first, nil
}

// latestRun reads the latest record of a run, and its revision.
func latestRun(j journal.Journal, runID string) (runRecord, int, error) {
	var p runRecord
	rec, err := j.Latest("run", runID)
	if err != nil {
		return p, 0, err
	}
	if err := json.Unmarshal(rec.Payload, &p); err != nil {
		return p, 0, fmt.Errorf("run %s: decode its record: %w", runID, err)
	}
	return p, rec.Revision, nil
}

func errFinished(runID string) error {
	return fmt.Errorf("run %s is finished: there is nothing to resume", runID)
}

func errUnderWay(runID string) error {
	return fmt.Errorf("run %s is being carried out by another process", runID)
}

// Resume carries on with a saved run. Its workflow, agents, skills, input and
// commit are those it began with; authority, routes, limits and tools are the
// operator's as they are now. Finished steps are not repeated. It returns what
// Run returns, for the whole run.
func Resume(ctx context.Context, runID string, o Options) (Result, error) {
	saved, first, err := loadRun(o.Journal, runID)
	if err != nil {
		return Result{}, err
	}
	if saved.Status == statusFinished {
		return Result{}, errFinished(runID)
	}
	r, cleanup, err := prepareSaved(ctx, runID, first, o)
	defer cleanup()
	if err != nil {
		return Result{}, err
	}

	// Only the instance's lock makes resuming safe, so nothing is written
	// before it is held.
	inst, err := r.open(runID)
	if errors.Is(err, durable.ErrLocked) {
		return Result{}, errUnderWay(runID)
	}
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = inst.Close() }()
	s, err := r.resume(runID, first, inst)
	if err != nil {
		return Result{}, err
	}
	defer r.runtime.FinishRun(runID)
	return r.carryOn(ctx, s)
}

// prepareSaved is prepare for a saved run: its bundle, input and commit are
// those of its first record.
func prepareSaved(ctx context.Context, runID string, first runRecord, o Options) (_ *runner, cleanup func(), err error) {
	cleanup = func() {}
	// The record says of which kind the run is, not the ID: the catalog may have
	// gained a workflow with the ID of a registered one.
	var bundle catalog.Bundle
	if first.Registered {
		bundle = first.Bundle.bundle("")
		err = refuse(o.Catalog.Operator.CheckRegistered(bundle))
	} else {
		i := bundleIndex(o.Catalog, first.Workflow)
		if i < 0 {
			return nil, cleanup, fmt.Errorf("workflow %q is not in the catalog any more", first.Workflow)
		}
		// The directory only names the bundle in errors.
		bundle = first.Bundle.bundle(o.Catalog.Bundles[i].Dir)
		err = o.Catalog.Operator.CheckBundle(bundle)
	}
	if err != nil {
		return nil, cleanup, err
	}
	// The saved input is used as it is, and was accepted when the run began: it
	// is not given to prepare, which would check it as a new one.
	o.Workflow, o.Input, o.registered = first.Workflow, nil, first.Registered
	var pin repo.Options
	switch {
	case first.Repository == "":
		o.Checkout, o.GitHub = "", ""
	case o.Checkout == "":
		return nil, cleanup, fmt.Errorf("run %s works on %s: a checkout of it is required", runID, first.Repository)
	case !strings.EqualFold("github.com/"+o.GitHub, first.Repository):
		return nil, cleanup, fmt.Errorf("run %s works on %s, not on github.com/%s", runID, first.Repository, o.GitHub)
	default:
		pin.Base, pin.Commit = first.Branch, first.Base
	}
	r, cleanup, err := prepare(ctx, o, bundle, pin)
	if err != nil {
		return nil, cleanup, err
	}
	r.o.Input, r.inputStored = first.Input, first.InputStored
	return r, cleanup, nil
}

// resume begins a session of a saved run whose instance is held: it takes up the
// usage of the earlier ones and writes the running record. The caller calls
// r.runtime.FinishRun, unless there is an error.
func (r *runner) resume(runID string, first runRecord, inst *durable.Runner[flow.Data]) (_ session, err error) {
	var none session
	// A lost worker step of a hosted run waits for the operator.
	if err := inst.Status().Err; err != nil && !errors.Is(err, durable.ErrLost) {
		return none, fmt.Errorf("run %s: %w", runID, err)
	}
	latest, revision, err := latestRun(r.journal, runID)
	if err != nil {
		return none, err
	}
	if latest.Status == statusFinished {
		return none, errFinished(runID)
	}
	if err := r.runtime.RestoreRun(runID); err != nil {
		return none, err
	}
	defer func() {
		if err != nil {
			r.runtime.FinishRun(runID)
		}
	}()

	sw := workflow.StartStopwatch(nil)
	rec := first
	rec.Bundle, rec.Input, rec.InputStored, rec.Status = nil, nil, false, statusRunning
	rec.Request = nil // Of revision 1 only.
	// In an end state there is nothing to carry out, so the session has only its
	// final record.
	next := revision + 1
	if !r.ended(inst.Status().State) {
		if err := r.append("run", runID, next, sw.Started, rec); err != nil {
			return none, err
		}
		next++
	}
	// A final record holds the time of all sessions until then. A session
	// without one took an unknown time.
	before := latest.ElapsedNS
	if latest.Status == statusRunning {
		before = nil
	}
	return session{record: rec, watch: sw, revision: next, before: before, instance: inst}, nil
}
