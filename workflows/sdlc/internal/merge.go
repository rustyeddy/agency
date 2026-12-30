package internal

// Merge is the durable merge of an approved pull request. The request is
// saved before anything is written; a draft is marked ready in an action of its
// own; and the merge is asked for at most once. Only the pull request read back
// as merged, into the approved branch and with the approved head, completes it.
// The host does the GitHub work.

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/rustyeddy/agency/engine"
	"github.com/rustyeddy/agency/engine/durable"
)

// mergeVersion names the definition. Change it if the states, the saved data or the
// meaning of the events change.
const mergeVersion = "sdlc-merge/1"

// readTimeout bounds the reading back after a write, which the end of the
// write's context does not cut short.
const readTimeout = 30 * time.Second

// The states of a merge.
const (
	MergeApproved engine.State = "approved" // Nothing is under way, and nothing was sent.
	MergeReadying engine.State = "readying" // The pull request may be being marked ready.
	MergeMerging  engine.State = "merging"  // The merge may be being asked for.
	MergeMerged   engine.State = "merged"   // Read back as merged, as approved.
	MergeDiverged engine.State = "diverged" // Merged, but not as approved.
)

const (
	mergeEventRequested engine.EventType = "merge.requested"
	eventRequestedDraft engine.EventType = "merge.requested-draft"
	eventReady          engine.EventType = "merge.ready"
	eventMerged         engine.EventType = "merge.merged"
	eventDiverged       engine.EventType = "merge.diverged"
	mergeEventRefused   engine.EventType = "merge.refused"

	actionReady = "sdlc.ready-pull"
	actionMerge = "sdlc.merge-pull"
)

// MergePins is the merge as it was approved.
type MergePins struct {
	Digest     string `json:"digest"` // Of the approved preview.
	RunID      string `json:"run_id"`
	Repo       string `json:"repo"`
	Pull       int    `json:"pull"`
	URL        string `json:"url"`
	Commit     string `json:"commit"` // The head to merge.
	BaseBranch string `json:"base_branch"`
	Base       string `json:"base"` // Its commit.
	Method     string `json:"method"`
	Cleanup    string `json:"cleanup"` // The digest of the approved cleanup.
}

func (p MergePins) validate() error {
	for _, v := range []string{p.Digest, p.RunID, p.Repo, p.URL, p.Commit, p.BaseBranch, p.Base, p.Method, p.Cleanup} {
		if v == "" {
			return errors.New("sdlc: the merge is not pinned: a field is empty")
		}
	}
	if p.Pull <= 0 {
		return errors.New("sdlc: the merge is not pinned: there is no pull request")
	}
	return nil
}

// MergePull is a pull request as the host read it.
type MergePull struct {
	Number int
	Merged bool
	Draft  bool
	Head   string // The head commit.
	Base   string // The base branch.
}

// MergeHost does the work of a merge.
type MergeHost interface {
	// Check fails unless the pull request, its head, the base and the checks are
	// still such that the pinned merge may be asked for. It returns the pull
	// request as it judged it, which may still be a draft. It only reads.
	Check(context.Context, MergePins) (MergePull, error)
	// Read reads the pinned pull request by its number.
	Read(context.Context, MergePins) (MergePull, error)
	// MarkReady sends one request to mark the pull request ready.
	MarkReady(context.Context, MergePins) error
	// Merge sends one request to merge it, only if its head is the pinned one.
	Merge(context.Context, MergePins) error
}

// MergeEvidence is what a verified merge was seen to be.
type MergeEvidence struct {
	Repo       string `json:"repo"`
	Pull       int    `json:"pull"`
	URL        string `json:"url"`
	Head       string `json:"head"`
	BaseBranch string `json:"base_branch"`
}

// MergeDivergence is a merge that is not the approved one.
type MergeDivergence struct {
	Head string `json:"head"`
	Base string `json:"base"`
	// RequestError is that of the merge request, if it failed.
	RequestError string `json:"request_error,omitempty"`
}

// mergeRefused is the data of mergeEventRefused: why the merge was not asked for.
type mergeRefused struct {
	Reason string `json:"reason"`
}

// mergeReady is the data of eventReady.
type mergeReady struct{}

// mergeRequest is the data of the events that ask for a merge.
type mergeRequest struct {
	Pins MergePins `json:"pins"`
}

type mergeData struct {
	Pins       MergePins        `json:"pins"`
	Failure    string           `json:"failure,omitempty"`
	Evidence   *MergeEvidence   `json:"evidence,omitempty"`
	Divergence *MergeDivergence `json:"divergence,omitempty"`
}

func mergeCompletion(event engine.EventType, payload any) (durable.Completion, error) {
	return newCompletion(event, string(event), payload)
}

func decodePins(scheduled engine.ScheduledAction) (MergePins, error) {
	var p MergePins
	if err := json.Unmarshal(scheduled.Action.Data, &p); err != nil {
		return p, fmt.Errorf("decode %s action: %w", scheduled.Action.Type, err)
	}
	return p, nil
}

// read reads the pinned pull request, and no other.
func read(ctx context.Context, host MergeHost, p MergePins) (MergePull, error) {
	seen, err := host.Read(ctx, p)
	if err == nil && seen.Number != p.Pull {
		err = fmt.Errorf("sdlc: pull request #%d was read for #%d", seen.Number, p.Pull)
	}
	return seen, err
}

// readBack is read after a write, in a time of its own.
func readBack(ctx context.Context, host MergeHost, p MergePins) (MergePull, error) {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), readTimeout)
	defer cancel()
	return read(rctx, host, p)
}

// judge is the completion for a pull request that is merged.
func judge(p MergePins, seen MergePull, requestErr error) (durable.Completion, error) {
	if seen.Head == p.Commit && seen.Base == p.BaseBranch {
		return mergeCompletion(eventMerged, MergeEvidence{Repo: p.Repo, Pull: p.Pull, URL: p.URL, Head: seen.Head, BaseBranch: seen.Base})
	}
	d := MergeDivergence{Head: seen.Head, Base: seen.Base}
	if requestErr != nil {
		d.RequestError = requestErr.Error()
	}
	return mergeCompletion(eventDiverged, d)
}

// isReady reports whether the pull request is open, no draft and at the approved
// head.
func isReady(p MergePins, seen MergePull) bool {
	return !seen.Merged && !seen.Draft && seen.Head == p.Commit
}

// mergeCheck is MergeHost.Check, which must also find the pull request ready.
func mergeCheck(ctx context.Context, host MergeHost, p MergePins) error {
	seen, err := host.Check(ctx, p)
	if err == nil && !isReady(p, seen) {
		err = fmt.Errorf("pull request %s is not ready at the approved commit: look at the preview again", p.URL)
	}
	return err
}

// unsent is the completion of an action that asks for no merge, for cause. One
// that is seen to be merged all the same is judged as such.
func unsent(ctx context.Context, host MergeHost, p MergePins, cause error) (durable.Completion, error) {
	if seen, err := readBack(ctx, host, p); err == nil && seen.Merged {
		return judge(p, seen, nil)
	}
	return mergeCompletion(mergeEventRefused, mergeRefused{Reason: cause.Error()})
}

// byHand says what to look at before anything is done by hand with a pull request
// that was read as seen and is not merged.
func byHand(p MergePins, seen MergePull, what string) string {
	if seen.Head != p.Commit || seen.Base != p.BaseBranch {
		return fmt.Sprintf("it now has head %q into %q, not the approved %s into %q: do not %s by hand",
			seen.Head, seen.Base, p.Commit, p.BaseBranch, what)
	}
	return fmt.Sprintf("before you %s by hand, verify on GitHub that pull request #%d is still open, with head %s into %q at %s",
		what, p.Pull, p.Commit, p.BaseBranch, p.Base)
}

// unknownReady is the error of a readiness that could not be read back.
func unknownReady(p MergePins, err error) error {
	return fmt.Errorf("it is not known whether pull request %s was marked ready, or what became of it: %w; "+
		"look at it on GitHub before anything else. The request is not sent again: approve the same digest again to look again", p.URL, err)
}

// notReady is the error of a pull request read back as not ready as approved.
func notReady(p MergePins, seen MergePull) error {
	return fmt.Errorf("pull request %s is not read back as ready at the approved commit. The request to mark it ready is not sent again: "+
		"%s; then approve the same digest again", p.URL, byHand(p, seen, "mark it ready"))
}

type readier struct{ host MergeHost }

var _ durable.Adapter = readier{}

// Execute marks a draft ready, once, and believes only what it reads back. The
// merge is scheduled only if the checks still pass after that.
func (a readier) Execute(ctx context.Context, scheduled engine.ScheduledAction) (durable.Completion, error) {
	p, err := decodePins(scheduled)
	if err != nil {
		return durable.Completion{}, err
	}
	seen, err := read(ctx, a.host, p)
	if err == nil && seen.Merged {
		return judge(p, seen, nil)
	}
	var checked MergePull
	if err == nil {
		checked, err = a.host.Check(ctx, p)
	}
	if err != nil {
		return unsent(ctx, a.host, p, err)
	}
	if isReady(p, checked) {
		return mergeCompletion(eventReady, mergeReady{})
	}
	markErr := a.host.MarkReady(ctx, p)
	seen, err = readBack(ctx, a.host, p)
	switch {
	case err != nil:
		return durable.Completion{}, unknownReady(p, errors.Join(markErr, err))
	case seen.Merged:
		return judge(p, seen, nil)
	case !isReady(p, seen):
		return durable.Completion{}, errors.Join(notReady(p, seen), markErr)
	}
	return a.verified(ctx, p)
}

// verified is the completion for a pull request read as ready.
func (a readier) verified(ctx context.Context, p MergePins) (durable.Completion, error) {
	if err := mergeCheck(ctx, a.host, p); err != nil {
		return unsent(ctx, a.host, p, err)
	}
	return mergeCompletion(eventReady, mergeReady{})
}

// Reconcile reads the pull request. It never marks it ready.
func (a readier) Reconcile(ctx context.Context, scheduled engine.ScheduledAction) (durable.Reconciliation, error) {
	ambiguous := durable.Reconciliation{Outcome: durable.Ambiguous}
	p, err := decodePins(scheduled)
	if err != nil {
		return ambiguous, err
	}
	seen, err := read(ctx, a.host, p)
	var c durable.Completion
	switch {
	case err != nil:
		return ambiguous, unknownReady(p, err)
	case seen.Merged:
		c, err = judge(p, seen, nil)
	case !isReady(p, seen):
		return ambiguous, notReady(p, seen)
	default:
		c, err = a.verified(ctx, p)
	}
	if err != nil {
		return ambiguous, err
	}
	return durable.Reconciliation{Outcome: durable.Done, Completion: c}, nil
}

type merger struct{ host MergeHost }

var _ durable.Adapter = merger{}

// Execute asks for the merge at most once, after it has checked again. A failure
// before the request is a result; an error means that what became of it is
// unknown.
func (a merger) Execute(ctx context.Context, scheduled engine.ScheduledAction) (durable.Completion, error) {
	p, err := decodePins(scheduled)
	if err != nil {
		return durable.Completion{}, err
	}
	seen, err := read(ctx, a.host, p)
	if err == nil && seen.Merged {
		return judge(p, seen, nil)
	}
	if err == nil && seen.Draft {
		err = fmt.Errorf("pull request %s is a draft again: look at the preview again", p.URL)
	}
	if err == nil {
		err = mergeCheck(ctx, a.host, p)
	}
	if err != nil {
		return unsent(ctx, a.host, p, err)
	}
	// A failed answer can follow a successful merge: look.
	mergeErr := a.host.Merge(ctx, p)
	seen, err = readBack(ctx, a.host, p)
	switch {
	case err != nil:
		return durable.Completion{}, fmt.Errorf("it is not known whether pull request %s was merged: %w; look at it on GitHub before anything else. "+
			"The merge request is not sent again: approve the same digest again to look again", p.URL, errors.Join(mergeErr, err))
	case seen.Merged:
		return judge(p, seen, mergeErr)
	}
	err = fmt.Errorf("pull request %s is not merged as far as GitHub shows, so the merge is not verified: the request may still take effect, "+
		"and it may now be marked ready. The merge request is not sent again: approve the same digest again to look again; %s",
		p.URL, byHand(p, seen, "merge it"))
	if mergeErr != nil {
		err = fmt.Errorf("%w: %w", err, mergeErr)
	}
	return durable.Completion{}, err
}

// Reconcile reads the pull request. It never asks for the merge, and never says
// that it was not asked for: one that is open may yet be merged.
func (a merger) Reconcile(ctx context.Context, scheduled engine.ScheduledAction) (durable.Reconciliation, error) {
	ambiguous := durable.Reconciliation{Outcome: durable.Ambiguous}
	p, err := decodePins(scheduled)
	if err != nil {
		return ambiguous, err
	}
	seen, err := read(ctx, a.host, p)
	switch {
	case err != nil:
		err = fmt.Errorf("it is not known whether pull request %s was merged: %w; look at it on GitHub before anything else", p.URL, err)
	case !seen.Merged:
		err = fmt.Errorf("pull request %s is not seen as merged, though an earlier request may still take effect, and it is not repeated: "+
			"approve the same digest again to look again; %s", p.URL, byHand(p, seen, "merge it"))
	}
	if err != nil {
		return ambiguous, err
	}
	c, err := judge(p, seen, nil)
	if err != nil {
		return ambiguous, err
	}
	return durable.Reconciliation{Outcome: durable.Done, Completion: c}, nil
}

func mergeDefinition() (*engine.Definition[mergeData], error) {
	schedule := func(d *mergeData, action string) ([]engine.Action, error) {
		encoded, err := json.Marshal(d.Pins)
		if err != nil {
			return nil, err
		}
		return []engine.Action{{Type: action, Data: encoded}}, nil
	}
	requested := func(action string) func(*mergeData, engine.Event) ([]engine.Action, error) {
		return func(d *mergeData, e engine.Event) ([]engine.Action, error) {
			v, err := decodeEvent[mergeRequest](e)
			if err != nil {
				return nil, err
			}
			*d = mergeData{Pins: v.Pins}
			return schedule(d, action)
		}
	}
	refuse := func(d *mergeData, e engine.Event) ([]engine.Action, error) {
		f, err := decodeEvent[mergeRefused](e)
		d.Failure = f.Reason
		return nil, err
	}
	merged := func(d *mergeData, e engine.Event) ([]engine.Action, error) {
		v, err := decodeEvent[MergeEvidence](e)
		d.Evidence = &v
		return nil, err
	}
	diverged := func(d *mergeData, e engine.Event) ([]engine.Action, error) {
		v, err := decodeEvent[MergeDivergence](e)
		d.Divergence = &v
		return nil, err
	}
	return engine.NewDefinition(func(d mergeData) mergeData { return d }, []engine.Transition[mergeData]{
		{From: MergeApproved, Event: eventRequestedDraft, To: MergeReadying, Callback: requested(actionReady)},
		{From: MergeApproved, Event: mergeEventRequested, To: MergeMerging, Callback: requested(actionMerge)},
		{From: MergeReadying, Event: eventReady, To: MergeMerging, Callback: func(d *mergeData, _ engine.Event) ([]engine.Action, error) {
			return schedule(d, actionMerge)
		}},
		{From: MergeReadying, Event: mergeEventRefused, To: MergeApproved, Callback: refuse},
		{From: MergeReadying, Event: eventMerged, To: MergeMerged, Callback: merged},
		{From: MergeReadying, Event: eventDiverged, To: MergeDiverged, Callback: diverged},
		{From: MergeMerging, Event: mergeEventRefused, To: MergeApproved, Callback: refuse},
		{From: MergeMerging, Event: eventMerged, To: MergeMerged, Callback: merged},
		{From: MergeMerging, Event: eventDiverged, To: MergeDiverged, Callback: diverged},
	})
}

// MergeConfig describes the merge of one run.
type MergeConfig struct {
	Store *durable.Store

	// Instance identifies the merge of the run in the store.
	Instance string

	Host MergeHost

	// Clock stamps events. Nil means [engine.SystemClock].
	Clock engine.Clock
}

// MergeStatus is the saved merge of a run.
type MergeStatus struct {
	State engine.State
	// Pins is that of the last request; zero if there was none.
	Pins MergePins
	// Active reports that the last request is saved and has not come to an end:
	// it may still be waiting to be taken up, with State still Approved.
	Active  bool
	Refused string // Why the last request was not sent; only if Approved.
	// Evidence is set if Merged, and Divergence if Diverged.
	Evidence   *MergeEvidence
	Divergence *MergeDivergence
}

func mergeStatusOf(state engine.State, d mergeData, events []engine.Event) (MergeStatus, error) {
	s := MergeStatus{State: state, Pins: d.Pins, Active: state == MergeReadying || state == MergeMerging,
		Refused: d.Failure, Evidence: d.Evidence, Divergence: d.Divergence}
	for _, e := range events {
		if state != MergeApproved || e.Type != mergeEventRequested && e.Type != eventRequestedDraft {
			continue
		}
		v, err := decodeEvent[mergeRequest](e)
		if err != nil {
			return s, err
		}
		s.Pins, s.Active, s.Refused = v.Pins, true, ""
		break
	}
	return s, nil
}

// Merge is the open merge of a run. While it is open, no other can open it.
type Merge struct {
	runner   *durable.Runner[mergeData]
	instance string
	clock    engine.Clock

	// mu serializes Run and Request.
	mu sync.Mutex
}

// OpenMerge opens the merge. It calls no host.
func OpenMerge(cfg MergeConfig) (*Merge, error) {
	if cfg.Host == nil {
		return nil, errors.New("sdlc: nil host")
	}
	if cfg.Clock == nil {
		cfg.Clock = engine.SystemClock{}
	}
	def, err := mergeDefinition()
	if err != nil {
		return nil, err
	}
	runner, err := durable.Open(durable.Config[mergeData]{
		Store:      cfg.Store,
		Instance:   cfg.Instance,
		Version:    mergeVersion,
		Definition: def,
		Initial:    MergeApproved,
		Adapters: map[string]durable.Adapter{
			actionReady: readier{host: cfg.Host},
			actionMerge: merger{host: cfg.Host},
		},
		Clock: cfg.Clock,
	})
	if err != nil {
		return nil, err
	}
	if err := runner.Status().Err; err != nil {
		return nil, errors.Join(err, runner.Close())
	}
	return &Merge{runner: runner, instance: cfg.Instance, clock: cfg.Clock}, nil
}

// Run takes up the saved request, if it is the one of digest: an action that did
// not begin is carried out, and one that did is only reconciled. An error means
// that the outcome is not verified.
func (w *Merge) Run(ctx context.Context, digest string) (MergeStatus, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if s := w.status(); s.Pins.Digest != digest {
		return s, errors.New("sdlc: the saved merge is not the approved one, so it is not taken up")
	}
	err := w.drain(ctx)
	return w.status(), err
}

// Request merges as p approves; draft says that the pull request was a draft
// when that was approved. A saved request that has not come to an end is taken
// up, as by Run, only if it is p, and else nothing is done. p is saved only if
// nothing of an earlier one was, or can still be, sent. An error means that the
// outcome is not verified.
func (w *Merge) Request(ctx context.Context, p MergePins, draft bool) (MergeStatus, error) {
	if err := p.validate(); err != nil {
		return MergeStatus{}, err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	switch s := w.status(); {
	case s.Active && s.Pins == p:
		err := w.drain(ctx)
		return w.status(), err
	case s.Active:
		return s, fmt.Errorf("sdlc: an earlier merge of pull request %s is not finished, so no other is asked for", s.Pins.URL)
	case s.State != MergeApproved && s.Pins == p:
		return s, nil
	case s.State != MergeApproved:
		return s, fmt.Errorf("sdlc: an earlier merge of pull request %s is %s, so no other is asked for", s.Pins.URL, s.State)
	}
	encoded, err := json.Marshal(mergeRequest{Pins: p})
	if err != nil {
		return w.status(), err
	}
	event := mergeEventRequested
	if draft {
		event = eventRequestedDraft
	}
	if err := w.runner.Submit(ctx, engine.Event{ID: "merge:" + rand.Text(), Type: event, Source: "host",
		Target: w.instance, Timestamp: w.clock.Now(), Data: encoded}); err != nil {
		return w.status(), err
	}
	err = w.drain(ctx)
	return w.status(), err
}

func (w *Merge) drain(ctx context.Context) error {
	for {
		progressed, err := w.runner.Step(ctx)
		if err == nil && progressed {
			continue
		}
		if err == nil || ctx.Err() == nil {
			return err
		}
		// The result of an action that finished is handled all the same, which
		// calls no host: a verified merge is not reported as unknown.
		for s := w.runner.Status(); len(s.Actions) == 0 && len(s.Events) > 0; s = w.runner.Status() {
			if _, serr := w.runner.Step(context.WithoutCancel(ctx)); serr != nil {
				return serr
			}
		}
		actions := w.runner.Status().Actions
		if state := w.runner.Status().State; len(actions) == 0 && (state == MergeMerged || state == MergeDiverged) {
			return nil
		}
		if len(actions) > 0 && actions[0].Started {
			return fmt.Errorf("sdlc: a request to GitHub may have been sent, and it will not be sent again: %w", err)
		}
		return err
	}
}

func (w *Merge) status() MergeStatus {
	s := w.runner.Status()
	// A request event that cannot be read is not Active; taking it up pauses.
	status, _ := mergeStatusOf(s.State, s.Data, s.Events)
	return status
}

// Close waits for a step in progress and releases the instance.
func (w *Merge) Close() error { return w.runner.Close() }

// PeekMerge reads a saved merge without opening it, and whether there is one.
func PeekMerge(dir, instance string) (MergeStatus, bool, error) {
	saved, found, err := durable.Peek[mergeData](dir, instance)
	if err != nil || !found {
		return MergeStatus{}, false, err
	}
	if saved.Version != mergeVersion {
		return MergeStatus{}, false, fmt.Errorf("sdlc: instance %q was saved as %q, and this build reads %q", instance, saved.Version, mergeVersion)
	}
	status, err := mergeStatusOf(saved.State, saved.Data, saved.Events)
	if err != nil {
		return MergeStatus{}, false, err
	}
	return status, true, nil
}
