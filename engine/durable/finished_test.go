package durable

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

// finished checks that Finished and PeekFinished agree, and returns the actions.
func (h *host) finished() []FinishedAction {
	h.t.Helper()
	got := h.r.Finished()
	peeked, found, err := PeekFinished(h.dir, "doc")
	if err != nil || !found {
		h.t.Fatalf("PeekFinished = %v, %v", found, err)
	}
	a, b := jsonOf(h.t, got), jsonOf(h.t, peeked)
	if a != b {
		h.t.Fatalf("Finished = %s, PeekFinished = %s", a, b)
	}
	return got
}

func jsonOf(t *testing.T, v any) string {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// noToken checks that nothing shown holds the token.
func noToken(t *testing.T, token string, shown ...any) {
	t.Helper()
	for _, v := range shown {
		if strings.Contains(jsonOf(t, v), token) || strings.Contains(fmt.Sprintf("%+v", v), token) {
			t.Fatalf("the token is shown: %+v", v)
		}
	}
}

func TestFinishedClaimed(t *testing.T) {
	h := newWaiting(t)
	made := h.clock.Now()
	c := h.claim(claimed, time.Minute)
	if len(h.finished()) != 0 {
		t.Fatal("an unfinished action is listed")
	}
	if err := PeekCompleted(h.dir, "doc", claimed, c.Token, review()); !errors.Is(err, ErrClaimEnded) {
		t.Fatalf("PeekCompleted of an unfinished action = %v", err)
	}
	h.completeClaim(claimed, c.Token, review())
	list := h.finished()
	if len(list) != 1 || list[0].ID != claimed || list[0].Action.Type != reviewAction || list[0].Claim == nil ||
		list[0].Claim.Token != "" || list[0].Claim.Worker != "worker" || list[0].Claim.Attempt != 1 ||
		!list[0].Claim.Claimed.Equal(made) || list[0].Settlements != nil {
		t.Fatalf("finished = %+v", list)
	}
	noToken(t, c.Token, list, h.r.Status())

	// A copy.
	list[0].Claim.Worker = "other"
	if again := h.finished(); again[0].Claim.Worker != "worker" {
		t.Fatalf("finished = %+v", again)
	}

	other := review()
	other.Evidence = nil
	for name, test := range map[string]struct {
		id, token string
		c         Completion
		want      error
	}{
		"the same":       {claimed, c.Token, review(), nil},
		"another result": {claimed, c.Token, other, ErrFinished},
		"another token":  {claimed, "nope", review(), ErrClaimEnded},
		"unknown action": {"doc/9/0", c.Token, review(), ErrUnknownAction},
	} {
		if err := PeekCompleted(h.dir, "doc", test.id, test.token, test.c); !errors.Is(err, test.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestFinishedSettled(t *testing.T) {
	h := newWaiting(t)
	c := h.claim(claimed, time.Minute)
	h.clock.Advance(time.Hour)
	h.step(true)
	if len(h.finished()) != 0 {
		t.Fatal("a lost action is listed")
	}
	if err := PeekCompleted(h.dir, "doc", claimed, c.Token, review()); !errors.Is(err, ErrClaimEnded) {
		t.Fatalf("PeekCompleted of a lost action = %v", err)
	}
	if err := h.r.Settle(context.Background(), claimed, "operator", "gone", review()); err != nil {
		t.Fatal(err)
	}
	list := h.finished()
	if len(list) != 1 || list[0].Claim == nil || list[0].Claim.Token != "" || len(list[0].Settlements) != 1 ||
		list[0].Settlements[0].By != "operator" || list[0].Settlements[0].Offered {
		t.Fatalf("finished = %+v", list)
	}
	noToken(t, c.Token, list)
	if err := PeekCompleted(h.dir, "doc", claimed, c.Token, review()); err != nil {
		t.Fatalf("PeekCompleted = %v", err)
	}
	if err := PeekCompleted(h.dir, "doc", claimed, c.Token, Completion{}); !errors.Is(err, ErrFinished) {
		t.Fatalf("PeekCompleted = %v", err)
	}
}

func TestFinishedAdapter(t *testing.T) {
	h := newWaiting(t)
	h.submit("publish", "publish", "")
	h.step(true)
	id := h.r.Status().Actions[1].ID
	if err := PeekCompleted(h.dir, "doc", id, "t", review()); !errors.Is(err, ErrClaimEnded) {
		t.Fatalf("PeekCompleted of an unfinished action = %v", err)
	}
	h.step(true)
	list := h.finished()
	if len(list) != 1 || list[0].ID != id || list[0].Claim != nil || list[0].Settlements != nil {
		t.Fatalf("finished = %+v", list)
	}
	err := PeekCompleted(h.dir, "doc", id, "t", review())
	want := h.r.CompleteClaim(context.Background(), id, "t", review())
	if err == nil || want == nil || err.Error() != want.Error() {
		t.Fatalf("PeekCompleted = %v, CompleteClaim = %v", err, want)
	}
}

func TestPeekFinishedOfNothing(t *testing.T) {
	list, found, err := PeekFinished(t.TempDir(), "doc")
	if list != nil || found || err != nil {
		t.Fatalf("PeekFinished = %v, %v, %v", list, found, err)
	}
	if err := PeekCompleted(t.TempDir(), "doc", claimed, "t", review()); !errors.Is(err, ErrUnknownAction) {
		t.Fatalf("PeekCompleted = %v", err)
	}
}

func TestClaimedOverARenewalAndARestart(t *testing.T) {
	h := newWaiting(t)
	made := h.clock.Now()
	c := h.claim(claimed, time.Minute)
	if !c.Claimed.Equal(made) {
		t.Fatalf("claim = %+v", c)
	}
	h.clock.Advance(30 * time.Second)
	renewed, err := h.r.Renew(context.Background(), claimed, c.Token, time.Hour)
	if err != nil || !renewed.Claimed.Equal(made) {
		t.Fatalf("Renew = %+v, %v", renewed, err)
	}
	reopen(h, externalConfig(h))
	a := h.action(claimed)
	if !a.Claim.Claimed.Equal(made) || a.Attempts != 1 {
		t.Fatalf("action = %+v, claim = %+v", a, a.Claim)
	}
	noToken(t, c.Token, a)
}
