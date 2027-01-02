package flowrun

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/rustyeddy/agency/engine"
	"github.com/rustyeddy/agency/engine/durable"
	"github.com/rustyeddy/agency/engine/flow"
	"github.com/rustyeddy/agency/internal/journal"
)

var (
	// ErrNotOffered reports that a step is not a worker step that waits or is
	// held.
	ErrNotOffered = errors.New("the step is not offered to workers")
	// ErrNotRunning reports that a run is not being carried out, for example
	// because it failed.
	ErrNotRunning = errors.New("the run is not being carried out")
)

// Offer is a worker step that can be claimed.
type Offer struct {
	RunID    string `json:"run_id"`
	Workflow string `json:"workflow"`
	Worker   string `json:"worker"` // Named by the workflow.
	State    string `json:"state"`
	Step     uint64 `json:"step"`
	Attempt  int    `json:"attempt"` // Of the next claim, from 1.
}

// Assignment is a claimed step with its content.
type Assignment struct {
	Offer
	Version  string // Of the workflow.
	Token    string
	Expires  time.Time
	Outcomes []string
	Input    json.RawMessage
	Outputs  map[string]json.RawMessage
}

// WorkerResult is what a worker reports. Output is any JSON value, or empty.
type WorkerResult struct {
	Outcome, Reason string
	Output          json.RawMessage
}

// WorkDetail describes the worker step a run is at.
type WorkDetail struct {
	Name, State string
	Step        uint64
	Outcomes    []string
	Attempts    int       // Claims made.
	Worker      string    // Of the claim; empty without one.
	Expires     time.Time // Of the claim; zero without one.
	Lost        bool
	Settlements []durable.Settlement // Oldest first.
}

// work is the action of a worker step.
type work struct {
	action engine.ScheduledAction
	req    flow.Request
	// pending is nil once the action is finished.
	pending *durable.PendingAction
}

// findWork returns the worker action of a step. Any other action is not found:
// a worker must never be able to finish what is the operator's.
func findWork(pending []durable.PendingAction, finished []durable.FinishedAction, step uint64) (work, error) {
	var found work
	match := func(a engine.ScheduledAction) (bool, error) {
		if a.Action.Type != flow.ActionWorker {
			return false, nil
		}
		var req flow.Request
		if err := json.Unmarshal(a.Action.Data, &req); err != nil {
			return false, fmt.Errorf("internal error: request of action %q: %w", a.ID, err)
		}
		if req.Step != step {
			return false, nil
		}
		found.action, found.req = a, req
		return true, nil
	}
	for _, a := range pending {
		if ok, err := match(a.ScheduledAction); ok || err != nil {
			found.pending = &a
			return found, err
		}
	}
	for _, a := range finished {
		if ok, err := match(a.ScheduledAction); ok || err != nil {
			return found, err
		}
	}
	return found, ErrNotOffered
}

// onWork calls do for the worker step of a run that is carried out, and stopped,
// if not nil, for that of one that is not. Without stopped such a run gives
// ErrNotRunning, if the step is a worker's that is not finished or is.
func (h *Host) onWork(ctx context.Context, runID string, step uint64,
	do func(*hostRun, *liveRun, work) error, stopped func(work) error) error {
	if err := h.enter(); err != nil {
		return err
	}
	defer h.calls.Done()
	run, err := h.lookup(runID)
	if err != nil {
		return err
	}
	run.decide.Lock()
	defer run.decide.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	notOffered := func(err error) error { return fmt.Errorf("run %s, step %d: %w", runID, step, err) }

	if l := run.live; l != nil && l.failure == nil {
		w, err := findWork(l.inst.Status().Actions, l.inst.Finished(), step)
		if err != nil {
			return notOffered(err)
		}
		return do(run, l, w)
	}
	saved, _, err := h.peek(runID)
	if err != nil {
		return err
	}
	finished, _, err := durable.PeekFinished(filepath.Join(h.o.Journal, hostedStoreDir), runID)
	if err != nil {
		return err
	}
	w, err := findWork(saved.Actions, finished, step)
	if err != nil {
		return notOffered(err)
	}
	if stopped == nil {
		return notOffered(ErrNotRunning)
	}
	return stopped(w)
}

// Offers returns the waiting worker steps without a claim of the worker the
// workflow names, or of every worker if it is "". Those of the oldest run are
// first. It returns none once the host is closed.
func (h *Host) Offers(worker string) []Offer {
	if h.enter() != nil {
		return nil
	}
	defer h.calls.Done()
	type listed struct {
		run  *hostRun
		info HostedRun
	}
	h.mu.Lock()
	var runs []listed
	for _, run := range h.runs {
		runs = append(runs, listed{run, run.info})
	}
	h.mu.Unlock()
	slices.SortFunc(runs, func(a, b listed) int {
		return cmp.Or(a.info.StartedAt.Compare(b.info.StartedAt), strings.Compare(a.info.RunID, b.info.RunID))
	})

	offers := []Offer{}
	for _, r := range runs {
		r.run.decide.Lock()
		var actions []durable.PendingAction
		if l := r.run.live; l != nil && l.failure == nil {
			actions = l.inst.Status().Actions
		}
		r.run.decide.Unlock()
		for _, a := range actions {
			if a.Action.Type != flow.ActionWorker || !a.Waiting || a.Claim != nil {
				continue
			}
			var req flow.Request
			if json.Unmarshal(a.Action.Data, &req) != nil || worker != "" && req.Name != worker {
				continue
			}
			offers = append(offers, offerOf(r.info, req, a.Attempts+1))
		}
	}
	return offers
}

func offerOf(run HostedRun, req flow.Request, attempt int) Offer {
	return Offer{RunID: run.RunID, Workflow: run.Workflow, Worker: req.Name, State: req.State,
		Step: req.Step, Attempt: attempt}
}

// Claim takes the worker step for the worker process by, for d, as
// durable.Runner.Claim does. Content that cannot be read fails the run, and no
// attempt is used.
func (h *Host) Claim(ctx context.Context, runID string, step uint64, by string, d time.Duration) (Assignment, error) {
	var out Assignment
	var failed <-chan struct{} // Of a run that this claim fails.
	err := h.onWork(ctx, runID, step, func(run *hostRun, l *liveRun, w work) error {
		if w.pending == nil {
			return fmt.Errorf("run %s, step %d: %w", runID, step, ErrNotOffered)
		}
		if by == "" {
			return errors.New("the name of the worker is empty")
		}
		var input json.RawMessage
		var outputs map[string]json.RawMessage
		// A step that is held or lost is refused below, and needs no content.
		if w.pending.Waiting && w.pending.Claim == nil {
			var err error
			if input, outputs, err = l.r.values(w.req); err != nil {
				err = fmt.Errorf("step %d (%s): %w", w.req.Step, w.req.State, err)
				l.failure = err
				l.fail(err)
				failed = l.done
				return err
			}
		}
		c, err := l.inst.Claim(ctx, w.action.ID, by, d)
		if err != nil {
			return err
		}
		h.refresh(l)
		h.mu.Lock()
		info := run.info
		h.mu.Unlock()
		out = Assignment{Offer: offerOf(info, w.req, c.Attempt), Version: info.Version, Token: c.Token,
			Expires: c.Expires, Outcomes: slices.Clone(w.req.Outcomes), Input: slices.Clone(input), Outputs: maps.Clone(outputs)}
		return nil
	}, nil)
	// The run ends on its own goroutine, which needs the lock that onWork held.
	if failed != nil {
		<-failed
	}
	return out, err
}

// Renew sets the expiry of a claim, as durable.Runner.Renew does.
func (h *Host) Renew(ctx context.Context, runID string, step uint64, token string, d time.Duration) (expires time.Time, err error) {
	err = h.onWork(ctx, runID, step, func(_ *hostRun, l *liveRun, w work) error {
		if w.pending == nil {
			return fmt.Errorf("run %s, step %d: %w", runID, step, ErrNotOffered)
		}
		c, err := l.inst.Renew(ctx, w.action.ID, token, d)
		expires = c.Expires
		return err
	}, nil)
	return expires, err
}

// Report takes the result of the holder of a claim. The same one again does
// nothing, even if the run is not carried out any more. A result that is refused
// leaves the claim as it is.
func (h *Host) Report(ctx context.Context, runID string, step uint64, token string, result WorkerResult) error {
	return h.onWork(ctx, runID, step, func(_ *hostRun, l *liveRun, w work) error {
		c, err := h.completionOfWork(w, result)
		if err != nil {
			return err
		}
		// From here on the result is taken, whether the caller stays or not.
		if err := l.inst.CompleteClaim(context.WithoutCancel(ctx), w.action.ID, token, c); err != nil {
			return err
		}
		h.refresh(l)
		return nil
	}, func(w work) error {
		if w.pending != nil {
			return fmt.Errorf("run %s, step %d: %w", runID, step, ErrNotRunning)
		}
		c, err := h.completionOfWork(w, result)
		if err != nil {
			return err
		}
		return durable.PeekCompleted(filepath.Join(h.o.Journal, hostedStoreDir), runID, w.action.ID, token, c)
	})
}

// OfferAgain lets a lost worker step be claimed once more. Only the operator may
// call it.
func (h *Host) OfferAgain(ctx context.Context, runID string, step uint64, by, reason string) error {
	return h.onWork(ctx, runID, step, func(_ *hostRun, l *liveRun, w work) error {
		if err := l.inst.Offer(ctx, w.action.ID, by, reason); err != nil {
			return err
		}
		h.refresh(l)
		return nil
	}, nil)
}

// Settle finishes a lost worker step with the result the operator gives. Only the
// operator may call it.
func (h *Host) Settle(ctx context.Context, runID string, step uint64, by, reason string, result WorkerResult) error {
	return h.onWork(ctx, runID, step, func(_ *hostRun, l *liveRun, w work) error {
		// Before anything is stored.
		if w.pending != nil && !w.pending.Lost {
			return fmt.Errorf("run %s, step %d: %w", runID, step, durable.ErrNotLost)
		}
		c, err := h.completionOfWork(w, result)
		if err != nil {
			return err
		}
		if err := l.inst.Settle(context.WithoutCancel(ctx), w.action.ID, by, reason, c); err != nil {
			return err
		}
		h.refresh(l)
		return nil
	}, nil)
}

// completionOfWork checks a result and stores its output, which has the form of
// an agent's answer.
func (h *Host) completionOfWork(w work, result WorkerResult) (durable.Completion, error) {
	var none durable.Completion
	if len(result.Output) > 0 && !json.Valid(result.Output) {
		return none, errors.New("the output is not valid JSON")
	}
	// A finished step is compared with what finished it.
	if w.pending != nil && !slices.Contains(w.req.Outcomes, result.Outcome) {
		return none, fmt.Errorf("%w: %q is not one of %q", ErrBadOutcome, result.Outcome, w.req.Outcomes)
	}
	data, err := json.Marshal(struct {
		Outcome string          `json:"outcome"`
		Reason  string          `json:"reason"`
		Output  json.RawMessage `json:"output,omitempty"`
	}{result.Outcome, result.Reason, result.Output})
	if err == nil {
		data, err = h.content.Put(data)
	}
	if err != nil {
		return none, fmt.Errorf("the output of state %q: %w", w.req.State, err)
	}
	return completionOf(w.req, result.Outcome, data)
}

// workStep is one Step of the durable runner of a hosted run. The record of a
// worker step is written from what is committed, before its result is handled.
func (r *runner) workStep(ctx context.Context, runID string, inst *durable.Runner[flow.Data]) (bool, error) {
	// A result that is reported between the look at the events and the Step would
	// be handled without a record, so reports wait. That is needed only while a
	// worker step is there, when a Step calls no adapter and so is short.
	release := r.hold()
	defer func() { release() }()
	s := inst.Status()
	reported := func(e engine.Event) bool { return e.Source == flow.ActionWorker }
	if !slices.ContainsFunc(s.Events, reported) &&
		!slices.ContainsFunc(s.Actions, func(a durable.PendingAction) bool { return a.Action.Type == flow.ActionWorker }) {
		release()
		release = func() {}
	}
	for _, e := range s.Events {
		if reported(e) {
			if err := r.recordWork(runID, inst.Finished(), e); err != nil {
				return false, err
			}
		}
	}
	progressed, err := inst.Step(ctx)
	// A lost step waits for the operator.
	if errors.Is(err, durable.ErrLost) {
		return false, nil
	}
	return progressed, err
}

// recordSettlement is a durable.Settlement as a step record keeps it.
type recordSettlement struct {
	By      string    `json:"by"`
	Reason  string    `json:"reason"`
	Time    time.Time `json:"time"`
	Offered bool      `json:"offered"`
}

// recordWork writes the record of the worker step that e is the result of,
// unless it has one.
func (r *runner) recordWork(runID string, finished []durable.FinishedAction, e engine.Event) error {
	i := slices.IndexFunc(finished, func(a durable.FinishedAction) bool {
		return a.ID == e.CauseID && a.Action.Type == flow.ActionWorker
	})
	if i < 0 {
		return fmt.Errorf("internal error: no worker action %q", e.CauseID)
	}
	a := finished[i]
	var req flow.Request
	if err := json.Unmarshal(a.Action.Data, &req); err != nil {
		return fmt.Errorf("internal error: request of action %q: %w", a.ID, err)
	}
	fail := func(err error) error { return fmt.Errorf("step %d (%s): %w", req.Step, req.State, err) }

	id := stepID(runID, req.Step)
	var old stepRecord
	last, err := r.journal.Latest("step", id)
	if err == nil {
		err = json.Unmarshal(last.Payload, &old)
	}
	switch {
	case errors.Is(err, journal.ErrNotFound):
	case err != nil:
		return fail(fmt.Errorf("journal: %w", err))
	case old.Status == stepSucceeded:
		return nil
	}

	var report flow.Report
	if err := json.Unmarshal(e.Data, &report); err != nil {
		return fail(err)
	}
	value, err := r.content.Get(report.Output)
	if err != nil {
		return fail(fmt.Errorf("the output of state %q: %w", req.State, err))
	}
	var result struct {
		Reason string `json:"reason"`
	}
	if err := json.Unmarshal(value, &result); err != nil {
		return fail(err)
	}
	rec := stepRecord{RunID: runID, Step: req.Step, State: req.State, Kind: kindWorker, Name: req.Name,
		Status: stepSucceeded, Outcome: string(e.Type), Reason: &result.Reason, Output: report.Output,
		StartedAt: e.Timestamp, FinishedAt: e.Timestamp}
	if c := a.Claim; c != nil {
		rec.StartedAt, rec.Worker, rec.Attempt = c.Claimed, c.Worker, c.Attempt
	}
	for _, s := range a.Settlements {
		rec.Settlements = append(rec.Settlements, recordSettlement(s))
	}
	if err := r.appendStep(id, rec); err != nil {
		return fail(err)
	}
	return nil
}
