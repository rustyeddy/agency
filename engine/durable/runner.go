// Package durable runs one instance of an [engine.Definition] with its state
// saved in a local directory, so that it can resume after the process is
// interrupted without losing accepted events or blindly repeating an external
// action. It needs no database server or broker. It decides with
// [engine.Machine.Decide], as in-memory execution does.
//
// A host opens a [Store], opens one [Runner] per instance, submits events and
// calls [Runner.Run]. An action is performed by an [Adapter], or, if its type is
// declared external, finished by the host with [Runner.Complete]. A worker may
// first take such an action for a limited time with [Runner.Claim], and then
// finishes it with [Runner.CompleteClaim]. An action that is lost, because its
// last claim expired, is settled with [Runner.Offer] or [Runner.Settle]. See
// docs/adr/0007-durable-runner.md.
package durable

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rustyeddy/agency/engine"
)

var (
	// ErrPaused reports that the runner does no more work. A new [Open]
	// evaluates the cause again, except that of a lost action, see [ErrLost].
	ErrPaused = errors.New("durable: runner paused")

	// ErrDefinitionUnavailable is a cause of a pause: the instance was saved by
	// another definition version.
	ErrDefinitionUnavailable = errors.New("durable: saved definition version is unavailable")

	// ErrAmbiguousOutcome is a cause of a pause: it is unknown whether an
	// action took effect.
	ErrAmbiguousOutcome = errors.New("durable: ambiguous action outcome")

	// ErrClosed reports a call after [Runner.Close].
	ErrClosed = errors.New("durable: runner closed")

	// ErrUnknownAction reports that the instance has no action with an ID.
	ErrUnknownAction = errors.New("durable: unknown action")

	// ErrFinished reports another completion for a finished action.
	ErrFinished = errors.New("durable: action is already finished with another result")

	// ErrClaimed reports that an action has a claim.
	ErrClaimed = errors.New("durable: action is claimed")

	// ErrClaimEnded reports a token that is not that of a current claim.
	ErrClaimEnded = errors.New("durable: claim has expired or was replaced")

	// ErrLost is a cause of a pause: the last claim of an action expired and no
	// attempt is left. The pause ends, without a new [Open], once every lost
	// action is settled with [Runner.Offer] or [Runner.Settle].
	ErrLost = errors.New("durable: the claim of an action expired")

	// ErrNotLost reports a settlement of an action that is not lost.
	ErrNotLost = errors.New("durable: action is not lost")
)

// Config describes the instance to open.
//
// C is saved with encoding/json and must round-trip through it. Unexported
// fields are lost.
type Config[C any] struct {
	Store *Store

	// Instance identifies the instance, and is the target of its events. It is
	// at most 64 bytes, with no leading or trailing space.
	Instance string

	// Version names the definition version. It is required.
	Version string

	Definition *engine.Definition[C]

	// Initial and Data are used only when creating the instance.
	Initial engine.State
	Data    C

	// Adapters perform actions, by action type. The timer action types are
	// reserved.
	Adapters map[string]Adapter

	// External lists the action types that are finished from outside, with
	// [Runner.Complete]. None of them has an adapter.
	External []string

	// Attempts returns how often an external action may be claimed in all. It is
	// called when a claim expires, and must not call the runner. Nil, or a result
	// below 1, means once: the action is never offered again by itself.
	Attempts func(engine.ScheduledAction) int

	// Clock runs the timers. Nil means [engine.SystemClock].
	Clock engine.Clock
}

// Runner is the single execution owner of one instance. Its methods are safe for
// concurrent use, and [Runner.Submit] works while an action is running. Create
// one with [Open] and release it with [Runner.Close].
//
// Events are handled one at a time, in the order accepted. An unfinished action
// that has an adapter is carried out before the next event is handled; a waiting
// one, claimed or not, holds up nothing. A pause is held in memory only, except
// that of a lost action, which follows from the saved state and lasts until the
// action is settled.
type Runner[C any] struct {
	store    *Store
	instance string
	version  string
	def      *engine.Definition[C]
	adapters map[string]Adapter
	external []string
	attempts func(engine.ScheduledAction) int // may be nil
	clock    engine.Clock

	wake   chan struct{} // capacity 1: an event may have been accepted
	closed chan struct{} // closed by Close

	// stepMu serializes Step and Close. It is taken before mu.
	stepMu sync.Mutex

	// mu guards the fields below. It is never held while calling an adapter.
	mu      sync.Mutex
	snap    snapshot // as last committed; never changed in place
	pos     position
	machine *engine.Machine[C] // nil if the definition is unavailable
	paused  error
	unlock  func() error // nil once closed
}

// PendingAction is an action that is not recorded as finished.
type PendingAction struct {
	engine.ScheduledAction

	// Started reports that execution may have begun.
	Started bool

	// Waiting reports that the action is to be finished with [Runner.Complete],
	// or with [Runner.CompleteClaim] if it is claimed. Started is then false.
	Waiting bool

	// Claim is the claim of the action, without its token, or nil.
	Claim *Claim

	// Attempts counts the claims made, also those that are no more.
	Attempts int

	// Lost reports that the last claim expired and no attempt is left. Waiting
	// is then false.
	Lost bool

	// Settlements are the decisions made when the action was lost, oldest first.
	Settlements []Settlement
}

// Status describes an instance.
type Status[C any] struct {
	State engine.State

	// Data is a copy of the application data. It is zero if the saved
	// definition version is unavailable.
	Data     C
	Revision uint64

	// Err is why the runner is paused, or nil.
	Err error

	// Events are the accepted events not yet processed, oldest first.
	Events []engine.Event

	// Actions are the unfinished actions, in execution order.
	Actions []PendingAction
}

// Open takes ownership of an instance, creating it if the store has none, and
// restores it. It calls no adapter, guard or callback. It returns an error
// matching [ErrLocked] if the instance has another owner.
//
// If the instance was saved by another definition version, Open succeeds with a
// paused runner that leaves the saved state as it is.
func Open[C any](cfg Config[C]) (*Runner[C], error) {
	switch {
	case cfg.Store == nil:
		return nil, errors.New("durable: nil store")
	case cfg.Version == "":
		return nil, errors.New("durable: empty definition version")
	case cfg.Definition == nil:
		return nil, errors.New("durable: nil definition")
	}
	if err := checkInstance(cfg.Instance); err != nil {
		return nil, err
	}
	for typ, a := range cfg.Adapters {
		switch {
		case typ == "":
			return nil, errors.New("durable: adapter with empty action type")
		case typ == engine.ActionStartTimer || typ == engine.ActionCancelTimer:
			return nil, fmt.Errorf("durable: adapter %q: reserved type", typ)
		case a == nil:
			return nil, fmt.Errorf("durable: adapter %q: nil adapter", typ)
		}
	}
	for i, typ := range cfg.External {
		_, adapted := cfg.Adapters[typ]
		switch {
		case typ == "":
			return nil, errors.New("durable: external action with empty action type")
		case typ == engine.ActionStartTimer || typ == engine.ActionCancelTimer:
			return nil, fmt.Errorf("durable: external action %q: reserved type", typ)
		case slices.Contains(cfg.External[:i], typ):
			return nil, fmt.Errorf("durable: external action %q: listed twice", typ)
		case adapted:
			return nil, fmt.Errorf("durable: external action %q: has an adapter", typ)
		}
	}
	r := &Runner[C]{
		store:    cfg.Store,
		instance: cfg.Instance,
		version:  cfg.Version,
		def:      cfg.Definition,
		adapters: maps.Clone(cfg.Adapters),
		external: slices.Clone(cfg.External),
		attempts: cfg.Attempts,
		clock:    cfg.Clock,
		wake:     make(chan struct{}, 1),
		closed:   make(chan struct{}),
	}
	if r.clock == nil {
		r.clock = engine.SystemClock{}
	}

	unlock, err := r.store.lock(r.instance)
	if err != nil {
		return nil, err
	}
	opened := false
	defer func() {
		if !opened {
			_ = unlock()
		}
	}()
	if err := r.restore(cfg.Initial, cfg.Data); err != nil {
		return nil, err
	}
	r.unlock = unlock
	opened = true
	return r, nil
}

// restore loads the instance, first creating it if there is none. It runs before
// the runner is shared.
func (r *Runner[C]) restore(initial engine.State, data C) error {
	payload, pos, found, err := r.store.load(r.instance)
	if err != nil {
		return err
	}
	if found {
		r.pos = pos
		if r.snap, err = decodeSnapshot(payload); err != nil {
			return err
		}
		// The process that created the instance may have failed to do this.
		if err := r.store.syncParents(); err != nil {
			return fmt.Errorf("durable: open instance %q: %w", r.instance, err)
		}
	} else {
		encoded, err := json.Marshal(data)
		if err != nil {
			return fmt.Errorf("durable: encode initial data: %w", err)
		}
		// Checked before the commit, so that unusable data is never saved.
		if _, err := decodeData[C](encoded); err != nil {
			return err
		}
		if err := r.commit(snapshot{Format: snapshotFormat, Version: text(r.version), State: text(initial), Data: encoded}); err != nil {
			return err
		}
	}

	if string(r.snap.Version) != r.version {
		r.pause(fmt.Errorf("%w: saved %q, configured %q", ErrDefinitionUnavailable, r.snap.Version, r.version))
		return nil
	}
	decoded, err := decodeData[C](r.snap.Data)
	if err != nil {
		return err
	}
	r.machine = r.def.Restore(engine.State(r.snap.State), decoded, r.snap.Revision)
	return nil
}

func decodeData[C any](encoded []byte) (C, error) {
	var data C
	if err := json.Unmarshal(encoded, &data); err != nil {
		var zero C
		return zero, fmt.Errorf("durable: decode application data: %w", err)
	}
	return data, nil
}

// draft returns a deep copy of the committed snapshot, to be edited and passed
// to commit. r.mu must be held.
func (r *Runner[C]) draft() (snapshot, error) {
	payload, err := json.Marshal(r.snap)
	if err != nil {
		return snapshot{}, fmt.Errorf("durable: encode snapshot: %w", err)
	}
	return decodeSnapshot(payload)
}

// commit saves next and then makes it the current snapshot. On error the current
// snapshot is unchanged. A stale commit pauses the runner. r.mu must be held.
func (r *Runner[C]) commit(next snapshot) error {
	payload, err := json.Marshal(next)
	if err != nil {
		return fmt.Errorf("durable: encode snapshot: %w", err)
	}
	// Decoded again, so that behavior is the same before and after a restart,
	// and nothing is shared with the caller.
	saved, err := decodeSnapshot(payload)
	if err != nil {
		return err
	}
	pos, err := r.store.append(r.instance, r.pos, payload, r.clock.Now())
	if err != nil {
		if errors.Is(err, engine.ErrStaleRevision) {
			r.pause(err)
		}
		return err
	}
	r.snap, r.pos = saved, pos
	return nil
}

// pause stops further work and returns the pause error. The first cause is kept.
// r.mu must be held.
func (r *Runner[C]) pause(cause error) error {
	if r.paused == nil {
		r.paused = fmt.Errorf("%w: %w", ErrPaused, cause)
	}
	return r.paused
}

// Submit accepts an event. It returns nil only once the event is saved. An event
// whose ID was accepted before is ignored. event.Target must be the instance,
// and IDs starting with the instance ID and "/" are reserved for timer and
// result events. Submit works while the runner is paused.
func (r *Runner[C]) Submit(ctx context.Context, event engine.Event) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	switch {
	case event.Target != r.instance:
		return fmt.Errorf("durable: event target %q is not instance %q", event.Target, r.instance)
	case event.ID == "" || event.Type == "":
		return fmt.Errorf("durable: event needs an ID and a type (ID %q, type %q)", event.ID, event.Type)
	case strings.HasPrefix(event.ID, r.instance+"/"):
		return fmt.Errorf("durable: event ID %q is reserved", event.ID)
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.unlock == nil {
		return ErrClosed
	}
	if r.snap.Seen[event.ID] {
		return nil
	}
	next, err := r.draft()
	if err != nil {
		return err
	}
	next.accept(event)
	if err := r.commit(next); err != nil {
		return err
	}
	r.notify()
	return nil
}

// notify wakes [Runner.Run], if it is waiting.
func (r *Runner[C]) notify() {
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

// Complete records the completion of a waiting action and accepts its result
// event, in one commit. It returns nil only once that is saved. Submitting the
// same completion again does nothing; another one for a finished action is
// refused with an error matching [ErrFinished]. Completions are compared byte for
// byte. Complete works while an action is running and while the runner is paused.
// A claimed action gives [ErrClaimed], and a lost one an error matching
// [ErrLost]; that one is finished with [Runner.Settle].
func (r *Runner[C]) Complete(ctx context.Context, actionID string, c Completion) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.unlock == nil {
		return ErrClosed
	}
	i := slices.IndexFunc(r.snap.Actions, func(a storedAction) bool { return string(a.ID) == actionID })
	if i < 0 {
		return fmt.Errorf("%w: %q", ErrUnknownAction, actionID)
	}
	// The saved action decides, not the configuration: only an action finished
	// from outside is waiting or has a digest.
	a := r.snap.Actions[i]
	digest := completionDigest(c)
	switch {
	case a.Status == statusDone && a.Digest != nil:
		if !bytes.Equal(a.Digest, digest) {
			return fmt.Errorf("%w: %q", ErrFinished, actionID)
		}
		return nil
	case a.Status == statusLost:
		return lostError(a)
	case a.Status != statusWaiting:
		return fmt.Errorf("durable: action %q is not finished from outside", actionID)
	case a.Claim != nil:
		return fmt.Errorf("%w: %q", ErrClaimed, actionID)
	}
	next, err := r.draft()
	if err != nil {
		return err
	}
	next.Actions[i].Digest = digest
	r.finish(&next, i, c)
	if err := r.commit(next); err != nil {
		return err
	}
	r.notify()
	return nil
}

// completionDigest is the SHA-256 of the result's type, the result's data and the
// evidence, each preceded by its length.
func completionDigest(c Completion) []byte {
	h := sha256.New()
	for _, part := range [][]byte{[]byte(c.Result.Type), c.Result.Data, c.Evidence} {
		var length [8]byte
		binary.BigEndian.PutUint64(length[:], uint64(len(part)))
		h.Write(length[:])
		h.Write(part)
	}
	return h.Sum(nil)
}

// Step does at most one unit of work and reports whether it did: it fires one
// due timer, handles one expired claim, carries out the first unfinished action
// that has an adapter, or handles the oldest event, in that order of preference.
//
// A paused runner returns an error matching [ErrPaused]; while an action is lost,
// it also matches [ErrLost], and Step goes on once every lost action is settled.
// If ctx is cancelled and an adapter returns an error,
// Step returns ctx.Err() without pausing.
func (r *Runner[C]) Step(ctx context.Context) (progressed bool, err error) {
	r.stepMu.Lock()
	defer r.stepMu.Unlock()

	action, reconcile, progressed, err := r.prepare(ctx)
	if action == nil {
		return progressed, err
	}
	// r.mu is not held, so that Submit works while the adapter runs.
	return r.perform(ctx, *action, reconcile)
}

// prepare does the work of a step that needs no adapter call. If an action is
// next, it returns the action, saved as started, and whether it must be
// reconciled before it may be executed.
func (r *Runner[C]) prepare(ctx context.Context) (action *storedAction, reconcile, progressed bool, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	switch {
	case r.unlock == nil:
		return nil, false, false, ErrClosed
	case r.paused != nil:
		return nil, false, false, r.paused
	case ctx.Err() != nil:
		return nil, false, false, ctx.Err()
	}
	if err := r.lostPause(); err != nil {
		return nil, false, false, err
	}

	now := r.clock.Now()
	if name, t, ok := r.nextTimer(); ok && !t.Deadline.After(now) {
		if err := r.expire(name, t, now); err != nil {
			return nil, false, false, r.failure(err)
		}
		return nil, false, true, nil
	}

	if i, expires, ok := r.nextExpiry(); ok && !expires.After(now) {
		if err := r.lapse(i); err != nil {
			return nil, false, false, r.failure(err)
		}
		return nil, false, true, nil
	}

	runnable := func(a storedAction) bool {
		return a.Status != statusDone && a.Status != statusWaiting && a.Status != statusLost
	}
	if i := slices.IndexFunc(r.snap.Actions, runnable); i >= 0 {
		a := r.snap.Actions[i]
		if _, ok := r.adapters[string(a.Type)]; !ok {
			return nil, false, false, r.pause(fmt.Errorf("durable: action %q: no adapter for type %q", a.ID, a.Type))
		}
		switch a.Status {
		case statusPending:
			next, err := r.draft()
			if err != nil {
				return nil, false, false, err
			}
			next.Actions[i].Status = statusStarted
			if err := r.commit(next); err != nil {
				return nil, false, false, r.failure(err)
			}
			a = r.snap.Actions[i]
		case statusStarted:
			reconcile = true
		default:
			return nil, false, false, r.pause(fmt.Errorf("durable: action %q: unknown status %q", a.ID, a.Status))
		}
		return &a, reconcile, false, nil
	}

	if len(r.snap.Inbox) == 0 {
		return nil, false, false, nil
	}
	if err := r.handle(); err != nil {
		return nil, false, false, r.failure(err)
	}
	return nil, false, true, nil
}

// failure returns the pause error if err paused the runner, and err otherwise.
// r.mu must be held.
func (r *Runner[C]) failure(err error) error {
	if r.paused != nil {
		return r.paused
	}
	return err
}

// nextTimer returns the armed timer with the earliest deadline, then name. r.mu
// must be held.
func (r *Runner[C]) nextTimer() (name string, timer storedTimer, ok bool) {
	for _, n := range slices.Sorted(maps.Keys(r.snap.Timers)) {
		if t := r.snap.Timers[n]; t.Armed && (!ok || t.Deadline.Before(timer.Deadline)) {
			name, timer, ok = n, t, true
		}
	}
	return name, timer, ok
}

// expire disarms a timer and accepts its expiry in one commit. r.mu must be
// held.
func (r *Runner[C]) expire(name string, t storedTimer, now time.Time) error {
	data, err := json.Marshal(engine.TimerExpiry{Name: name, Generation: t.Latest, Deadline: t.Deadline})
	if err != nil {
		return r.pause(fmt.Errorf("durable: timer %q: %w", name, err))
	}
	next, err := r.draft()
	if err != nil {
		return err
	}
	disarmed := next.Timers[name]
	disarmed.Armed = false
	next.Timers[name] = disarmed
	next.accept(engine.Event{
		ID:        fmt.Sprintf("%s/timer/%s/%d", r.instance, name, t.Latest),
		Type:      engine.TimerExpired,
		Source:    "timer",
		Target:    r.instance,
		Timestamp: now,
		Data:      data,
	})
	return r.commit(next)
}

// handle decides the oldest event and commits the outcome. r.mu must be held.
func (r *Runner[C]) handle() error {
	next, err := r.draft()
	if err != nil {
		return err
	}
	event := next.Inbox[0].event()
	next.Inbox = next.Inbox[1:]

	decision, err := r.machine.Decide(event, r.machine.Snapshot().Revision)
	if err != nil {
		return r.pause(fmt.Errorf("durable: event %q: %w", event.ID, err))
	}
	if !decision.Handled {
		return r.commit(next)
	}

	// Everything is checked before the commit, so that a decision either takes
	// effect as a whole or not at all.
	revision := decision.BaseRevision + 1
	for i, a := range decision.Actions {
		switch a.Type {
		case engine.ActionStartTimer, engine.ActionCancelTimer:
			p, err := engine.DecodeTimerAction(a)
			if err != nil {
				return r.pause(fmt.Errorf("durable: event %q: action %d (%q): %w", event.ID, i, a.Type, err))
			}
			next.applyTimer(a.Type, p)
		default:
			status := statusPending
			if slices.Contains(r.external, a.Type) {
				status = statusWaiting
			} else if _, ok := r.adapters[a.Type]; !ok {
				return r.pause(fmt.Errorf("durable: event %q: action %d (%q): no adapter registered", event.ID, i, a.Type))
			}
			next.Actions = append(next.Actions, storedAction{
				ID:      text(fmt.Sprintf("%s/%d/%d", r.instance, revision, i)),
				CauseID: text(event.ID),
				Type:    text(a.Type),
				Data:    a.Data,
				Status:  status,
			})
		}
	}
	encoded, err := json.Marshal(decision.Data)
	if err != nil {
		return r.pause(fmt.Errorf("durable: event %q: encode application data: %w", event.ID, err))
	}
	data, err := decodeData[C](encoded)
	if err != nil {
		return r.pause(fmt.Errorf("durable: event %q: %w", event.ID, err))
	}
	next.State = text(decision.To)
	next.Data = encoded
	next.Revision = revision
	next.Version = text(r.version)
	if err := r.commit(next); err != nil {
		return err
	}
	r.machine = r.def.Restore(decision.To, data, revision)
	return nil
}

// applyTimer changes a timer as [engine.Timers] would.
func (s *snapshot) applyTimer(actionType string, p engine.TimerExpiry) {
	if s.Timers == nil {
		s.Timers = make(timerSet)
	}
	t := s.Timers[p.Name]
	switch {
	case actionType == engine.ActionStartTimer:
		if p.Generation <= t.Latest || t.Cancelled[p.Generation] {
			return
		}
		t.Latest, t.Armed, t.Deadline = p.Generation, true, p.Deadline
		maps.DeleteFunc(t.Cancelled, func(g uint64, _ bool) bool { return g <= p.Generation })
	case p.Generation == t.Latest:
		t.Armed = false
	case p.Generation > t.Latest:
		if t.Cancelled == nil {
			t.Cancelled = make(map[uint64]bool)
		}
		t.Cancelled[p.Generation] = true
	}
	s.Timers[p.Name] = t
}

func (r *Runner[C]) scheduled(a storedAction) engine.ScheduledAction {
	return scheduledAction(r.instance, a)
}

// scheduledAction is a copy of the action of an instance.
func scheduledAction(instance string, a storedAction) engine.ScheduledAction {
	return engine.ScheduledAction{
		ID:      string(a.ID),
		Target:  instance,
		CauseID: string(a.CauseID),
		Action:  engine.Action{Type: string(a.Type), Data: bytes.Clone(a.Data)},
	}
}

// perform carries out a started action and records its completion.
func (r *Runner[C]) perform(ctx context.Context, a storedAction, reconcile bool) (bool, error) {
	adapter := r.adapters[string(a.Type)]
	if reconcile {
		found, err := adapter.Reconcile(ctx, r.scheduled(a))
		if err != nil {
			return false, r.interrupted(ctx, fmt.Errorf("%w: reconcile action %q: %w", ErrAmbiguousOutcome, a.ID, err))
		}
		switch found.Outcome {
		case Done:
			return r.complete(string(a.ID), found.Completion)
		case NotDone:
			if err := ctx.Err(); err != nil {
				return false, err
			}
		default:
			r.mu.Lock()
			defer r.mu.Unlock()
			return false, r.pause(fmt.Errorf("%w: action %q", ErrAmbiguousOutcome, a.ID))
		}
	}
	completion, err := adapter.Execute(ctx, r.scheduled(a))
	if err != nil {
		// The action stays started, so that the next Open reconciles it.
		return false, r.interrupted(ctx, fmt.Errorf("durable: execute action %q: %w", a.ID, err))
	}
	return r.complete(string(a.ID), completion)
}

// interrupted handles an adapter error: it pauses the runner, unless ctx is
// cancelled.
func (r *Runner[C]) interrupted(ctx context.Context, cause error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.pause(cause)
}

// complete records the completion of an action and accepts its result event in
// one commit.
func (r *Runner[C]) complete(id string, c Completion) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	// Taken now, as events may have been accepted while the action ran.
	next, err := r.draft()
	if err != nil {
		return false, err
	}
	i := slices.IndexFunc(next.Actions, func(a storedAction) bool { return string(a.ID) == id })
	if i < 0 {
		return false, r.pause(fmt.Errorf("durable: action %q is missing", id))
	}
	r.finish(&next, i, c)
	if err := r.commit(next); err != nil {
		return false, r.failure(err)
	}
	return true, nil
}

// finish marks an action of next done and accepts its result event. r.mu must be
// held.
func (r *Runner[C]) finish(next *snapshot, i int, c Completion) {
	id := string(next.Actions[i].ID)
	next.Actions[i].Status = statusDone
	next.Actions[i].Evidence = c.Evidence
	if c.Result.Type != "" {
		next.accept(engine.Event{
			ID:        id + "/result",
			Type:      c.Result.Type,
			Source:    string(next.Actions[i].Type),
			Target:    r.instance,
			Timestamp: r.clock.Now(),
			CauseID:   id,
			Data:      c.Result.Data,
		})
	}
}

// Run calls [Runner.Step] while there is work, and then waits for a submitted
// event, a completed action, a claim or renewal, a timer or the expiry of a
// claim. It returns nil when ctx is cancelled, and otherwise the error that
// stopped it, which matches [ErrPaused] if the runner paused or an action is
// lost. Settling the lost actions does not restart it: the host calls Run again.
func (r *Runner[C]) Run(ctx context.Context) error {
	for ctx.Err() == nil {
		progressed, err := r.Step(ctx)
		if err != nil {
			// Compared directly: a pause caused by an error that wraps
			// ctx.Err() must still be returned.
			if err == ctx.Err() {
				return nil
			}
			return err
		}
		if !progressed {
			r.Wait(ctx)
		}
	}
	return nil
}

// Wait is for a host that calls [Runner.Step] itself. It returns when there may
// be work to do, when ctx is canceled and when the runner is closed; it may
// also return without work. While the runner is paused or an action is lost,
// Step refuses, so Wait does not return for a due timer or an expired claim:
// only for a change made by the host, such as a settlement.
func (r *Runner[C]) Wait(ctx context.Context) {
	r.mu.Lock()
	var at time.Time
	armed := false
	if r.paused == nil && r.lostPause() == nil {
		var timer storedTimer
		_, timer, armed = r.nextTimer()
		at = timer.Deadline
		if _, expires, ok := r.nextExpiry(); ok && (!armed || expires.Before(at)) {
			at, armed = expires, true
		}
	}
	r.mu.Unlock()

	var fired <-chan time.Time
	if armed {
		alarm, stop := r.clock.Alarm(at)
		defer stop()
		fired = alarm
	}
	select {
	case <-ctx.Done():
	case <-r.wake:
	case <-fired:
	case <-r.closed:
	}
}

// Status returns a copy of the current status of the instance.
func (r *Runner[C]) Status() Status[C] {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := Status[C]{State: engine.State(r.snap.State), Revision: r.snap.Revision, Err: r.paused}
	if s.Err == nil {
		s.Err = r.lostPause()
	}
	if r.machine != nil {
		s.Data = r.machine.Snapshot().Data
	}
	for _, stored := range r.snap.Inbox {
		e := stored.event()
		e.Data = bytes.Clone(e.Data)
		s.Events = append(s.Events, e)
	}
	for _, a := range r.snap.Actions {
		if a.Status != statusDone {
			s.Actions = append(s.Actions, PendingAction{ScheduledAction: r.scheduled(a), Started: a.Status == statusStarted, Waiting: a.Status == statusWaiting,
				Claim: publicClaim(a), Attempts: a.Attempts, Lost: a.Status == statusLost, Settlements: publicSettlements(a)})
		}
	}
	return s
}

// FinishedAction is an action that is recorded as finished.
type FinishedAction struct {
	engine.ScheduledAction
	Claim       *Claim       // The last one, without its token, or nil.
	Settlements []Settlement // Oldest first.
}

// Finished returns the finished actions, in execution order.
func (r *Runner[C]) Finished() []FinishedAction {
	r.mu.Lock()
	defer r.mu.Unlock()
	return finishedActions(r.instance, r.snap.Actions)
}

// finishedActions returns copies of the finished ones of actions.
func finishedActions(instance string, actions []storedAction) []FinishedAction {
	var out []FinishedAction
	for _, a := range actions {
		if a.Status == statusDone {
			out = append(out, FinishedAction{ScheduledAction: scheduledAction(instance, a),
				Claim: publicClaim(a), Settlements: publicSettlements(a)})
		}
	}
	return out
}

// Close waits for a step in progress and releases ownership of the instance. It
// is safe to call more than once.
func (r *Runner[C]) Close() error {
	r.stepMu.Lock()
	defer r.stepMu.Unlock()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.unlock == nil {
		return nil
	}
	unlock := r.unlock
	r.unlock = nil
	close(r.closed)
	return unlock()
}
