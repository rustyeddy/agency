package llm

import (
	"context"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestPostJSON(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.Header.Get("X-Test") != "1" || r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("unexpected request: %s %v", r.Method, r.Header)
		}
		_, _ = w.Write([]byte(`{"error":{"message":"boom"}}`))
	}))
	defer server.Close()
	var out Envelope
	if err := PostJSON(context.Background(), server.Client(), "p", server.URL, map[string]string{"X-Test": "1"}, map[string]string{"a": "b"}, &out); err != nil {
		t.Fatal(err)
	}
	if err := out.Err("p"); err == nil || err.Error() != "p: boom" {
		t.Fatalf("Err = %v", err)
	}
}

func TestPostJSONStatus(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "nope", http.StatusBadGateway)
	}))
	defer server.Close()
	err := PostJSON(context.Background(), nil, "p", server.URL, nil, struct{}{}, new(Envelope))
	if err == nil || !strings.Contains(err.Error(), "p: HTTP 502: nope") {
		t.Fatalf("got %v", err)
	}
}

func TestTextResponse(t *testing.T) {
	if got, err := TextResponse("p", "text", []string{"a", "b"}, Usage{InputTokens: Count(2), OutputTokens: Count(3)}, Served{}); err != nil || got.Text != "a\nb" || got.Usage.Total() != 5 {
		t.Fatalf("got %+v, %v", got, err)
	}
	if _, err := TextResponse("p", "text", nil, Usage{}, Served{}); err == nil {
		t.Fatal("expected error for no parts")
	}
}

func TestRetryable(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want bool
	}{
		{&StatusError{Status: 429, Body: `{"error":{"message":"Rate limit reached","type":"requests"}}`}, true},
		{&StatusError{Status: 429, Body: `{"error":{"type":"insufficient_quota","code":"credit_balance_exhausted"}}`}, false},
		{&StatusError{Status: 429}, true},
		{&StatusError{Status: 503}, true},
		{&StatusError{Status: 529}, true},
		{&StatusError{Status: 400}, false},
		{&StatusError{Status: 401}, false},
		{context.DeadlineExceeded, false},
		{context.Canceled, false},
		{io.ErrUnexpectedEOF, true},
		{errors.New("other"), false},
	} {
		if got := Retryable(tc.err); got != tc.want {
			t.Errorf("Retryable(%v) = %v, want %v", tc.err, got, tc.want)
		}
	}
}

func TestTrustedCost(t *testing.T) {
	f := func(v float64) *float64 { return &v }
	yes, no := true, false
	for name, tc := range map[string]struct {
		u    Usage
		want float64
		ok   bool
	}{
		"credits":        {Usage{ReportedCost: f(0.25), CostUnit: CostUnitCredits}, 0.25, true},
		"zero is a cost": {Usage{ReportedCost: f(0), CostUnit: CostUnitCredits}, 0, true},
		"byok false":     {Usage{ReportedCost: f(1), CostUnit: CostUnitCredits, BYOK: &no}, 1, true},
		"absent":         {Usage{CostUnit: CostUnitCredits}, 0, false},
		"byok":           {Usage{ReportedCost: f(1), CostUnit: CostUnitCredits, BYOK: &yes}, 0, false},
		"negative":       {Usage{ReportedCost: f(-1), CostUnit: CostUnitCredits}, 0, false},
		"nan":            {Usage{ReportedCost: f(math.NaN()), CostUnit: CostUnitCredits}, 0, false},
		"absurd":         {Usage{ReportedCost: f(1e9), CostUnit: CostUnitCredits}, 0, false},
		"unknown unit":   {Usage{ReportedCost: f(1), CostUnit: "points"}, 0, false},
		"no unit":        {Usage{ReportedCost: f(1)}, 0, false},
	} {
		if got, ok := tc.u.TrustedCost(); got != tc.want || ok != tc.ok {
			t.Errorf("%s: = %v, %v", name, got, ok)
		}
	}
}

// A redirect is refused, so the API key never reaches the redirect target,
// whatever the status, host or scheme.
func TestPostJSONRefusesRedirects(t *testing.T) {
	var leaked atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" || r.Header.Get("X-Api-Key") != "" {
			leaked.Add(1)
		}
		_, _ = io.WriteString(w, `{}`)
	}))
	defer target.Close()
	for _, status := range []int{http.StatusMovedPermanently, http.StatusFound, http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
		src := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.URL+"/v1/messages", status)
		}))
		var out map[string]any
		err := PostJSON(context.Background(), src.Client(), "p", src.URL, map[string]string{"Authorization": "Bearer k", "x-api-key": "k"}, map[string]string{}, &out)
		src.Close()
		if err == nil || !strings.Contains(err.Error(), "redirect") {
			t.Errorf("status %d: err = %v, want a refused redirect", status, err)
		}
		if Retryable(err) {
			t.Errorf("status %d: a redirect must not be retried", status)
		}
	}
	if n := leaked.Load(); n != 0 {
		t.Errorf("credentials reached the redirect target %d times", n)
	}
}

// The caller's client is not modified.
func TestPostJSONLeavesCallerClientAlone(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, `{}`) }))
	defer srv.Close()
	c := srv.Client()
	var out map[string]any
	if err := PostJSON(context.Background(), c, "p", srv.URL, nil, map[string]string{}, &out); err != nil {
		t.Fatal(err)
	}
	if c.CheckRedirect != nil {
		t.Error("PostJSON changed the caller's client")
	}
}
