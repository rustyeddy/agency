package revise

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/rustyeddy/agency/engine/durable"
	"github.com/rustyeddy/agency/github"
	"github.com/rustyeddy/agency/internal/reviewverdict"
)

var (
	parent    = strings.Repeat("1", 40)
	candidate = strings.Repeat("2", 40)
	other     = strings.Repeat("3", 40)
)

func request() Request {
	return Request{Number: 1, RunID: "run", PR: github.PullRequestID{Repo: "owner/docs", Number: 7}, Digest: "d",
		Parent: parent, Branch: "agency/x", Worktree: "/w",
		Comments: []github.Comment{{Kind: github.PRComment, ID: 1, Body: "b"}}, Required: [][]string{{"true"}}}
}

func approved() Result {
	return Result{Outcome: OutcomeApproved, Candidate: candidate,
		Checks:  []Check{{Argv: []string{"true"}, Commit: candidate, Passed: true}},
		Verdict: &reviewverdict.Verdict{Verdict: reviewverdict.Approve, Commit: candidate}}
}

// host is a fake. head is where the remote is.
type host struct {
	result          Result
	err             error
	head            RemoteHead
	revises, pushes int
}

func (h *host) Revise(context.Context, Request) (Result, error) {
	h.revises++
	return h.result, h.err
}

func (h *host) Recorded(context.Context, Request) (Result, bool, error) { return Result{}, false, nil }

func (h *host) Head(context.Context, Request) (RemoteHead, error) { return h.head, nil }

func (h *host) Push(_ context.Context, _ Request, p Publication) error {
	h.pushes++
	h.head = RemoteHead{Branch: p.New, PullRequest: p.New}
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

func TestOnlyTheExactCandidateIsReady(t *testing.T) {
	for name, change := range map[string]func(r *Result){
		"verdict of another commit": func(r *Result) { r.Verdict.Commit = other },
		"verdict of the parent":     func(r *Result) { r.Verdict.Commit = parent },
		"check of another commit":   func(r *Result) { r.Checks[0].Commit = parent },
		"failed check":              func(r *Result) { r.Checks[0].Passed = false },
		"no checks":                 func(r *Result) { r.Checks = nil },
		"no verdict":                func(r *Result) { r.Verdict = nil },
		"no new commit":             func(r *Result) { r.Candidate = parent },
		"not approved":              func(r *Result) { r.Outcome = "blocked" },
	} {
		t.Run(name, func(t *testing.T) {
			store, _ := newStore(t)
			h := &host{result: approved()}
			change(&h.result)
			w := open(t, store, h)
			if err := w.Run(t.Context()); err != nil {
				t.Fatal(err)
			}
			if s := w.Status(); s.State != Rejected || s.Failure == "" {
				t.Fatalf("%+v", s)
			}
			err := w.Publish(t.Context(), Publication{Digest: "p", Old: parent, New: candidate})
			if err == nil || h.pushes != 0 {
				t.Errorf("published: %v, %d pushes", err, h.pushes)
			}
		})
	}
}

func TestPublishNeedsItsOwnApproval(t *testing.T) {
	store, dir := newStore(t)
	h := &host{result: approved(), head: RemoteHead{Branch: parent, PullRequest: parent}}
	w := open(t, store, h)
	if err := w.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	if s := w.Status(); s.State != Ready || h.pushes != 0 {
		t.Fatalf("%+v, %d pushes", s, h.pushes)
	}
	if err := w.Publish(t.Context(), Publication{Digest: "p", Old: parent, New: other}); err == nil || h.pushes != 0 {
		t.Fatalf("another commit: %v", err)
	}
	if err := w.Publish(t.Context(), Publication{Digest: "p", Old: parent, New: candidate}); err != nil {
		t.Fatal(err)
	}
	if s := w.Status(); s.State != Published || h.pushes != 1 {
		t.Fatalf("%+v, %d pushes", s, h.pushes)
	}
	saved, found, err := Peek(dir, "r-1")
	if err != nil || !found || saved.State != Published || saved.Request.Parent != parent || saved.Result.Candidate != candidate {
		t.Errorf("%v %v %+v", err, found, saved)
	}
}

func TestReopenBeforeAPendingStepRunsIt(t *testing.T) {
	store, dir := newStore(t)
	h := &host{result: approved()}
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
	h := &host{err: errors.New("lost")}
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

func TestLockIsExclusive(t *testing.T) {
	store, _ := newStore(t)
	release, err := Lock(store, "lock-x")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Lock(store, "lock-x"); !errors.Is(err, durable.ErrLocked) {
		t.Errorf("%v", err)
	}
	if err := release(); err != nil {
		t.Fatal(err)
	}
	release, err = Lock(store, "lock-x")
	if err != nil {
		t.Fatal(err)
	}
	release()
}
