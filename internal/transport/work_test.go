package transport

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/rustyeddy/agency/internal/content"
)

const stepsPath = "/api/v1/runs/R/steps/2/"

// goodBodies are a good body of each POST of a run, by its path.
var goodBodies = map[string]string{
	stepsPath + "claim":     `{"worker":"w","seconds":60}`,
	stepsPath + "renew":     `{"claim":"c"}`,
	stepsPath + "report":    `{"claim":"c","outcome":"built","reason":"r","output":{"n":1}}`,
	stepsPath + "decide":    `{"outcome":"granted"}`,
	stepsPath + "offer":     `{"by":"me","reason":"why"}`,
	stepsPath + "settle":    `{"by":"me","reason":"why","outcome":"built","output":null}`,
	"/api/v1/runs/R/resume": "",
}

func as(token string) func(*http.Request) {
	return func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+token) }
}

func noToken(r *http.Request) { r.Header.Del("Authorization") }

// with is the Authorization of a token, and without one no header.
func with(token string) func(*http.Request) {
	if token == "" {
		return noToken
	}
	return as(token)
}

// gone makes a request whose client is gone at once, so that a stream of events
// ends after ready.
func gone(r *http.Request) {
	ctx, cancel := context.WithCancel(r.Context())
	cancel()
	*r = *r.WithContext(ctx)
}

func TestExecuteWorkTokens(t *testing.T) {
	h := ExecuteHandler(&fakeHost{}, testTokens)
	operators := map[string]bool{stepsPath + "decide": true, stepsPath + "offer": true,
		stepsPath + "settle": true, "/api/v1/runs/R/resume": true}
	for path, body := range goodBodies {
		client := 200
		if operators[path] {
			client = 403
		}
		for token, status := range map[string]int{testToken: client, operatorToken: 200, "": 401} {
			w := call(h, "POST", path, body, with(token))
			if w.Code != status {
				t.Errorf("%s with %q: %d %s", path, token, w.Code, w.Body)
			}
			// Only the answer to a claim holds it.
			holds := strings.Contains(w.Body.String(), "SECRET-CLAIM")
			if holds != (path == stepsPath+"claim" && status == 200) {
				t.Errorf("%s: %s", path, w.Body)
			}
		}
		if w := call(h, "GET", path, "", as(operatorToken)); w.Code != 405 || w.Header().Get("Allow") != "POST" {
			t.Errorf("GET %s: %d %q", path, w.Code, w.Header().Get("Allow"))
		}
	}
	for _, token := range []string{testToken, operatorToken} {
		if w := call(h, "GET", "/api/v1/offers?worker=build", "", as(token)); w.Code != 200 ||
			strings.TrimSpace(w.Body.String()) != `{"offers":[]}` {
			t.Errorf("offers: %d %s", w.Code, w.Body)
		}
	}
	for _, path := range []string{"/api/v1/workflows", "/api/v1/runs", "/api/v1/runs/R", "/api/v1/usage"} {
		for token, status := range map[string]int{testToken: 200, operatorToken: 200, "": 401} {
			if w := call(h, "GET", path, "", with(token)); w.Code != status {
				t.Errorf("%s with %q: %d %s", path, token, w.Code, w.Body)
			}
		}
	}
	for path, body := range map[string]string{"/api/v1/workflows": "{}", "/api/v1/runs": goodStart} {
		for token, status := range map[string]int{testToken: 200, operatorToken: 200, "": 401} {
			if w := call(h, "POST", path, body, with(token)); w.Code != status {
				t.Errorf("POST %s with %q: %d %s", path, token, w.Code, w.Body)
			}
		}
	}
	if w := call(h, "GET", "/api/v1/offers", "", noToken); w.Code != 401 {
		t.Errorf("offers: %d", w.Code)
	}
	events := watching(make(chan []string))
	for token, status := range map[string]int{testToken: 200, operatorToken: 200, "": 401} {
		w := call(events, "GET", "/api/v1/events", "", with(token), gone)
		if w.Code != status || strings.HasPrefix(w.Body.String(), "event: ready\n") != (status == 200) {
			t.Errorf("events with %q: %d %s", token, w.Code, w.Body)
		}
	}
	// The body is not read before the 403.
	large := strings.Repeat(" ", content.MaxBytes+1<<17)
	if w := call(h, "POST", stepsPath+"settle", large); w.Code != 403 {
		t.Errorf("a large body of a client: %d", w.Code)
	}
}

func TestExecuteWorkPaths(t *testing.T) {
	h := ExecuteHandler(&fakeHost{}, testTokens)
	for _, path := range []string{
		"/api/v1/runs/R/steps/02/claim", "/api/v1/runs/R/steps/-1/claim", "/api/v1/runs/R/steps/+2/claim",
		"/api/v1/runs/R/steps/x/claim", "/api/v1/runs/R/steps//claim", "/api/v1/runs/R/steps/2",
		"/api/v1/runs/R/steps/2/other", "/api/v1/runs/R/steps/2/claim/more", "/api/v1/runs//resume",
		"/api/v1/runs//steps/2/claim",
	} {
		if w := call(h, "POST", path, `{"worker":"w"}`, as(operatorToken)); w.Code != 404 {
			t.Errorf("%s: %d %s", path, w.Code, w.Body)
		}
	}
}

func TestExecuteWorkBodies(t *testing.T) {
	h := ExecuteHandler(&fakeHost{}, testTokens)
	report := func(output string) string { return `{"claim":"c","outcome":"o","output":` + output + `}` }
	settle := func(output string) string { return `{"by":"b","reason":"r","outcome":"o","output":` + output + `}` }
	largest := `"` + strings.Repeat("a", content.MaxBytes-2) + `"`
	tooLarge := `"` + strings.Repeat("a", content.MaxBytes-1) + `"`
	for _, tc := range []struct {
		action, body string
		status       int
	}{
		{"claim", ``, 400},
		{"claim", `[]`, 400},
		{"claim", `{"worker":"w"} {}`, 400},
		{"claim", `{"worker":"w","worker":"w"}`, 400},
		{"claim", `{"worker":"w","other":1}`, 400},
		{"claim", `{"Worker":"w"}`, 400},
		{"claim", "{\"worker\":\"\xff\"}", 400},
		{"claim", `{}`, 400},
		{"claim", `{"worker":null}`, 400},
		{"claim", `{"worker":1}`, 400},
		{"claim", `{"worker":""}`, 400},
		{"claim", `{"worker":"  "}`, 400},
		{"claim", `{"worker":"a\nb"}`, 400},
		{"claim", `{"worker":"` + strings.Repeat("é", 201) + `"}`, 400},
		{"claim", `{"worker":"` + strings.Repeat("é", 200) + `"}`, 200},
		{"claim", `{"worker":"w","seconds":0}`, 400},
		{"claim", `{"worker":"w","seconds":1}`, 200},
		{"claim", `{"worker":"w","seconds":3600}`, 200},
		{"claim", `{"worker":"w","seconds":3601}`, 400},
		{"claim", `{"worker":"w","seconds":1.5}`, 400},
		{"claim", `{"worker":"w","seconds":"60"}`, 400},
		{"claim", `{"worker":"w","seconds":null}`, 400},
		{"claim", `{"worker":"w"}` + strings.Repeat(" ", maxSmallBytes), 413},
		{"renew", `{}`, 400},
		{"renew", `{"claim":1}`, 400},
		{"renew", `{"claim":"c","seconds":-1}`, 400},
		{"report", `{"outcome":"o"}`, 400},
		{"report", `{"claim":"c"}`, 400},
		{"report", `{"claim":"c","outcome":null}`, 400},
		{"report", `{"claim":"c","outcome":"o","reason":null}`, 400},
		{"report", `{"claim":"c","outcome":"o"}`, 200},
		{"report", report(largest), 200},
		{"report", report(tooLarge), 413},
		// A body over its limit, with no output that is over its own.
		{"report", `{"claim":"c","outcome":"o"}` + strings.Repeat(" ", int(maxStartBytes)), 413},
		{"decide", `{}`, 400},
		{"decide", `{"outcome":"o","reason":1}`, 400},
		{"decide", `{"outcome":"o"}` + strings.Repeat(" ", maxSmallBytes), 413},
		{"offer", `{"reason":"r"}`, 400},
		{"offer", `{"by":" ","reason":"r"}`, 400},
		{"offer", `{"by":"b"}`, 400},
		{"offer", `{"by":"b","reason":" "}`, 400},
		{"settle", `{"by":"b","reason":"r"}`, 400},
		{"settle", `{"by":"b","reason":"","outcome":"o"}`, 400},
		{"settle", `{"reason":"r","outcome":"o"}`, 400},
		{"settle", settle(largest), 200},
		{"settle", settle(tooLarge), 413},
		{"settle", `{"by":"b","reason":"r","outcome":"o"}` + strings.Repeat(" ", int(maxStartBytes)), 413},
		{"offer", `{"by":"","reason":"r"}`, 400},
		{"offer", `{"by":"a\nb","reason":"r"}`, 400},
		{"offer", `{"by":"a\u007f","reason":"r"}`, 400},
		{"offer", `{"by":"` + strings.Repeat("é", 200) + `","reason":"r"}`, 200},
		{"offer", `{"by":"` + strings.Repeat("é", 201) + `","reason":"r"}`, 400},
		{"settle", `{"by":"a\tb","reason":"r","outcome":"o"}`, 400},
		{"settle", `{"by":"` + strings.Repeat("é", 200) + `","reason":"r","outcome":"o"}`, 200},
		{"settle", `{"by":"` + strings.Repeat("é", 201) + `","reason":"r","outcome":"o"}`, 400},
	} {
		if w := call(h, "POST", stepsPath+tc.action, tc.body, as(operatorToken)); w.Code != tc.status {
			t.Errorf("%s %.100q: %d %s", tc.action, tc.body, w.Code, w.Body)
		}
	}
	if w := call(h, "POST", "/api/v1/runs/R/resume", "{}", as(operatorToken)); w.Code != 400 {
		t.Errorf("a body of resume: %d", w.Code)
	}
}
