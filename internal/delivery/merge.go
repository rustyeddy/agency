package delivery

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rustyeddy/agency/engine/durable"
	"github.com/rustyeddy/agency/internal/develop"
	"github.com/rustyeddy/agency/internal/journal"
	"github.com/rustyeddy/agency/internal/publish"
	"github.com/rustyeddy/agency/internal/repo"
	"github.com/rustyeddy/agency/workflows/sdlc"
)

// mergeTimeout bounds the writes of merge to GitHub and the pull.
const mergeTimeout = 3 * time.Minute

// mergeStore is where merges are kept, below the journal.
const mergeStore = "sdlc-merge"

// Merge is what would be, or was, done to merge an approved run.
type Merge struct {
	Pull    *repo.PullRecord
	Commit  string
	Base    string // The base commit.
	Branch  string // The default branch.
	Method  string
	Passed  int // How many checks passed; zero means none were reported.
	Cleanup develop.Cleanup
	// Unowned says why the merge removes nothing: a worktree of the run has no
	// ownership marker. Cleanup then has no items.
	Unowned *develop.UnownedError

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
	Updated bool // The checkout was updated.
	// Unchanged says that the pull ran and had nothing to move. If neither is
	// set, and no error says why, the checkout is on another branch.
	Unchanged bool
	// Kept says that the approval held no removals, so nothing was removed.
	Kept bool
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
		what := "the checkout was not updated"
		if errors.Is(e.Pull, ErrUpdateUnknown) {
			what = "the checkout may not have been updated"
		}
		problems = append(problems, fmt.Errorf("%s: %w", what, e.Pull))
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
// the pull request, updates the checkout and removes what the plan holds, each as
// a saved step that a later call with the same digest takes up.
// Everything up to the comparison of the digests is read-only. Once the pull
// request is merged, every error says so; if the checkout or the cleanup failed,
// it returns what was done and an *UnfinishedMergeError.
//
// The merge on GitHub is durable: a saved merge that has not come to an end, or
// that was merged, is taken up without planning again, and only by its digest.
func (s Service) ApplyMerge(ctx context.Context, runID, digest string) (Merged, error) {
	// Not the revisions: a verified merge is reported even if they cannot be read.
	l, err := s.loadApproved(runID)
	if err != nil {
		return Merged{}, err
	}
	saved, found, err := sdlc.PeekMerge(filepath.Join(l.dir, mergeStore), mergeName(l.run))
	if err != nil {
		return Merged{}, fmt.Errorf("read the saved merge of run %s: %w", runID, err)
	}
	if found && saved.Active && saved.Pins.Digest != digest {
		return Merged{}, fmt.Errorf("what would be merged is not what was approved: an earlier merge of pull request %s is not finished, "+
			"and only the digest it was approved by takes it up", saved.Pins.URL)
	}
	resume := found && saved.Pins.Digest == digest &&
		(saved.Active || saved.State == sdlc.MergeMerged || saved.State == sdlc.MergeDiverged)
	var (
		m     Merge
		local *repo.Repo
		name  string
	)
	if resume {
		if saved.Pins.RunID != runID || !strings.EqualFold(saved.Pins.Repo, l.run.Plan.Repo) {
			return Merged{}, fmt.Errorf("the saved merge is not of run %s", runID)
		}
		if saved.State == sdlc.MergeMerged && saved.Evidence != nil && saved.Evidence.Head == saved.Pins.Commit {
			return s.finishSaved(ctx, l, saved.Pins)
		}
		rctx, cancel := context.WithTimeout(ctx, readTimeout)
		defer cancel()
		r, opened, err := runCheckout(rctx, l.run)
		if err != nil {
			return Merged{}, err
		}
		local, name = opened, r.GitHub
	} else {
		if m, local, err = s.planMerge(ctx, runID); err != nil {
			return Merged{}, err
		}
		// The digest as given, never only the one just made: that is what was
		// reviewed.
		if digest != m.Digest() {
			return Merged{}, ErrNotApproved
		}
		name = m.name
	}

	// No revision of the issue is made or published while this runs.
	release, err := lockRevised(ctx, l.run)
	if err != nil {
		return Merged{}, err
	}
	release = sync.OnceFunc(release)
	defer release()

	// A context of its own, so that the reads' time cannot cut a write short.
	wctx, wcancel := context.WithTimeout(ctx, mergeTimeout)
	defer wcancel()
	var saveDigest string // Of the saved merge to take up, if resume.
	if resume {
		saveDigest = digest
	}
	status, err := s.mergeOnGitHub(wctx, l, &mergeHost{service: s, local: local, name: name, runID: runID}, m, saveDigest)
	if err != nil {
		return Merged{}, err
	}
	pins := status.Pins
	switch {
	case status.State == sdlc.MergeDiverged && status.Divergence != nil:
		return Merged{}, diverged(local, pins, status)
	case status.State == sdlc.MergeApproved:
		return Merged{}, fmt.Errorf("pull request %s is not merged, though it may now be marked ready: %s", pins.URL, status.Refused)
	case status.State != sdlc.MergeMerged || status.Evidence == nil || status.Evidence.Head != pins.Commit || pins.Digest != digest:
		return Merged{}, fmt.Errorf("the merge of pull request %s is not verified (it is %s)", pins.URL, status.State)
	}

	if resume {
		release() // finishSaved takes it again, and looks at everything anew.
		return s.finishSaved(ctx, l, pins)
	}
	return s.finishMerge(ctx, l, local, name, m, digest)
}

// finishSaved does what is left to do locally of a saved merge that is verified.
// Whatever keeps it from that, the error is an *UnfinishedMergeError.
func (s Service) finishSaved(ctx context.Context, l loadedRun, pins sdlc.MergePins) (Merged, error) {
	m := Merge{Commit: pins.Commit, Base: pins.Base, Branch: pins.BaseBranch, Method: pins.Method,
		Pull:    &repo.PullRecord{PullRequest: repo.PullRequest{Number: pins.Pull, URL: pins.URL}},
		Cleanup: develop.Cleanup{Repo: pins.Repo, RunID: l.run.RunID}}
	left := func(checkout string, why error) (Merged, error) {
		return Merged{Merge: m}, &UnfinishedMergeError{URL: pins.URL, Branch: pins.BaseBranch, Checkout: checkout,
			Pull: errors.New("the local work is left as it is"), Cleanup: why}
	}
	rctx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	r, local, err := runCheckout(rctx, l.run)
	if err != nil {
		return left(r.Checkout, err)
	}
	release, err := lockRevised(ctx, l.run)
	if err != nil {
		return left(local.Root, err)
	}
	defer release()
	if err := verifyMerged(ctx, local, r.GitHub, pins.Pull, pins.URL, pins.Commit, pins.BaseBranch); err != nil {
		return left(local.Root, err)
	}
	saved, found, err := peekLocal(l, pins.Digest, true)
	if err != nil {
		return left(local.Root, err)
	}
	if found {
		if err := boundTo(saved.Pins, pins); err != nil {
			return left(local.Root, err)
		}
		if err := admitLocal(local, l, saved.Pins); err != nil {
			return left(local.Root, err)
		}
		return s.mergeTail(ctx, l, local, r.GitHub, m, saved.Pins, saved)
	}
	cleanup, err := s.approvedTail(ctx, local, l.run.RunID, pins)
	if err != nil {
		return left(local.Root, err)
	}
	m.Cleanup = cleanup
	return s.finishMerge(ctx, l, local, r.GitHub, m, pins.Digest)
}

// finishMerge saves the local work of the merge m that digest approved, then
// updates the checkout and removes what m holds.
func (s Service) finishMerge(ctx context.Context, l loadedRun, local *repo.Repo, name string, m Merge, digest string) (Merged, error) {
	rctx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	pins := localPins(m.Cleanup, digest, m.Pull.URL, m.Branch)
	pins.Update = true
	var err error
	pins.Before, pins.Tip, pins.On, err = (&localHost{local: local, name: name}).Refs(rctx, pins)
	if err != nil {
		return Merged{Merge: m}, &UnfinishedMergeError{URL: m.Pull.URL, Branch: m.Branch, Checkout: local.Root,
			Pull: err, Cleanup: errors.New("nothing was removed")}
	}
	return s.mergeTail(ctx, l, local, name, m, pins, sdlc.LocalStatus{})
}

// mergeTail does what is left of the local work pins, which was as before.
func (s Service) mergeTail(ctx context.Context, l loadedRun, local *repo.Repo, name string, m Merge,
	pins sdlc.LocalPins, before sdlc.LocalStatus) (Merged, error) {
	after, runErr := s.runLocal(ctx, l, local, name, pins)
	report := reportLocal(pins, before, after, runErr)
	m.Cleanup = report.removed
	// Every session is an item, so a saved plan without any is one that was
	// approved to remove nothing.
	done := Merged{Merge: m, Updated: report.updated, Unchanged: report.unchanged, Kept: len(pins.Items) == 0}
	if report.pullErr != nil || report.left != nil {
		return done, &UnfinishedMergeError{URL: m.Pull.URL, Branch: m.Branch, Checkout: local.Root,
			Pull: report.pullErr, Cleanup: report.left}
	}
	return done, nil
}

// mergeOnGitHub runs the durable merge: the saved one of the digest saved, or,
// if that is empty, that of the approved plan m.
func (s Service) mergeOnGitHub(ctx context.Context, l loadedRun, host *mergeHost, m Merge, saved string) (sdlc.MergeStatus, error) {
	var none sdlc.MergeStatus
	_, dir, err := s.openJournal(l.dir)
	if err != nil {
		return none, err
	}
	store, err := durable.OpenStore(filepath.Join(dir, mergeStore))
	if err != nil {
		return none, err
	}
	w, err := sdlc.OpenMerge(sdlc.MergeConfig{Store: store, Instance: mergeName(l.run), Host: host})
	if err != nil {
		return none, err
	}
	defer w.Close()
	if saved != "" {
		return w.Run(ctx, saved)
	}
	return w.Request(ctx, sdlc.MergePins{Digest: m.Digest(), RunID: l.run.RunID, Repo: l.run.Plan.Repo,
		Pull: m.Pull.Number, URL: m.Pull.URL, Commit: m.Commit, BaseBranch: m.Branch, Base: m.Base,
		Method: m.Method, Cleanup: m.Cleanup.Digest()}, m.Pull.Draft)
}

// diverged is the error of a pull request that was merged, but not as approved.
func diverged(local *repo.Repo, pins sdlc.MergePins, status sdlc.MergeStatus) error {
	d := status.Divergence
	var requestErr error
	if d.RequestError != "" {
		requestErr = errors.New(d.RequestError)
	}
	if d.Head != pins.Commit {
		return &OtherHeadError{URL: pins.URL, Head: d.Head, Commit: pins.Commit, Branch: pins.BaseBranch,
			Checkout: local.Root, Err: requestErr}
	}
	return fmt.Errorf("pull request %s is merged, but into %q, not %q; nothing was pulled or removed", pins.URL, d.Base, pins.BaseBranch)
}

// approvedTail makes again, for a saved merge that is verified, what is to be
// removed. It fails unless that is what was approved, or nothing is left.
func (s Service) approvedTail(ctx context.Context, local *repo.Repo, runID string, pins sdlc.MergePins) (develop.Cleanup, error) {
	var none develop.Cleanup
	l, err := s.loadMerge(runID)
	if err != nil {
		return none, err
	}
	if n := len(l.attempts); n > 0 {
		if last := l.attempts[n-1]; last.State != sdlc.RevisionPublished && last.State != sdlc.RevisionRejected {
			return none, fmt.Errorf("revision %d of run %s is %s", last.Request.Number, runID, last.State)
		}
	}
	// An approval to remove nothing stays one, whatever is there now.
	kept, err := noCleanup(local.Root, l.run.Plan.Repo, l.run.RunID, pins.BaseBranch, pins.Commit, pins.Pull)
	if err != nil {
		return none, err
	}
	if kept.Digest() == pins.Cleanup {
		return kept, nil
	}
	rctx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	plan, err := cleanupFor(rctx, local.Root, l.dir, l.run, pins.BaseBranch, pins.Commit, pins.Pull)
	if err != nil {
		return none, err
	}
	if plan.Digest() != pins.Cleanup && !plan.Empty() {
		return none, errors.New("what there is to remove is not what was approved: preview the cleanup again")
	}
	return plan, nil
}

// mergeHost does the GitHub work of the durable merge of a run.
type mergeHost struct {
	service Service
	local   *repo.Repo
	name    string // The repository as the map has it.
	runID   string
}

var _ sdlc.MergeHost = (*mergeHost)(nil)

// Check implements sdlc.MergeHost: it plans the merge of the pinned pull request
// again, which must come to what was approved.
func (h *mergeHost) Check(ctx context.Context, p sdlc.MergePins) (sdlc.MergePull, error) {
	var none sdlc.MergePull
	l, err := h.service.loadMerge(h.runID)
	if err != nil {
		return none, err
	}
	rctx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	m, err := readMerge(rctx, h.local, h.name, l, p.Pull)
	if err != nil {
		return none, err
	}
	if m.Digest() != p.Digest {
		return none, ErrNotApproved
	}
	return mergePull(m.Pull), nil
}

func mergePull(pr *repo.PullRecord) sdlc.MergePull {
	return sdlc.MergePull{Number: pr.Number, Merged: pr.Merged != nil && *pr.Merged, Draft: pr.Draft,
		Head: pr.Head.SHA, Base: pr.Base.Ref}
}

// Read implements sdlc.MergeHost.
func (h *mergeHost) Read(ctx context.Context, p sdlc.MergePins) (sdlc.MergePull, error) {
	pr, err := h.local.ReadPullRecord(ctx, h.name, p.Pull, p.URL)
	if err != nil {
		return sdlc.MergePull{}, err
	}
	return mergePull(pr), nil
}

// MarkReady implements sdlc.MergeHost.
func (h *mergeHost) MarkReady(ctx context.Context, p sdlc.MergePins) error {
	return h.local.MarkReady(ctx, h.name, p.Pull)
}

// Merge implements sdlc.MergeHost.
func (h *mergeHost) Merge(ctx context.Context, p sdlc.MergePins) error {
	return h.local.MergePull(ctx, h.name, p.Pull, p.Method, p.Commit)
}

// mergeName is the ID, in mergeStore, of the merge of the run.
func mergeName(run develop.Report) string {
	return "merge-" + hashed(strings.ToLower(run.Plan.Repo), run.RunID)
}

// loadMerge reads the journal, the run and its revisions. It writes nothing.
func (s Service) loadMerge(runID string) (loadedRun, error) {
	l, err := s.loadApproved(runID)
	if err != nil {
		return loadedRun{}, err
	}
	if l.attempts, err = revisions(l.dir, l.journal, l.run); err != nil {
		return loadedRun{}, err
	}
	return l, nil
}

// loadApproved is loadMerge without the revisions.
func (s Service) loadApproved(runID string) (loadedRun, error) {
	var none loadedRun
	dir, j, err := s.ExistingJournal()
	if err != nil {
		return none, err
	}
	run, err := develop.Load(j, runID)
	if err != nil {
		return none, err
	}
	if run.Outcome != develop.OutcomeApproved {
		return none, fmt.Errorf("run %s is not approved (outcome %q): only an approved run can be merged", runID, run.Outcome)
	}
	return loadedRun{dir: dir, journal: j, run: run}, nil
}

// planMerge is PlanMerge, which also returns the opened checkout.
func (s Service) planMerge(ctx context.Context, runID string) (Merge, *repo.Repo, error) {
	var none Merge
	l, err := s.loadMerge(runID)
	if err != nil {
		return none, nil, err
	}
	rctx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	r, local, err := runCheckout(rctx, l.run)
	if err != nil {
		return none, nil, err
	}
	m, err := readMerge(rctx, local, r.GitHub, l, 0)
	if err != nil {
		return none, nil, err
	}
	return m, local, nil
}

// mergeCandidate is the commit to merge, and where it comes from.
type mergeCandidate struct {
	commit string
	// published is the recorded publication, or nil for a run without one.
	published *publicationRecord
	// revision is the report of the published revision that made commit, or nil
	// if it is the run's own.
	revision *develop.Report
}

// candidateOf selects the commit of the run to merge: that of its last published
// revision, or else its own. It only reads.
func candidateOf(l loadedRun) (mergeCandidate, error) {
	run := l.run
	c := mergeCandidate{commit: run.Commit}
	_, err := l.journal.Latest(publicationKind, run.RunID)
	if errors.Is(err, journal.ErrNotFound) && len(l.attempts) == 0 {
		return c, nil
	}
	p, err := publicationOf(l.journal, run.RunID, run.Plan.Repo, run.Worktree.Branch)
	if err != nil {
		return c, err
	}
	if p.Commit != run.Commit {
		return c, fmt.Errorf("the journal records run %s as published at %s, not at its commit %s", run.RunID, p.Commit, run.Commit)
	}
	c.published = &p

	last := 0 // The number of the last published revision.
	for i, a := range l.attempts {
		switch {
		case unfinished(a):
			return c, fmt.Errorf("revision %d of run %s did not finish: approve its digest again to take it up, or give it up with "+
				"`agency develop abandon %s`", i+1, run.RunID, run.RunID)
		case a.State == sdlc.RevisionReady || a.State == sdlc.RevisionPublishing:
			return c, &PendingRevisionError{RunID: run.RunID, Number: i + 1}
		case a.State != sdlc.RevisionPublished:
			continue // Rejected: the cleanup refuses whatever it left behind.
		}
		if a.Result == nil || a.Request.PR.Number != p.Pull || a.Request.Parent != c.commit {
			return c, fmt.Errorf("revision %d of run %s does not follow from the recorded publication", i+1, run.RunID)
		}
		c.commit, last = a.Result.Candidate, i+1
	}
	if last == 0 {
		return c, nil
	}
	report, found, err := develop.LoadRevision(l.journal, revisionName(run, last))
	if err != nil {
		return c, err
	}
	if !found || report.Commit != c.commit {
		return c, fmt.Errorf("revision %d of run %s: the journal does not record commit %s as approved", last, run.RunID, c.commit)
	}
	c.revision = &report
	return c, nil
}

// readMerge checks that the run can be merged, and returns what that would do.
// pinned is the number of the pull request that was approved, or 0 to select it.
// It only reads.
func readMerge(ctx context.Context, local *repo.Repo, name string, l loadedRun, pinned int) (Merge, error) {
	run := l.run
	m := Merge{name: name, Base: run.Plan.Base}
	branch := run.Worktree.Branch
	// The name and the commit go into requests.
	if !repo.ValidBranch(branch) {
		return m, fmt.Errorf("invalid branch name %q", branch)
	}
	c, err := candidateOf(l)
	if err != nil {
		return m, err
	}
	m.Commit = c.commit
	if !fullCommit.MatchString(m.Commit) {
		return m, fmt.Errorf("the run's commit %q is not a full SHA", m.Commit)
	}

	// Before the base: a merge moves it, and that would be the wrong thing to say.
	number := pinned
	if c.published != nil {
		if number != 0 && number != c.published.Pull {
			return m, fmt.Errorf("the journal records run %s as published as pull request #%d, not #%d", run.RunID, c.published.Pull, number)
		}
		number = c.published.Pull
	}
	url := fmt.Sprintf("https://github.com/%s/pull/%d", name, number)
	if number == 0 {
		found, err := local.ReadPull(ctx, name, branch)
		if err != nil {
			return m, err
		}
		if found != nil {
			number, url = found.Number, found.URL
		}
	}
	if number != 0 {
		if m.Pull, err = local.ReadPullRecord(ctx, name, number, url); err != nil {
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
	if c.published != nil {
		ref, err := local.BranchSHA(ctx, name, branch)
		if err != nil {
			return m, err
		}
		if ref != m.Commit {
			return m, fmt.Errorf("pull request %s cannot be merged: GitHub has its branch at %q, not at %s", m.Pull.URL, ref, m.Commit)
		}
	}
	if c.revision != nil {
		required, _, err := local.ChecksAt(ctx, run.Plan.Base, m.Branch)
		if err != nil {
			return m, err
		}
		if err := publish.Evidence(*c.revision, required); err != nil {
			return m, fmt.Errorf("commit %s of run %s cannot be merged: %w", m.Commit, run.RunID, err)
		}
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

	m.Cleanup, err = cleanupFor(ctx, local.Root, l.dir, run, m.Branch, m.Commit, m.Pull.Number)
	if errors.As(err, &m.Unowned) {
		m.Cleanup, err = noCleanup(local.Root, run.Plan.Repo, run.RunID, m.Branch, m.Commit, m.Pull.Number)
	}
	return m, err
}
