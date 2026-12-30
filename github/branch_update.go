package github

// The one change of a pull request: a pinned fast-forward of its branch, judged
// by what is read back. The host injects both the read and the push; whether to
// make the update, and what to do about how it ended, is the caller's.

import (
	"context"
	"errors"
	"fmt"
)

// RemoteHead is where the remote has a pull request: its branch and, which can
// lag behind, the pull request itself.
type RemoteHead struct {
	Branch      string
	PullRequest string
}

// At reports whether both are at sha.
func (h RemoteHead) At(sha string) bool { return h.Branch == sha && h.PullRequest == sha }

// Readback says what a [RemoteHead] shows of an update from one commit to
// another.
type Readback int

// The readbacks.
const (
	ReadbackUnknown Readback = iota // They differ, or are at another commit.
	ReadbackOld                     // Both are at the old commit.
	ReadbackNew                     // Both are at the new commit.
)

// validPins reports whether old and new are two different full commit SHAs.
func validPins(old, new string) bool {
	return old != new && fullSHA.MatchString(old) && fullSHA.MatchString(new)
}

// Readback classifies h against an update from old to new. It is
// [ReadbackUnknown] unless those are two different full commit SHAs.
func (h RemoteHead) Readback(old, new string) Readback {
	switch {
	case !validPins(old, new):
		return ReadbackUnknown
	case h.At(new):
		return ReadbackNew
	case h.At(old):
		return ReadbackOld
	}
	return ReadbackUnknown
}

// FastForward is the update of a pull request's branch from the commit Old to
// New.
type FastForward struct {
	Old, New string
	// Observe reads where the pull request is. It fails unless it is still the
	// pull request that may be updated.
	Observe func(context.Context) (RemoteHead, error)
	// Push moves the branch from old to new, which are Old and New, only if new
	// descends from old and the branch is at old. It returns nil only if this
	// call moved it.
	Push func(ctx context.Context, old, new string) error
}

// FastForwardResult is how an update whose outcome is known ended.
type FastForwardResult struct {
	// Pushed says that this call's push moved the branch.
	Pushed bool
	// Failure is why the pull request is not at New, or nil if it is.
	Failure error
}

// Apply pushes only if the pull request is at Old now, and believes only what it
// reads back. It pushes at most once. An error means that what became of the
// update is unknown, that ctx is done, or that u cannot be applied: without both
// callbacks and two different full commit SHAs, neither callback is called.
func (u FastForward) Apply(ctx context.Context) (FastForwardResult, error) {
	var none FastForwardResult
	switch {
	case u.Observe == nil || u.Push == nil:
		return none, errors.New("fast-forward: Observe and Push are both required")
	case !validPins(u.Old, u.New):
		return none, fmt.Errorf("fast-forward: %q and %q are not two different full commit SHAs", u.Old, u.New)
	}
	head, err := u.Observe(ctx)
	switch {
	case ctx.Err() != nil:
		return none, ctx.Err()
	case err != nil:
		return FastForwardResult{Failure: fmt.Errorf("nothing was sent: %v", err)}, nil
	}
	switch readback := head.Readback(u.Old, u.New); {
	case readback == ReadbackNew:
		return none, nil
	case head.Branch == u.New:
		return none, errors.New("the branch has the new commit, but the pull request does not show it yet")
	case readback != ReadbackOld:
		return FastForwardResult{Failure: fmt.Errorf("nothing was sent: the branch is at %q and the pull request at %q, not at %s",
			head.Branch, head.PullRequest, u.Old)}, nil
	}
	pushErr := u.Push(ctx, u.Old, u.New)
	after, err := u.Observe(ctx)
	if cerr := ctx.Err(); cerr != nil {
		return none, cerr
	}
	if err != nil {
		return none, fmt.Errorf("what became of the push is unknown: %w", errors.Join(err, pushErr))
	}
	switch readback := after.Readback(u.Old, u.New); {
	case readback == ReadbackNew:
		return FastForwardResult{Pushed: pushErr == nil}, nil
	case readback == ReadbackOld && pushErr != nil:
		return FastForwardResult{Failure: pushErr}, nil
	}
	// Anything else, such as a third commit, may follow a push that landed.
	return none, errors.Join(fmt.Errorf("what became of the push is unknown: the branch reads back at %q and the pull request at %q",
		after.Branch, after.PullRequest), pushErr)
}
