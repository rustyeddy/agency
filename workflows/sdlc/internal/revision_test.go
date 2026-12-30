package internal

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/rustyeddy/agency/engine/durable"
	"github.com/rustyeddy/agency/github"
	"github.com/rustyeddy/agency/internal/publish"
	"github.com/rustyeddy/agency/internal/reviewverdict"
)

var (
	parent    = strings.Repeat("1", 40)
	candidate = strings.Repeat("2", 40)
	other     = strings.Repeat("3", 40)
)

func revisionTestRequest() RevisionRequest {
	return RevisionRequest{Number: 1, RunID: "run", PR: github.PullRequestID{Repo: "owner/docs", Number: 7}, Digest: "d",
		PlanDigest: "p", Approver: "someone", ApprovedAt: time.Unix(1, 0).UTC(),
		Parent: parent, Branch: "agency/x", Worktree: "/w",
		Comments: []github.Comment{{Kind: github.PRComment, ID: 1, Body: "b"}}, Required: [][]string{{"true"}}}
}

func approved() RevisionResult {
	return RevisionResult{Outcome: RevisionOutcomeApproved, Candidate: candidate, Line: []RevisionLink{{SHA: candidate, Parent: parent}},
		Checks:  []RevisionCheck{{Argv: []string{"true"}, Commit: candidate, Passed: true}},
		Verdict: &reviewverdict.Verdict{Verdict: reviewverdict.Approve, Commit: candidate}}
}

// publication is the approval of publishing approved(), changed by change.
func publication(change func(u *publish.Update)) Publication {
	u := publish.Update{Repo: "owner/docs", RunID: "run", Revision: 1, Request: "d", Pull: 7, Branch: "agency/x",
		Old: parent, New: candidate}
	if change != nil {
		change(&u)
	}
	return Publication{Digest: u.Digest(), Update: u}
}

// revisionTestHost is a fake. head is where the remote is.
type revisionTestHost struct {
	result          RevisionResult
	err             error
	head            RemoteHead
	after           *RemoteHead // If set, where a push that fails leaves the remote.
	revises, pushes int
}

func revisionTestNewHost() *revisionTestHost {
	return &revisionTestHost{result: approved(), head: RemoteHead{Branch: parent, PullRequest: parent}}
}

func (h *revisionTestHost) Revise(context.Context, RevisionRequest) (RevisionResult, error) {
	h.revises++
	return h.result, h.err
}

func (h *revisionTestHost) Recorded(context.Context, RevisionRequest) (RevisionResult, bool, error) {
	return RevisionResult{}, false, nil
}

func (h *revisionTestHost) Head(context.Context, RevisionRequest) (RemoteHead, error) {
	return h.head, nil
}

func (h *revisionTestHost) Push(_ context.Context, _ RevisionRequest, p Publication) error {
	h.pushes++
	if h.after != nil {
		h.head = *h.after
		return errors.New("the connection was lost")
	}
	h.head = RemoteHead{Branch: p.Update.New, PullRequest: p.Update.New}
	return nil
}

func revisionTestOpen(t *testing.T, store *durable.Store, h RevisionHost) *Revision {
	t.Helper()
	w, err := OpenRevision(RevisionConfig{Store: store, Instance: "r-1", Request: revisionTestRequest(), Host: h})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { w.Close() })
	return w
}

func revisionTestNewStore(t *testing.T) (*durable.Store, string) {
	t.Helper()
	dir := t.TempDir()
	store, err := durable.OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	return store, dir
}

// revisionTestReady is a revision that was run and may be published.
func revisionTestReady(t *testing.T, store *durable.Store, h RevisionHost) *Revision {
	t.Helper()
	w := revisionTestOpen(t, store, h)
	if err := w.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	if s := w.Status(); s.State != RevisionReady {
		t.Fatalf("%+v", s)
	}
	return w
}

func TestOnlyTheExactCandidateIsReady(t *testing.T) {
	for name, change := range map[string]func(h *revisionTestHost){
		"verdict of another commit": func(h *revisionTestHost) { h.result.Verdict.Commit = other },
		"verdict of the parent":     func(h *revisionTestHost) { h.result.Verdict.Commit = parent },
		"check of another commit":   func(h *revisionTestHost) { h.result.Checks[0].Commit = parent },
		"failed check":              func(h *revisionTestHost) { h.result.Checks[0].Passed = false },
		"no checks":                 func(h *revisionTestHost) { h.result.Checks = nil },
		"no verdict":                func(h *revisionTestHost) { h.result.Verdict = nil },
		"no new commit":             func(h *revisionTestHost) { h.result.Candidate = parent },
		"not approved":              func(h *revisionTestHost) { h.result.Outcome = "blocked" },
		"no descent":                func(h *revisionTestHost) { h.result.Line = nil },
		"unrelated commit":          func(h *revisionTestHost) { h.result.Line[0].Parent = other },
		"the pull request moved":    func(h *revisionTestHost) { h.head = RemoteHead{Branch: other, PullRequest: parent} },
	} {
		t.Run(name, func(t *testing.T) {
			store, _ := revisionTestNewStore(t)
			h := revisionTestNewHost()
			change(h)
			w := revisionTestOpen(t, store, h)
			if err := w.Run(t.Context()); err != nil {
				t.Fatal(err)
			}
			if s := w.Status(); s.State != RevisionRejected || s.Failure == "" {
				t.Fatalf("%+v", s)
			}
			err := w.Publish(t.Context(), publication(nil))
			if err == nil || h.pushes != 0 {
				t.Errorf("published: %v, %d pushes", err, h.pushes)
			}
		})
	}
}

func TestPublishNeedsItsOwnApproval(t *testing.T) {
	store, dir := revisionTestNewStore(t)
	h := revisionTestNewHost()
	w := revisionTestReady(t, store, h)
	if h.pushes != 0 {
		t.Fatalf("%d pushes", h.pushes)
	}
	for name, p := range map[string]Publication{
		"no digest":                  {Update: publication(nil).Update},
		"the revision's approval":    {Digest: revisionTestRequest().Digest, Update: publication(nil).Update},
		"another commit":             publication(func(u *publish.Update) { u.New = other }),
		"an earlier publication":     publication(func(u *publish.Update) { u.Revision, u.Request = 0, "earlier" }),
		"another pull request":       publication(func(u *publish.Update) { u.Pull = 8 }),
		"a digest of something else": {Digest: publication(func(u *publish.Update) { u.URL = "x" }).Digest, Update: publication(nil).Update},
	} {
		if err := w.Publish(t.Context(), p); err == nil || h.pushes != 0 || w.Status().State != RevisionReady {
			t.Fatalf("%s: %v, %d pushes", name, err, h.pushes)
		}
	}
	if err := w.Publish(t.Context(), publication(nil)); err != nil {
		t.Fatal(err)
	}
	if s := w.Status(); s.State != RevisionPublished || !s.Pushed || h.pushes != 1 {
		t.Fatalf("%+v, %d pushes", s, h.pushes)
	}
	saved, found, err := PeekRevision(dir, "r-1")
	if err != nil || !found || saved.State != RevisionPublished || saved.Request.Parent != parent || saved.Result.Candidate != candidate {
		t.Errorf("%v %v %+v", err, found, saved)
	}
}

// pendingPublish leaves a publish saved and not started.
func pendingPublish(t *testing.T, store *durable.Store, h *revisionTestHost) *Revision {
	t.Helper()
	w := revisionTestReady(t, store, h)
	if err := w.submit(t.Context(), "publish:1", revisionEventPublish, publication(nil)); err != nil {
		t.Fatal(err)
	}
	// Only the event is handled: the action is scheduled and not started.
	if _, err := w.runner.Step(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return revisionTestOpen(t, store, h)
}

func TestAPendingPublishNeedsItsApproval(t *testing.T) {
	store, _ := revisionTestNewStore(t)
	h := revisionTestNewHost()
	w := pendingPublish(t, store, h)
	for name, p := range map[string]Publication{
		"no digest":      {Update: publication(nil).Update},
		"another commit": publication(func(u *publish.Update) { u.New = other }),
		"another digest": publication(func(u *publish.Update) { u.URL = "x" }),
	} {
		if err := w.Publish(t.Context(), p); err == nil || h.pushes != 0 {
			t.Fatalf("%s: %v, %d pushes", name, err, h.pushes)
		}
	}
	if err := w.Run(t.Context()); err == nil || h.pushes != 0 {
		t.Fatalf("run published: %v, %d pushes", err, h.pushes)
	}
	if err := w.Publish(t.Context(), publication(nil)); err != nil {
		t.Fatal(err)
	}
	if s := w.Status(); s.State != RevisionPublished || h.pushes != 1 {
		t.Errorf("%+v, %d pushes", s, h.pushes)
	}
}

func TestPublishDoesNotRunAPendingRevision(t *testing.T) {
	store, _ := revisionTestNewStore(t)
	h := revisionTestNewHost()
	w := revisionTestOpen(t, store, h)
	if err := w.submit(t.Context(), "begin", eventBegin, struct{}{}); err != nil {
		t.Fatal(err)
	}
	if err := w.Publish(t.Context(), publication(nil)); err == nil || h.revises != 0 || h.pushes != 0 {
		t.Errorf("%v, %d revisions, %d pushes", err, h.revises, h.pushes)
	}
}

func TestUncertainReadbackPauses(t *testing.T) {
	for name, after := range map[string]RemoteHead{
		"a third commit":    {Branch: other, PullRequest: other},
		"inconsistent":      {Branch: parent, PullRequest: other},
		"only the branch":   {Branch: candidate, PullRequest: parent},
		"only the pull one": {Branch: parent, PullRequest: candidate},
	} {
		t.Run(name, func(t *testing.T) {
			store, _ := revisionTestNewStore(t)
			h := revisionTestNewHost()
			h.after = &after
			w := revisionTestReady(t, store, h)
			if err := w.Publish(t.Context(), publication(nil)); err == nil {
				t.Fatal("no error")
			}
			if s := w.Status(); s.State != RevisionPublishing || !s.Started || h.pushes != 1 {
				t.Errorf("%+v, %d pushes", s, h.pushes)
			}
		})
	}
}

func TestARefusedPushNeedsApprovalAgain(t *testing.T) {
	store, _ := revisionTestNewStore(t)
	h := revisionTestNewHost()
	h.after = &RemoteHead{Branch: parent, PullRequest: parent}
	w := revisionTestReady(t, store, h)
	if err := w.Publish(t.Context(), publication(nil)); err != nil {
		t.Fatal(err)
	}
	if s := w.Status(); s.State != RevisionReady || s.Failure == "" || h.pushes != 1 {
		t.Errorf("%+v, %d pushes", s, h.pushes)
	}
}

func TestReopenBeforeAPendingStepRunsIt(t *testing.T) {
	store, dir := revisionTestNewStore(t)
	h := revisionTestNewHost()
	w := revisionTestOpen(t, store, h)
	if err := w.submit(t.Context(), "begin", eventBegin, struct{}{}); err != nil {
		t.Fatal(err)
	}
	// Only the event is handled: the action is scheduled and not started.
	if _, err := w.runner.Step(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	saved, found, err := PeekRevision(dir, "r-1")
	if err != nil || !found || !saved.Unfinished || saved.Started || h.revises != 0 {
		t.Fatalf("%v %v %+v", err, found, saved)
	}
	w = revisionTestOpen(t, store, h)
	if err := w.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	if s := w.Status(); s.State != RevisionReady || h.revises != 1 {
		t.Errorf("%+v, %d revisions", s, h.revises)
	}
}

func TestAnAmbiguousStartedActionPauses(t *testing.T) {
	store, _ := revisionTestNewStore(t)
	h := revisionTestNewHost()
	h.err = errors.New("lost")
	w := revisionTestOpen(t, store, h)
	if err := w.Run(t.Context()); err == nil {
		t.Fatal("no error")
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	w = revisionTestOpen(t, store, h)
	if err := w.Run(t.Context()); !errors.Is(err, durable.ErrAmbiguousOutcome) {
		t.Fatalf("%v", err)
	}
	if s := w.Status(); s.State != RevisionRevising || !s.Started || h.revises != 1 {
		t.Errorf("%+v, %d revisions", s, h.revises)
	}
}
