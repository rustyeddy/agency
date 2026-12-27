package delivery

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strconv"
	"time"

	"github.com/rustyeddy/agency/internal/develop"
	"github.com/rustyeddy/agency/internal/publish"
	"github.com/rustyeddy/agency/internal/repo"
)

// mergeTimeout bounds the writes of merge to GitHub and the pull.
const mergeTimeout = 3 * time.Minute

// Merge is what would be, or was, done to merge an approved run.
type Merge struct {
	Pull    *repo.PullRecord
	Commit  string
	Base    string // The base commit.
	Branch  string // The default branch.
	Method  string
	Passed  int // How many checks passed; zero means none were reported.
	Cleanup develop.Cleanup

	name string // The repository as the map has it, for requests to GitHub.
}

// Digest is the lowercase hex SHA-256 of what would be done, made as that of a
// cleanup is.
func (m Merge) Digest() string {
	fields := []string{"agency/develop/merge/v1", m.Cleanup.Repo, m.Cleanup.RunID, strconv.Itoa(m.Pull.Number),
		m.Commit, m.Branch, m.Base, m.Method, m.Cleanup.Digest()}
	h := sha256.New()
	for _, f := range fields {
		fmt.Fprintf(h, "%d:", len(f))
		io.WriteString(h, f)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// Merged is what ApplyMerge did once the pull request was merged.
type Merged struct {
	Merge
	Updated bool // The checkout was updated. If not, and no error says why, it is on another branch.
}

// MergedAlreadyError is that of a plan for a pull request that is merged.
type MergedAlreadyError struct {
	URL string
}

func (e *MergedAlreadyError) Error() string {
	return fmt.Sprintf("pull request %s is merged already", e.URL)
}

// NoPullError is that of a plan for a branch that has no pull request.
type NoPullError struct {
	Branch string
}

func (e *NoPullError) Error() string {
	return fmt.Sprintf("GitHub has no pull request for branch %s: publish the run first", e.Branch)
}

// OtherHeadError is that of a pull request that is merged with a head that is not
// the reviewed commit. Nothing was pulled or removed.
type OtherHeadError struct {
	URL, Head, Commit string
	Branch            string // The default branch.
	Checkout          string // The checkout's root.
	Err               error  // That of the merge request, or nil.
}

func (e *OtherHeadError) Error() string {
	text := fmt.Sprintf("pull request %s is merged, but GitHub gives %q as its head, not the reviewed commit %s; "+
		"nothing was pulled or removed", e.URL, e.Head, e.Commit)
	if e.Err != nil {
		text += fmt.Sprintf("; the merge request failed: %v", e.Err)
	}
	return text
}

func (e *OtherHeadError) Unwrap() error { return e.Err }

// UnfinishedMergeError is that of a pull request that is merged, after which the
// checkout was not updated, the cleanup was not finished, or both.
type UnfinishedMergeError struct {
	URL      string
	Branch   string // The default branch.
	Checkout string // The checkout's root.
	Pull     error  // Why the checkout was not updated, or nil.
	Cleanup  error  // Why the cleanup was not finished, or nil.
}

func (e *UnfinishedMergeError) Error() string {
	var problems []error
	if e.Pull != nil {
		problems = append(problems, fmt.Errorf("the checkout was not updated: %w", e.Pull))
	}
	if e.Cleanup != nil {
		problems = append(problems, fmt.Errorf("the cleanup was not finished: %w", e.Cleanup))
	}
	return fmt.Sprintf("pull request %s is merged, but %v", e.URL, errors.Join(problems...))
}

func (e *UnfinishedMergeError) Unwrap() error { return errors.Join(e.Pull, e.Cleanup) }

// PlanMerge returns what a merge of the run would do. It only reads.
func (s Service) PlanMerge(ctx context.Context, runID string) (Merge, error) {
	m, _, err := s.planMerge(ctx, runID)
	return m, err
}

// CheckWait is how long WaitMerge waits at most.
const CheckWait = 30 * time.Minute

const (
	// checkEvery is the time between two plans of WaitMerge. A plan is about
	// seven requests to GitHub, which allows 5000 an hour.
	checkEvery = 15 * time.Second
	// noChecksWait is how long no checks at all may mean that GitHub has not made
	// them yet: it does so some seconds after the pull request is opened.
	noChecksWait = time.Minute
)

var errNoChecksYet = errors.New("no checks are reported yet")

// WaitMerge is PlanMerge, but while GitHub is still working on the checks, or on
// whether the pull request can be merged, it waits and plans again. Any other
// error ends the wait. If no checks are reported for a minute, there are none, as
// for PlanMerge. waiting is called with what is waited for, at first
// and when that changes. It only reads.
func (s Service) WaitMerge(ctx context.Context, runID string, waiting func(why error)) (Merge, error) {
	// It cuts short a plan that is still reading when the time is up. It is made
	// for the first plan, so that it does not end before the wait does.
	var bounded context.Context
	cancel := context.CancelFunc(func() {})
	defer func() { cancel() }()
	return waitMerge(ctx, func() (Merge, error) {
		if bounded == nil {
			bounded, cancel = context.WithTimeout(ctx, CheckWait)
		}
		return s.PlanMerge(bounded, runID)
	}, waiting)
}

func waitMerge(ctx context.Context, plan func() (Merge, error), waiting func(why error)) (Merge, error) {
	start, said := time.Now(), ""
	var last error // What was last waited for.
	gaveUp := func() (Merge, error) {
		return Merge{}, fmt.Errorf("gave up after waiting %s, and nothing was changed: %w", CheckWait, last)
	}
	for {
		m, err := plan()
		waited := time.Since(start)
		var unfinished *repo.UnfinishedError
		switch {
		case ctx.Err() != nil:
			return Merge{}, fmt.Errorf("the wait was stopped, and nothing was changed: %w", ctx.Err())
		case waited >= CheckWait && last != nil:
			// The plan ended too late, whatever it found.
			return gaveUp()
		case err == nil && (m.Passed > 0 || waited >= noChecksWait):
			return m, nil
		case err == nil:
			err = errNoChecksYet
		case !errors.As(err, &unfinished):
			return Merge{}, err
		}
		last = err
		if why := err.Error(); why != said {
			waiting(err)
			said = why
		}
		select {
		case <-ctx.Done(): // The next plan fails, and the wait ends.
		case <-time.After(min(checkEvery, CheckWait-time.Since(start))):
		}
		// No plan is started once the time is up.
		if ctx.Err() == nil && time.Since(start) >= CheckWait {
			return gaveUp()
		}
	}
}

// ApplyMerge plans the merge again and, if digest is that of the plan, merges
// the pull request, updates the checkout and removes what the plan holds.
// Everything up to the comparison of the digests is read-only. Once the pull
// request is merged, every error says so; if the checkout or the cleanup failed,
// it returns what was done and an *UnfinishedMergeError.
func (s Service) ApplyMerge(ctx context.Context, runID, digest string) (Merged, error) {
	m, local, err := s.planMerge(ctx, runID)
	if err != nil {
		return Merged{}, err
	}
	// The digest as given, never only the one just made: that is what was reviewed.
	if digest != m.Digest() {
		return Merged{}, ErrNotApproved
	}

	// A context of its own, so that the reads' time cannot cut a write short.
	wctx, wcancel := context.WithTimeout(ctx, mergeTimeout)
	defer wcancel()
	if err := mergeOnGitHub(wctx, local, m); err != nil {
		return Merged{}, err
	}

	done := Merged{Merge: m}
	var pullErr error
	on, err := local.CurrentBranch(wctx)
	switch {
	case err == nil && on != m.Branch:
		// The checkout is not touched.
	default:
		if err == nil {
			err = local.PullFastForward(wctx, m.Branch)
		}
		pullErr = err
		done.Updated = err == nil
	}

	cleanupErr := m.Cleanup.Remove(ctx)
	if pullErr != nil || cleanupErr != nil {
		return done, &UnfinishedMergeError{URL: m.Pull.URL, Branch: m.Branch, Checkout: local.Root,
			Pull: pullErr, Cleanup: cleanupErr}
	}
	return done, nil
}

// planMerge is PlanMerge, which also returns the opened checkout.
func (s Service) planMerge(ctx context.Context, runID string) (Merge, *repo.Repo, error) {
	var none Merge
	dir, j, err := s.ExistingJournal()
	if err != nil {
		return none, nil, err
	}
	run, err := develop.Load(j, runID)
	if err != nil {
		return none, nil, err
	}
	if run.Outcome != develop.OutcomeApproved {
		return none, nil, fmt.Errorf("run %s is not approved (outcome %q): only an approved run can be merged", runID, run.Outcome)
	}
	rctx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	r, local, err := runCheckout(rctx, run)
	if err != nil {
		return none, nil, err
	}
	m, err := readMerge(rctx, local, dir, r.GitHub, run)
	if err != nil {
		return none, nil, err
	}
	return m, local, nil
}

// readMerge checks that the run can be merged, and returns what that would do.
// It only reads.
func readMerge(ctx context.Context, local *repo.Repo, dir, name string, run develop.Report) (Merge, error) {
	m := Merge{name: name, Commit: run.Commit, Base: run.Plan.Base}
	branch := run.Worktree.Branch
	// The name and the commit go into requests.
	if !repo.ValidBranch(branch) {
		return m, fmt.Errorf("invalid branch name %q", branch)
	}
	if !fullCommit.MatchString(m.Commit) {
		return m, fmt.Errorf("the run's commit %q is not a full SHA", m.Commit)
	}

	// Before the base: a merge moves it, and that would be the wrong thing to say.
	found, err := local.ReadPull(ctx, name, branch)
	if err != nil {
		return m, err
	}
	if found != nil {
		if m.Pull, err = local.ReadPullRecord(ctx, name, found.Number, found.URL); err != nil {
			return m, err
		}
		if m.Pull.Merged != nil && *m.Pull.Merged {
			return m, &MergedAlreadyError{URL: m.Pull.URL}
		}
	}
	if m.Branch, err = baseStill(ctx, local, name, m.Base); err != nil {
		return m, err
	}
	if m.Pull == nil {
		return m, &NoPullError{Branch: branch}
	}
	proposal := publish.Proposal{Repo: name, Issue: run.Plan.Issue, BaseBranch: m.Branch, Branch: branch, Commit: m.Commit}
	if err := usable(&m.Pull.PullRequest, proposal); err != nil {
		return m, err
	}
	switch {
	case m.Pull.Mergeable == nil:
		return m, &repo.UnfinishedError{Err: fmt.Errorf("GitHub is still working out whether pull request %s can be merged: try again shortly", m.Pull.URL)}
	case !*m.Pull.Mergeable:
		return m, fmt.Errorf("GitHub says that pull request %s is not mergeable", m.Pull.URL)
	}
	if m.Passed, err = local.PassedChecks(ctx, name, m.Commit); err != nil {
		return m, err
	}

	var allowed struct {
		Merge  bool `json:"allow_merge_commit"`
		Squash bool `json:"allow_squash_merge"`
	}
	if err := local.ReadGitHub(ctx, "repos/"+name, &allowed); err != nil {
		return m, err
	}
	switch {
	case allowed.Merge:
		m.Method = "merge"
	case allowed.Squash:
		m.Method = "squash"
	default:
		return m, fmt.Errorf("%s allows neither a merge commit nor a squash: merge pull request %s by hand", name, m.Pull.URL)
	}

	m.Cleanup, err = cleanupFor(ctx, local.Root, dir, run, m.Branch, m.Commit, m.Pull.Number)
	return m, err
}

// mergeOnGitHub marks the pull request ready, if it is a draft, and merges it.
// It succeeds only if GitHub then says that it is merged, with the reviewed
// commit as its head.
func mergeOnGitHub(ctx context.Context, local *repo.Repo, m Merge) error {
	url := m.Pull.URL
	if m.Pull.Draft {
		if err := local.MarkReady(ctx, m.name, m.Pull.Number); err != nil {
			return fmt.Errorf("mark pull request %s ready: %w; it is not merged, and may now be marked ready", url, err)
		}
	}
	// One attempt. A failed answer can follow a successful merge: look.
	mergeErr := local.MergePull(ctx, m.name, m.Pull.Number, m.Method, m.Commit)
	// Not cut short with the merge, so that it is still said what happened.
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), readTimeout)
	defer cancel()
	now, err := local.ReadPullRecord(rctx, m.name, m.Pull.Number, url)
	switch {
	case err != nil:
		return fmt.Errorf("it is not known whether pull request %s was merged: %w; look at it on GitHub before anything else",
			url, errors.Join(mergeErr, err))
	case now.Merged == nil || !*now.Merged:
		err = fmt.Errorf("pull request %s is not merged, and may now be marked ready", url)
		if mergeErr != nil {
			err = fmt.Errorf("%w: %w", err, mergeErr)
		}
		return err
	case now.Head.SHA != m.Commit:
		// Someone else had a part in it: the cleanup could remove work that was
		// not merged.
		return &OtherHeadError{URL: url, Head: now.Head.SHA, Commit: m.Commit, Branch: m.Branch,
			Checkout: local.Root, Err: mergeErr}
	}
	return nil
}
