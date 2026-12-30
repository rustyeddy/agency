package delivery

// The durable local work of a merge and of a cleanup.

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/rustyeddy/agency/engine/durable"
	"github.com/rustyeddy/agency/internal/develop"
	"github.com/rustyeddy/agency/internal/repo"
	"github.com/rustyeddy/agency/workflows/sdlc"
)

// localStore is where the local work is kept, below the journal.
const localStore = "sdlc-local"

// localName is the ID, in localStore, of the local work of the run that digest
// approved, by a merge if update and else by a cleanup.
func localName(run develop.Report, digest string, update bool) string {
	kind := "cleanup"
	if update {
		kind = "merge"
	}
	return "local-" + hashed(kind, strings.ToLower(run.Plan.Repo), run.RunID, digest)
}

// peekLocal reads the saved local work of an approval. It writes nothing.
func peekLocal(l loadedRun, digest string, update bool) (sdlc.LocalStatus, bool, error) {
	s, found, err := sdlc.PeekLocal(filepath.Join(l.dir, localStore), localName(l.run, digest, update))
	if err != nil {
		return s, false, fmt.Errorf("read the saved local work of run %s: %w", l.run.RunID, err)
	}
	return s, found, nil
}

// localPins is the plan c, approved by digest, as it is saved.
func localPins(c develop.Cleanup, digest, url, branch string) sdlc.LocalPins {
	p := sdlc.LocalPins{Digest: digest, RunID: c.RunID, Repo: c.Repo, Checkout: []byte(c.Checkout()),
		Pull: c.Pull, URL: url, Head: c.Head, Branch: branch, Cleanup: c.Digest()}
	for _, i := range c.Items {
		item := sdlc.LocalItem{Path: []byte(i.Path), Branch: i.Branch, Worktree: []byte(i.Worktree), Commit: i.Commit, ID: i.ID, Mark: i.Mark}
		for _, name := range i.Ignored {
			item.Ignored = append(item.Ignored, []byte(name))
		}
		p.Items = append(p.Items, item)
	}
	return p
}

func cleanupItem(i sdlc.LocalItem) develop.CleanupItem {
	item := develop.CleanupItem{Path: string(i.Path), Branch: i.Branch, Worktree: string(i.Worktree), Commit: i.Commit, ID: i.ID, Mark: i.Mark}
	for _, name := range i.Ignored {
		item.Ignored = append(item.Ignored, string(name))
	}
	return item
}

// cleanupOf is the cleanup that p saved.
func cleanupOf(p sdlc.LocalPins) develop.Cleanup {
	c := develop.Cleanup{Repo: p.Repo, RunID: p.RunID, Pull: p.Pull, Head: p.Head}
	for _, i := range p.Items {
		c.Items = append(c.Items, cleanupItem(i))
	}
	return develop.RestoreCleanup(c, string(p.Checkout), p.Branch)
}

// verifyMerged reads the pull request by its number, and fails unless it is still
// merged with that head into that branch, which is still the default one.
func verifyMerged(ctx context.Context, local *repo.Repo, name string, number int, url, head, branch string) error {
	rctx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	pr, err := local.ReadPullRecord(rctx, name, number, url)
	if err != nil {
		return err
	}
	var meta struct {
		DefaultBranch string `json:"default_branch"`
	}
	if err := local.ReadGitHub(rctx, "repos/"+name, &meta); err != nil {
		return err
	}
	if pr.Merged == nil || !*pr.Merged || pr.Head.SHA != head || pr.Base.Ref != branch ||
		!pr.Head.In(name) || !pr.Base.In(name) || meta.DefaultBranch != branch {
		return fmt.Errorf("pull request %s is not read back as merged with head %s into the default branch %q, so nothing more is done: look at it on GitHub",
			url, head, branch)
	}
	return nil
}

// admitLocal fails unless saved work may be taken up here: by the same run, in
// the same checkout, and without removing the journal.
func admitLocal(local *repo.Repo, l loadedRun, p sdlc.LocalPins) error {
	if p.RunID != l.run.RunID || !strings.EqualFold(p.Repo, l.run.Plan.Repo) {
		return fmt.Errorf("the saved local work is not of run %s", l.run.RunID)
	}
	root, err := filepath.EvalSymlinks(local.Root)
	if err != nil {
		return err
	}
	if root != string(p.Checkout) {
		return fmt.Errorf("the checkout is %q, not the approved %q: look at the preview again", root, p.Checkout)
	}
	c := cleanupOf(p)
	if c.Digest() != p.Cleanup {
		return fmt.Errorf("the saved local work of run %s is not what was approved", l.run.RunID)
	}
	dir, err := filepath.EvalSymlinks(l.dir)
	if err != nil {
		return err
	}
	for _, i := range c.Items {
		if i.Worktree != "" && develop.Under(i.Worktree, dir) {
			return &JournalInsideError{RunID: l.run.RunID, Journal: dir, Worktree: i.Worktree}
		}
	}
	return nil
}

// boundTo fails unless the saved local work p is of the verified merge pins, and
// holds the cleanup that was approved with it, or nothing to remove.
func boundTo(p sdlc.LocalPins, pins sdlc.MergePins) error {
	if !p.Update || p.Digest != pins.Digest || p.RunID != pins.RunID || !strings.EqualFold(p.Repo, pins.Repo) ||
		p.Pull != pins.Pull || p.URL != pins.URL || p.Head != pins.Commit || p.Branch != pins.BaseBranch ||
		p.Cleanup != pins.Cleanup && !cleanupOf(p).Empty() {
		return fmt.Errorf("the saved local work of run %s is not that of the verified merge of pull request %s, so it is not carried out",
			pins.RunID, pins.URL)
	}
	return nil
}

// runLocal saves p, unless it was saved, and does what is left of it.
func (s Service) runLocal(ctx context.Context, l loadedRun, local *repo.Repo, name string, p sdlc.LocalPins) (sdlc.LocalStatus, error) {
	var none sdlc.LocalStatus
	_, dir, err := s.openJournal(l.dir)
	if err != nil {
		return none, err
	}
	store, err := durable.OpenStore(filepath.Join(dir, localStore))
	if err != nil {
		return none, err
	}
	w, err := sdlc.OpenLocal(sdlc.LocalConfig{Store: store, Instance: localName(l.run, p.Digest, p.Update),
		Host: &localHost{local: local, name: name}})
	if err != nil {
		return none, err
	}
	defer w.Close()
	return w.Request(ctx, p)
}

// localReport is what one call did of the local work, and what is left.
type localReport struct {
	removed develop.Cleanup // Its items hold only what this call removed.
	updated bool            // The checkout was updated, by this call or an earlier one.
	// unchanged says that the pull had nothing to move.
	unchanged bool
	pullErr   error // Why the checkout was not updated, or nil.
	left      error // Why the removal was not finished, or nil.
}

// reportLocal compares the work as it was before the call with what it is after.
// p is the plan of the call, and runErr the error of running it.
func reportLocal(p sdlc.LocalPins, before, after sdlc.LocalStatus, runErr error) localReport {
	var r localReport
	if len(after.Steps) == 0 {
		after = before // The saved work could not be opened.
	}
	r.removed = cleanupOf(p)
	done := make([]develop.CleanupItem, len(r.removed.Items))
	for i, item := range r.removed.Items {
		done[i] = develop.CleanupItem{Path: item.Path, Branch: item.Branch}
	}
	if len(after.Steps) == 0 {
		r.removed.Items = done
		if runErr != nil {
			if p.Update {
				r.pullErr = runErr
			}
			r.left = fmt.Errorf("%w; nothing was removed", runErr)
		}
		return r
	}
	earlier := func(step sdlc.LocalStep) bool {
		return slices.ContainsFunc(before.Steps, func(b sdlc.LocalStep) bool {
			return b.Kind == step.Kind && b.Item == step.Item && b.Settled()
		})
	}
	var removed, unknown, remaining []string
	var cause error
	// The step under way, if the call ended in an error: it may have been done.
	flying := -1
	if after.Active && runErr != nil {
		flying = slices.IndexFunc(after.Steps, func(s sdlc.LocalStep) bool { return s.Outcome == "" })
	}
	for n, step := range after.Steps {
		if step.Kind == sdlc.LocalUpdate {
			switch {
			case n == flying:
				r.pullErr = fmt.Errorf("%w: %w", ErrUpdateUnknown, runErr)
			case step.Outcome == sdlc.LocalDone:
				r.updated = true
			case step.Outcome == sdlc.LocalUnchanged:
				r.unchanged = true
			case step.Outcome == sdlc.LocalFailed:
				r.pullErr = errors.New(step.Detail)
			case step.Outcome == "" && runErr != nil:
				r.pullErr = runErr
			case step.Outcome == "":
				r.pullErr = errors.New("it was not tried")
			}
			continue
		}
		item := r.removed.Items[step.Item]
		what := "branch " + item.Branch
		if step.Kind == sdlc.LocalRemove {
			what = fmt.Sprintf("worktree %q", item.Worktree)
		}
		switch {
		case n == flying:
			unknown = append(unknown, what)
		case step.Outcome == sdlc.LocalDone:
			removed = append(removed, what)
			if earlier(step) {
				break
			}
			if step.Kind == sdlc.LocalRemove {
				done[step.Item].Worktree, done[step.Item].Ignored = item.Worktree, item.Ignored
			} else {
				done[step.Item].Commit = item.Commit
			}
		case !step.Settled():
			remaining = append(remaining, what)
			if step.Outcome == sdlc.LocalFailed {
				cause = errors.New(step.Detail)
			}
		}
	}
	r.removed.Items = done
	if len(remaining) == 0 && len(unknown) == 0 {
		return r
	}
	if cause == nil {
		cause = runErr
	}
	if cause == nil {
		cause = errors.New("it was not tried")
	}
	var parts []string
	switch {
	case len(removed) > 0:
		parts = append(parts, "already removed: "+strings.Join(removed, ", "))
	case len(unknown) == 0:
		parts = append(parts, "nothing was removed")
	}
	if len(unknown) > 0 {
		parts = append(parts, fmt.Sprintf("not known whether removed, wholly or in part: %s (look at it in %q)",
			strings.Join(unknown, ", "), p.Checkout))
	}
	if len(remaining) > 0 {
		parts = append(parts, "not removed: "+strings.Join(remaining, ", "))
	}
	r.left = fmt.Errorf("%w; %s. Look at what is left; approving the same digest again takes up only that, "+
		"and the command can be previewed again", cause, strings.Join(parts, "; "))
	return r
}

// ErrUpdateUnknown is that of an update of the checkout that was under way when
// the call ended, so that it may or may not have been done.
var ErrUpdateUnknown = errors.New("it is not known whether the checkout was updated")

// localHost does the steps of the local work in the checkout.
type localHost struct {
	local *repo.Repo
	name  string // The repository as the map has it.
}

var _ sdlc.LocalHost = (*localHost)(nil)

// Do implements sdlc.LocalHost.
func (h *localHost) Do(ctx context.Context, p sdlc.LocalPins, kind sdlc.LocalKind, saved sdlc.LocalItem) (sdlc.LocalResult, error) {
	if kind == sdlc.LocalUpdate {
		return h.update(ctx, p)
	}
	c, item := cleanupOf(p), cleanupItem(saved)
	gone, err := h.gone(ctx, c, kind, item)
	switch {
	case err != nil:
	case gone:
		return sdlc.LocalResult{Outcome: sdlc.LocalGone}, nil
	case kind == sdlc.LocalRemove:
		err = c.RemoveWorktree(ctx, item)
	default:
		err = c.DeleteBranch(ctx, item)
	}
	var unknown *develop.UnknownOutcomeError
	switch {
	case errors.As(err, &unknown), err != nil && ctx.Err() != nil && errors.Is(err, ctx.Err()):
		return sdlc.LocalResult{}, err
	case err != nil:
		return sdlc.LocalResult{Outcome: sdlc.LocalFailed, Detail: err.Error()}, nil
	}
	return sdlc.LocalResult{Outcome: sdlc.LocalDone}, nil
}

func (h *localHost) gone(ctx context.Context, c develop.Cleanup, kind sdlc.LocalKind, item develop.CleanupItem) (bool, error) {
	rctx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	if kind == sdlc.LocalRemove {
		return c.WorktreeGone(rctx, item)
	}
	return c.BranchGone(rctx, item)
}

// Refs implements sdlc.LocalHost.
func (h *localHost) Refs(ctx context.Context, p sdlc.LocalPins) (string, string, string, error) {
	rctx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	on, err := h.on(rctx)
	if err != nil {
		return "", "", "", err
	}
	before, err := h.local.LocalBranch(rctx, p.Branch)
	if err != nil {
		return "", "", "", err
	}
	tip, err := h.local.BranchSHA(rctx, h.name, p.Branch)
	return before, tip, on, err
}

// detached is what LocalPins.On holds for a detached HEAD; no branch has the
// name.
const detached = "HEAD"

// on is the branch the checkout is on, as LocalPins.On holds it.
func (h *localHost) on(ctx context.Context) (string, error) {
	on, err := h.local.CurrentBranch(ctx)
	if err == nil && on == "" {
		on = detached
	}
	return on, err
}

// savedOn is the branch the checkout was on when the update was saved. Without
// p.On, only a checkout on the default branch is taken as not switched.
func savedOn(p sdlc.LocalPins) string {
	if p.On == "" {
		return p.Branch
	}
	return p.On
}

// update fast-forwards a clean checkout that is on the default branch. An error
// means that what became of it is not known, or that the checkout was switched
// since the update was saved, so that nothing more may be done.
func (h *localHost) update(ctx context.Context, p sdlc.LocalPins) (sdlc.LocalResult, error) {
	wctx, cancel := context.WithTimeout(ctx, mergeTimeout)
	defer cancel()
	on, err := h.on(wctx)
	if was := savedOn(p); err == nil && on != was {
		return sdlc.LocalResult{}, fmt.Errorf("the checkout %q was on %q and is now on %q, so it was not pulled and nothing more is done: look at the checkout",
			h.local.Root, was, on)
	}
	if err == nil && on != p.Branch {
		return sdlc.LocalResult{Outcome: sdlc.LocalSkipped}, nil
	}
	if err == nil {
		var clean bool
		if clean, err = h.local.Clean(wctx); err == nil && !clean {
			err = fmt.Errorf("the checkout %q has uncommitted changes or untracked files, so it was left as it is", h.local.Root)
		}
	}
	if err == nil {
		var now string
		if now, err = h.local.LocalBranch(wctx, p.Branch); err == nil && now != p.Before {
			err = fmt.Errorf("branch %q of the checkout %q moved from %q to %q since this try was saved, so it was not pulled",
				p.Branch, h.local.Root, p.Before, now)
		}
	}
	pulled := false
	if err == nil {
		pulled = true
		err = h.local.PullFastForward(wctx, p.Branch)
	}
	unknown := err != nil && ctx.Err() != nil
	if err != nil && pulled && !unknown {
		// A pull that ran out of time, or that moved the branch, may be partial.
		rctx, rcancel := context.WithTimeout(ctx, readTimeout)
		defer rcancel()
		now, rerr := h.local.LocalBranch(rctx, p.Branch)
		unknown = wctx.Err() != nil || rerr != nil || now != p.Before
	}
	switch {
	case unknown:
		return sdlc.LocalResult{}, fmt.Errorf("the update of the checkout %q was cut short, or its outcome is not known: %w", h.local.Root, err)
	case err != nil:
		return sdlc.LocalResult{Outcome: sdlc.LocalFailed, Detail: err.Error()}, nil
	}
	return h.pulled(ctx, p)
}

// pulled is what a pull that succeeded is seen to have done. An error means that
// it cannot be told.
func (h *localHost) pulled(ctx context.Context, p sdlc.LocalPins) (sdlc.LocalResult, error) {
	rctx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	var none sdlc.LocalResult
	on, err := h.local.CurrentBranch(rctx)
	if err == nil && on != p.Branch {
		err = fmt.Errorf("the checkout is now on %q", on)
	}
	var now string
	if err == nil {
		now, err = h.local.LocalBranch(rctx, p.Branch)
	}
	if err == nil && now == p.Before {
		// Up to date or ahead: it must hold what was merged all the same.
		contains := now != "" && now == p.Tip
		if !contains && now != "" && p.Tip != "" {
			contains, err = h.local.IsAncestor(rctx, p.Tip, now)
		}
		if err == nil && contains {
			return sdlc.LocalResult{Outcome: sdlc.LocalUnchanged}, nil
		}
		if err == nil {
			return sdlc.LocalResult{Outcome: sdlc.LocalFailed, Detail: fmt.Sprintf("git pull succeeded, but branch %q did not move and lacks GitHub's %q", p.Branch, p.Tip)}, nil
		}
	}
	if err == nil {
		var forward bool
		forward, _, err = h.forward(rctx, p, now)
		if err == nil && forward {
			return sdlc.LocalResult{Outcome: sdlc.LocalDone}, nil
		}
		if err == nil {
			err = fmt.Errorf("branch %q is at %q, not seen to be a fast-forward from %q to GitHub's %q", p.Branch, now, p.Before, p.Tip)
		}
	}
	return none, fmt.Errorf("git pull succeeded in the checkout %q, but its result cannot be verified: %w", h.local.Root, err)
}

// forward reports whether tip is a move forward from p.Before to p.Tip, or past
// it along GitHub's branch, whose commit it also returns.
func (h *localHost) forward(ctx context.Context, p sdlc.LocalPins, tip string) (bool, string, error) {
	remote, err := h.local.BranchSHA(ctx, h.name, p.Branch)
	if err != nil || tip == "" || tip == p.Before || p.Before == "" || p.Tip == "" {
		return false, remote, err
	}
	forward, err := h.local.IsAncestor(ctx, p.Before, tip)
	if err == nil && forward && tip != p.Tip {
		forward, err = h.local.IsAncestor(ctx, p.Tip, tip)
	}
	if err == nil && forward && tip != remote {
		forward, err = h.local.IsAncestor(ctx, tip, remote)
	}
	return forward, remote, err
}

// Look implements sdlc.LocalHost.
func (h *localHost) Look(ctx context.Context, p sdlc.LocalPins, kind sdlc.LocalKind, saved sdlc.LocalItem) (*sdlc.LocalResult, error) {
	rctx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	done := &sdlc.LocalResult{Outcome: sdlc.LocalDone}
	if kind == sdlc.LocalUpdate {
		ok, err := h.updated(rctx, p)
		if ok {
			return done, nil
		}
		return nil, err
	}
	c, item := cleanupOf(p), cleanupItem(saved)
	gone, err := h.gone(rctx, c, kind, item)
	if gone {
		return done, nil
	}
	if err == nil {
		if kind == sdlc.LocalDelete {
			item = item.WithoutWorktree()
		}
		err = c.Untouched(rctx, item)
	}
	if err != nil {
		what := "branch " + item.Branch
		if kind == sdlc.LocalRemove {
			what = fmt.Sprintf("worktree %q", item.Worktree)
		}
		return nil, fmt.Errorf("the removal of %s was started, and it is neither finished nor untouched: %w; look at it in %q", what, err, p.Checkout)
	}
	return nil, nil
}

// updated reports whether a started update of the checkout is seen to be done:
// the checkout is on the branch, which moved forward from where it was to the
// tip read after the merge, or past it along GitHub's. False with no error means
// that the checkout is still on what it was on, p.On, and the branch where it
// was, so that the update may be tried: on another branch it is then skipped. A
// switched checkout is an error even if the branch did not move, or there is
// none. Without p.On, only a checkout on the branch is taken as not switched.
func (h *localHost) updated(ctx context.Context, p sdlc.LocalPins) (bool, error) {
	tip, err := h.local.LocalBranch(ctx, p.Branch)
	if err != nil {
		return false, err
	}
	on, err := h.on(ctx)
	was := savedOn(p)
	if err == nil && on == was && tip == p.Before {
		return false, nil
	}
	var remote string
	forward := false
	if err == nil && on == was && on == p.Branch {
		forward, remote, err = h.forward(ctx, p, tip)
	}
	if err == nil && forward {
		return true, nil
	}
	why := fmt.Errorf("the update of %q in %q was started; the checkout was on %q and is now on %q, and the branch was at %q and is at %q: "+
		"not as it was, nor seen to be a fast-forward to GitHub's after the merge (%q, now %q). Nothing is overwritten: look at the checkout",
		p.Branch, p.Checkout, was, on, p.Before, tip, p.Tip, remote)
	if err != nil {
		why = fmt.Errorf("%w: %w", why, err)
	}
	return false, why
}
