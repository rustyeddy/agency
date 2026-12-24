//go:build unix

package develop

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/rustyeddy/agency/internal/llm"
)

const openRouterKey = "or-very-secret-key"

func reviewerAt(t *testing.T, handler http.HandlerFunc) OpenRouterReviewer {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return OpenRouterReviewer{KeyEnv: "K", Getenv: func(string) string { return openRouterKey },
		Prices: fixedPrice{Input: 1e-6, Output: 1e-5}, Endpoint: server.URL}
}

func reply(w http.ResponseWriter, model, stop, text string) {
	b, _ := json.Marshal(map[string]any{"model": model, "stop_reason": stop,
		"content": []any{map[string]string{"type": "text", "text": text}},
		"usage":   map[string]any{"input_tokens": 1, "output_tokens": 1, "cost": 0.02}})
	w.Write(b)
}

func TestOpenRouterReviewer(t *testing.T) {
	in := ReviewInput{Plan: planFor(strings.Repeat("a", 40)), Commit: "c", Diff: "+<line>\n"}
	wanted, err := reviewRequest(in)
	if err != nil {
		t.Fatal(err)
	}
	var size int
	r := reviewerAt(t, func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		size = len(body)
		var sent struct {
			Model     string
			System    string
			MaxTokens int `json:"max_tokens"`
			Messages  []struct{ Content string }
			Tools     []any
		}
		if err := json.Unmarshal(body, &sent); err != nil {
			t.Error(err)
		}
		if req.Header.Get("Authorization") != "Bearer "+openRouterKey || sent.Model != "openai/gpt-6.2-sol" ||
			sent.MaxTokens != 16000 || sent.System != wanted.Instructions || sent.Messages[0].Content != wanted.Prompt || sent.Tools != nil {
			t.Errorf("sent %s", body)
		}
		reply(w, "openai/gpt-6.2-sol-20261101", "end_turn", "the answer")
	})
	q, err := r.QuoteReview(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	got, err := r.ReviewPaid(context.Background(), in, Room{Left: 1, Ceiling: 1.1})
	if err != nil || got.Answer != "the answer" || got.Billing != llm.BillingMetered || got.CostUSD == nil || *got.CostUSD != 0.02 {
		t.Fatalf("%+v %v", got, err)
	}
	if got.Model != PaidReviewerModel || got.Served != "openai/gpt-6.2-sol-20261101" {
		t.Errorf("models %q %q", got.Model, got.Served)
	}
	// Every byte sent is counted as a token in the hard maximum.
	if q.Least < float64(size)*1e-6+16000*1e-5 || q.Expected >= q.Least {
		t.Errorf("quote = %+v for %d bytes", q, size)
	}
	if _, err := r.ReviewPaid(context.Background(), in, Room{Left: 1, Ceiling: q.Least / 2}); !errors.Is(err, errLimit) {
		t.Errorf("over the ceiling: %v", err)
	}
}

func TestOpenRouterReviewerRefuses(t *testing.T) {
	for _, tt := range []struct {
		name, want string
		handler    http.HandlerFunc
		cost       *float64
	}{
		{"truncated", "unusable", func(w http.ResponseWriter, _ *http.Request) { reply(w, "", "max_tokens", "half") }, usd(0.02)},
		{"another model", "another model", func(w http.ResponseWriter, _ *http.Request) {
			reply(w, "openai/gpt-6.2-sol-mini", "end_turn", "x")
		}, usd(0.02)},
		{"no model named", "no model", func(w http.ResponseWriter, _ *http.Request) { reply(w, "", "end_turn", "x") }, usd(0.02)},
		{"no credit", "HTTP 402", func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "insufficient credits for "+openRouterKey, http.StatusPaymentRequired)
		}, usd(0)},
		{"busy", "HTTP 429", func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "slow down", 429) }, usd(0)},
		{"timed out", "HTTP 408", func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "late", 408) }, nil},
		{"server error", "HTTP 502", func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "bad", 502) }, nil},
		{"cut off", "EOF", func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := reviewerAt(t, tt.handler)
			got, err := r.ReviewPaid(context.Background(), ReviewInput{}, Room{Left: 1, Ceiling: 1.1})
			if err == nil || !strings.Contains(err.Error(), tt.want) || strings.Contains(err.Error(), openRouterKey) ||
				errors.Is(err, llm.ErrQuota) || got.Answer != "" || !reflect.DeepEqual(got.CostUSD, tt.cost) {
				t.Fatalf("%+v %v", got, err)
			}
			if isFinal(err) != (tt.name == "another model") {
				t.Errorf("final: %t", isFinal(err))
			}
		})
	}
}

// Prices that rose since the quote are held to both bounds.
func TestOpenRouterReviewerChecksBothBounds(t *testing.T) {
	r := reviewerAt(t, func(http.ResponseWriter, *http.Request) { t.Error("sent") })
	got, err := r.ReviewPaid(context.Background(), ReviewInput{}, Room{Left: 0.01, Ceiling: 5})
	if !errors.Is(err, errLimit) || got.CostUSD == nil || *got.CostUSD != 0 {
		t.Errorf("%+v %v", got, err)
	}
}

// A key that a provider echoes is in no record.
func TestOpenRouterKeyIsNotJournaled(t *testing.T) {
	p := newPaidRig(t)
	p.reviewer = FakeReviewer{Err: llm.ErrQuota, Result: ReviewResult{Billing: llm.BillingPlan}}
	p.opts.PaidReviewer = reviewerAt(t, func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "bad key "+openRouterKey, http.StatusUnauthorized)
	})
	report, err := p.deliver(t, context.Background())
	want(t, report, err, OutcomeStopped, "HTTP 401")
	s, rec := latest(t, p.opts.Journal, report.RunID)
	if strings.Contains(string(rec.Payload), openRouterKey) || strings.Contains(err.Error(), openRouterKey) || len(s.Calls) != 3 {
		t.Errorf("err %v\n%s", err, rec.Payload)
	}
}

func TestOpenRouterReviewerNeedsAKey(t *testing.T) {
	r := OpenRouterReviewer{KeyEnv: "K", Getenv: func(string) string { return "" }, Prices: sonnetPrice}
	if _, err := r.QuoteReview(context.Background(), ReviewInput{}); err == nil {
		t.Fatal("quoted without a key")
	}
}

// A request that no model saw cost nothing, so the run can still go on.
func TestReviewNotServedCostsNothing(t *testing.T) {
	r := reviewerAt(t, nil)
	r.Endpoint = "http://127.0.0.1:1"
	got, err := r.ReviewPaid(context.Background(), ReviewInput{}, Room{Left: 1, Ceiling: 1.1})
	if err == nil || got.CostUSD == nil || *got.CostUSD != 0 {
		t.Errorf("unreachable: %+v %v", got, err)
	}

	f := newFlow(t)
	review := f.reviewer
	f.reviewer = FakeReviewer{Err: llm.ErrQuota, Result: ReviewResult{Billing: llm.BillingPlan}}
	opts := f.options(t, f.journal)
	opts.MaxUSD, opts.PaidReviewer = 5, reviewerAt(t, func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "no credit", 402) })
	report, err, _ := f.deliver(t, context.Background(), opts)
	want(t, report, err, OutcomeStopped, "HTTP 402")
	f.reviewer = review
	report, err = f.resume(t, context.Background(), report.RunID, ResumeOptions{MaxCalls: 20})
	want(t, report, err, OutcomeApproved, "")
}

// A key that cannot be sent is refused before anything is, at no cost.
func TestOpenRouterKeyThatCannotBeSent(t *testing.T) {
	for _, key := range []string{"or-key\nmore", "or-key\r", " or-key", "or key", "or-k\u00e9y"} {
		r := reviewerAt(t, func(http.ResponseWriter, *http.Request) { t.Errorf("%q: sent", key) })
		r.Getenv = func(string) string { return key }
		got, err := r.ReviewPaid(context.Background(), ReviewInput{}, Room{Left: 1, Ceiling: 1.1})
		if err == nil || strings.Contains(err.Error(), key) || got.CostUSD == nil || *got.CostUSD != 0 {
			t.Errorf("%q: %+v %v", key, got, err)
		}
		if _, err := r.QuoteReview(context.Background(), ReviewInput{}); err == nil {
			t.Errorf("%q: quoted", key)
		}
	}
}
