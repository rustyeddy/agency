package revise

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

func request() Request {
	return Request{Number: 1, RunID: "run", PR: github.PullRequestID{Repo: "owner/docs", Number: 7}, Digest: "d",
		PlanDigest: "p", Approver: "someone", ApprovedAt: time.Unix(1, 0).UTC(),
		Parent: parent, Branch: "agency/x", Worktree: "/w",
		Comments: []github.Comment{{Kind: github.PRComment, ID: 1, Body: "b"}}, Required: [][]string{{"true"}}}
}

func approved() Result {
	return Result{Outcome: OutcomeApproved, Candidate: candidate, Line: []Link{{SHA: candidate, Parent: parent}},
		Checks:  []Check{{Argv: []string{"true"}, Commit: candidate, Passed: true}},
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

// host is a fake. head is where the remote is.
type host struct {
	result          Result
	err             error
	head            RemoteHead
	after           *RemoteHead // If set, where a push that fails leaves the remote.
	revises, pushes int
}

func newHost() *host {
	return &host{result: approved(), head: RemoteHead{Branch: parent, PullRequest: parent}}
}

func (h *host) Revise(context.Context, Request) (Result, error) {
	h.revises++
	return h.result, h.err
}

func (h *host) Recorded(context.Context, Request) (Result, bool, error) { return Result{}, false, nil }

func (h *host) Head(context.Context, Request) (RemoteHead, error) { return h.head, nil }

func (h *host) Push(_ context.Context, _ Request, p Publication) error {
	h.pushes++
	if h.after != nil {
		h.head = *h.after
		return errors.New("the connection was lost")
	}
	h.head = RemoteHead{Branch: p.Update.New, PullRequest: p.Update.New}
	return nil
}

func open(t *testing.T, store *durable.Store, h Host) *Workflow {
	t.Helper()
	w, err := Open(Config{Store: store, Instance: "r-1", Request: request(), Host: h})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { w.Close() })
	return w
}

func newStore(t *testing.T) (*durable.Store, string) {
	t.Helper()
	dir := t.TempDir()
	store, err := durable.OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	return store, dir
}

// ready is a revision that was run and may be published.
func ready(t *testing.T, store *durable.Store, h Host) *Workflow {
	t.Helper()
	w := open(t, store, h)
	if err := w.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	if s := w.Status(); s.State != Ready {
		t.Fatalf("%+v", s)
	}
	return w
}

func TestOnlyTheExactCandidateIsReady(t *testing.T) {
	for name, change := range map[string]func(h *host){
		"verdict of another commit": func(h *host) { h.result.Verdict.Commit = other },
		"verdict of the parent":     func(h *host) { h.result.Verdict.Commit = parent },
		"check of another commit":   func(h *host) { h.result.Checks[0].Commit = parent },
		"failed check":              func(h *host) { h.result.Checks[0].Passed = false },
		"no checks":                 func(h *host) { h.result.Checks = nil },
		"no verdict":                func(h *host) { h.result.Verdict = nil },
		"no new commit":             func(h *host) { h.result.Candidate = parent },
		"not approved":              func(h *host) { h.result.Outcome = "blocked" },
		"no descent":                func(h *host) { h.result.Line = nil },
		"unrelated commit":          func(h *host) { h.result.Line[0].Parent = other },
		"the pull request moved":    func(h *host) { h.head = RemoteHead{Branch: other, PullRequest: parent} },
	} {
		t.Run(name, func(t *testing.T) {
			store, _ := newStore(t)
			h := newHost()
			change(h)
			w := open(t, store, h)
			if err := w.Run(t.Context()); err != nil {
				t.Fatal(err)
			}
			if s := w.Status(); s.State != Rejected || s.Failure == "" {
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
	store, dir := newStore(t)
	h := newHost()
	w := ready(t, store, h)
	if h.pushes != 0 {
		t.Fatalf("%d pushes", h.pushes)
	}
	for name, p := range map[string]Publication{
		"no digest":                  {Update: publication(nil).Update},
		"the revision's approval":    {Digest: request().Digest, Update: publication(nil).Update},
		"another commit":             publication(func(u *publish.Update) { u.New = other }),
		"an earlier publication":     publication(func(u *publish.Update) { u.Revision, u.Request = 0, "earlier" }),
		"another pull request":       publication(func(u *publish.Update) { u.Pull = 8 }),
		"a digest of something else": {Digest: publication(func(u *publish.Update) { u.URL = "x" }).Digest, Update: publication(nil).Update},
	} {
		if err := w.Publish(t.Context(), p); err == nil || h.pushes != 0 || w.Status().State != Ready {
			t.Fatalf("%s: %v, %d pushes", name, err, h.pushes)
		}
	}
	if err := w.Publish(t.Context(), publication(nil)); err != nil {
		t.Fatal(err)
	}
	if s := w.Status(); s.State != Published || !s.Pushed || h.pushes != 1 {
		t.Fatalf("%+v, %d pushes", s, h.pushes)
	}
	saved, found, err := Peek(dir, "r-1")
	if err != nil || !found || saved.State != Published || saved.Request.Parent != parent || saved.Result.Candidate != candidate {
		t.Errorf("%v %v %+v", err, found, saved)
	}
}

// pendingPublish leaves a publish saved and not started.
func pendingPublish(t *testing.T, store *durable.Store, h *host) *Workflow {
	t.Helper()
	w := ready(t, store, h)
	if err := w.submit(t.Context(), "publish:1", eventPublish, publication(nil)); err != nil {
		t.Fatal(err)
	}
	// Only the event is handled: the action is scheduled and not started.
	if _, err := w.runner.Step(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return open(t, store, h)
}

func TestAPendingPublishNeedsItsApproval(t *testing.T) {
	store, _ := newStore(t)
	h := newHost()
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
	if s := w.Status(); s.State != Published || h.pushes != 1 {
		t.Errorf("%+v, %d pushes", s, h.pushes)
	}
}

func TestPublishDoesNotRunAPendingRevision(t *testing.T) {
	store, _ := newStore(t)
	h := newHost()
	w := open(t, store, h)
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
			store, _ := newStore(t)
			h := newHost()
			h.after = &after
			w := ready(t, store, h)
			if err := w.Publish(t.Context(), publication(nil)); err == nil {
				t.Fatal("no error")
			}
			if s := w.Status(); s.State != Publishing || !s.Started || h.pushes != 1 {
				t.Errorf("%+v, %d pushes", s, h.pushes)
			}
		})
	}
}

func TestARefusedPushNeedsApprovalAgain(t *testing.T) {
	store, _ := newStore(t)
	h := newHost()
	h.after = &RemoteHead{Branch: parent, PullRequest: parent}
	w := ready(t, store, h)
	if err := w.Publish(t.Context(), publication(nil)); err != nil {
		t.Fatal(err)
	}
	if s := w.Status(); s.State != Ready || s.Failure == "" || h.pushes != 1 {
		t.Errorf("%+v, %d pushes", s, h.pushes)
	}
}

func TestReopenBeforeAPendingStepRunsIt(t *testing.T) {
	store, dir := newStore(t)
	h := newHost()
	w := open(t, store, h)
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
	saved, found, err := Peek(dir, "r-1")
	if err != nil || !found || !saved.Unfinished || saved.Started || h.revises != 0 {
		t.Fatalf("%v %v %+v", err, found, saved)
	}
	w = open(t, store, h)
	if err := w.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	if s := w.Status(); s.State != Ready || h.revises != 1 {
		t.Errorf("%+v, %d revisions", s, h.revises)
	}
}

func TestAnAmbiguousStartedActionPauses(t *testing.T) {
	store, _ := newStore(t)
	h := newHost()
	h.err = errors.New("lost")
	w := open(t, store, h)
	if err := w.Run(t.Context()); err == nil {
		t.Fatal("no error")
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	w = open(t, store, h)
	if err := w.Run(t.Context()); !errors.Is(err, durable.ErrAmbiguousOutcome) {
		t.Fatalf("%v", err)
	}
	if s := w.Status(); s.State != Revising || !s.Started || h.revises != 1 {
		t.Errorf("%+v, %d revisions", s, h.revises)
	}
}
