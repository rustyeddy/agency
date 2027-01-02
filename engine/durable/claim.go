package durable

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"slices"
	"time"
)

const (
	DefaultClaim = 5 * time.Minute // The duration if none is given.
	MaxClaim     = time.Hour
)

// Claim is the right of a worker to finish an external action until it expires.
type Claim struct {
	// Token proves the claim. It is empty in a Status and in a Saved.
	Token   string
	Worker  string
	Expires time.Time
	Attempt int       // Counts the claims of the action, from 1.
	Claimed time.Time // When the claim was made; a renewal does not change it.
}

// Claim takes a waiting action for a worker, for d, or [DefaultClaim] if d is
// zero. It returns only once the claim is saved. An action that has a claim
// gives [ErrClaimed]. A paused runner refuses with its pause error.
func (r *Runner[C]) Claim(ctx context.Context, actionID, worker string, d time.Duration) (Claim, error) {
	d, err := claimDuration(d)
	if err != nil {
		return Claim{}, err
	}
	if worker == "" {
		return Claim{}, errors.New("durable: empty worker name")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	// Checked with the lock held, as ctx may be cancelled while waiting for it.
	if err := ctx.Err(); err != nil {
		return Claim{}, err
	}
	i, err := r.outside(actionID)
	if err != nil {
		return Claim{}, err
	}
	if r.paused != nil {
		return Claim{}, r.paused
	}
	if err := r.lostPause(); err != nil {
		return Claim{}, err
	}
	switch a := r.snap.Actions[i]; {
	case a.Status != statusWaiting:
		return Claim{}, fmt.Errorf("durable: action %q is not waiting", actionID)
	case a.Claim != nil:
		return Claim{}, fmt.Errorf("%w: %q", ErrClaimed, actionID)
	}
	next, err := r.draft()
	if err != nil {
		return Claim{}, err
	}
	now := r.clock.Now()
	next.Actions[i].Claim = &storedClaim{Token: rand.Text(), Worker: text(worker), Expires: now.Add(d), Claimed: now}
	next.Actions[i].Attempts++
	return r.commitClaim(next, i)
}

// Renew sets the expiry of a claim to now plus d, or plus [DefaultClaim] if d is
// zero, which may also shorten it. It returns only once that is saved. It gives
// [ErrClaimEnded] unless token is that of the current claim and the claim has not
// expired. Renew works while the runner is paused.
func (r *Runner[C]) Renew(ctx context.Context, actionID, token string, d time.Duration) (Claim, error) {
	d, err := claimDuration(d)
	if err != nil {
		return Claim{}, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return Claim{}, err
	}
	i, err := r.outside(actionID)
	if err != nil {
		return Claim{}, err
	}
	// One instant, so that a claim is never extended from its expiry or later.
	now := r.clock.Now()
	if !holds(r.snap.Actions[i], token, now) {
		return Claim{}, fmt.Errorf("%w: %q", ErrClaimEnded, actionID)
	}
	next, err := r.draft()
	if err != nil {
		return Claim{}, err
	}
	next.Actions[i].Claim.Expires = now.Add(d)
	return r.commitClaim(next, i)
}

// CompleteClaim does what [Runner.Complete] does, for the holder of the claim.
// The same completion again with the same token does nothing, however late;
// another one gives [ErrFinished]. It gives [ErrClaimEnded] unless token is that
// of the current claim and the claim has not expired. CompleteClaim works while
// the runner is paused.
func (r *Runner[C]) CompleteClaim(ctx context.Context, actionID, token string, c Completion) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	i, err := r.outside(actionID)
	if err != nil {
		return err
	}
	a := r.snap.Actions[i]
	digest := completionDigest(c)
	if lastHolder(a, token) {
		return again(a, digest)
	}
	if !holds(a, token, r.clock.Now()) {
		return fmt.Errorf("%w: %q", ErrClaimEnded, actionID)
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

func claimDuration(d time.Duration) (time.Duration, error) {
	switch {
	case d == 0:
		return DefaultClaim, nil
	case d < 0 || d > MaxClaim:
		return 0, fmt.Errorf("durable: claim duration %v is not between 0 and %v", d, MaxClaim)
	}
	return d, nil
}

// outside returns the index of an action that is finished from outside. The
// saved action decides, as for [Runner.Complete]. r.mu must be held.
func (r *Runner[C]) outside(actionID string) (int, error) {
	if r.unlock == nil {
		return 0, ErrClosed
	}
	i := slices.IndexFunc(r.snap.Actions, func(a storedAction) bool { return string(a.ID) == actionID })
	if i < 0 {
		return 0, fmt.Errorf("%w: %q", ErrUnknownAction, actionID)
	}
	switch a := r.snap.Actions[i]; {
	case a.Status == statusWaiting, a.Status == statusLost, a.Status == statusDone && a.Digest != nil:
		return i, nil
	}
	return 0, errNotOutside(actionID)
}

func errNotOutside(actionID string) error {
	return fmt.Errorf("durable: action %q is not finished from outside", actionID)
}

// lastHolder reports whether token is that of the last claim of a finished
// action, which keeps it to recognize its holder.
func lastHolder(a storedAction, token string) bool {
	return a.Status == statusDone && a.Claim != nil && a.Claim.Token == token
}

// again answers another completion of a finished action.
func again(a storedAction, digest []byte) error {
	if !bytes.Equal(a.Digest, digest) {
		return fmt.Errorf("%w: %q", ErrFinished, string(a.ID))
	}
	return nil
}

// holds reports whether token is that of the claim of a, and that claim is
// current and has not expired at now.
func holds(a storedAction, token string, now time.Time) bool {
	return a.Status == statusWaiting && a.Claim != nil && a.Claim.Token == token && a.Claim.Expires.After(now)
}

// commitClaim saves next, wakes [Runner.Run] and returns the claim of action i.
// r.mu must be held.
func (r *Runner[C]) commitClaim(next snapshot, i int) (Claim, error) {
	if err := r.commit(next); err != nil {
		return Claim{}, err
	}
	r.notify()
	a := r.snap.Actions[i]
	c := publicClaim(a)
	c.Token = a.Claim.Token
	return *c, nil
}

// publicClaim returns the claim of an action without its token, or nil.
func publicClaim(a storedAction) *Claim {
	if a.Claim == nil {
		return nil
	}
	return &Claim{Worker: string(a.Claim.Worker), Expires: a.Claim.Expires, Attempt: a.Attempts, Claimed: a.Claim.Claimed}
}

// nextExpiry returns the waiting action whose claim expires first, then by the
// order of the actions. r.mu must be held.
func (r *Runner[C]) nextExpiry() (index int, expires time.Time, ok bool) {
	for i, a := range r.snap.Actions {
		if a.Status == statusWaiting && a.Claim != nil && (!ok || a.Claim.Expires.Before(expires)) {
			index, expires, ok = i, a.Claim.Expires, true
		}
	}
	return index, expires, ok
}

// lapse handles the expired claim of action i in one commit: the action waits
// again if another attempt is allowed, and is lost otherwise. r.mu must be held.
func (r *Runner[C]) lapse(i int) error {
	a := r.snap.Actions[i]
	allowed := 1
	if r.attempts != nil {
		allowed = max(allowed, r.attempts(r.scheduled(a)))
	}
	next, err := r.draft()
	if err != nil {
		return err
	}
	if a.Attempts < allowed {
		next.Actions[i].Claim = nil
	} else {
		next.Actions[i].Status = statusLost
	}
	return r.commit(next)
}

// lostPause returns the pause error of the first lost action, or nil. It follows
// from the saved status and is not kept in r.paused. r.mu must be held.
func (r *Runner[C]) lostPause() error {
	i := slices.IndexFunc(r.snap.Actions, func(a storedAction) bool { return a.Status == statusLost })
	if i < 0 {
		return nil
	}
	return lostError(r.snap.Actions[i])
}

func lostError(a storedAction) error {
	return fmt.Errorf("%w: %w: action %q, worker %q", ErrPaused, ErrLost, a.ID, a.Claim.Worker)
}
