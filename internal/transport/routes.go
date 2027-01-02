package transport

// The requests of the executing API. docs/openapi.json describes them, and a
// test compares the two.

import (
	"net/http"
	"strings"
)

// route is one request of the executing API.
type route struct {
	method   string
	path     string // {run_id} stands for a run, and {step} for the number of a step.
	operator bool   // It needs the operator's token.
	answer   func(a api, w http.ResponseWriter, r *http.Request, runID string, step uint64)
}

// healthPath is that of the one route whose GET needs no token.
const healthPath = "/api/health"

var routes = []route{
	{http.MethodGet, healthPath, false, ofNoRun(api.health)},
	{http.MethodGet, "/api/v1/workflows", false, ofNoRun(api.workflows)},
	{http.MethodPost, "/api/v1/workflows", false, ofNoRun(api.register)},
	{http.MethodGet, "/api/v1/runs", false, ofNoRun(api.runs)},
	{http.MethodPost, "/api/v1/runs", false, ofNoRun(api.start)},
	{http.MethodGet, "/api/v1/runs/{run_id}", false, ofRun(api.run)},
	{http.MethodGet, "/api/v1/usage", false, ofNoRun(api.usage)},
	{http.MethodGet, "/api/v1/offers", false, ofNoRun(api.offers)},
	{http.MethodGet, "/api/v1/events", false, ofNoRun(api.events)},
	{http.MethodPost, "/api/v1/runs/{run_id}/steps/{step}/claim", false, api.claim},
	{http.MethodPost, "/api/v1/runs/{run_id}/steps/{step}/renew", false, api.renew},
	{http.MethodPost, "/api/v1/runs/{run_id}/steps/{step}/report", false, api.report},
	{http.MethodPost, "/api/v1/runs/{run_id}/steps/{step}/decide", true, api.decide},
	{http.MethodPost, "/api/v1/runs/{run_id}/steps/{step}/offer", true, api.offerAgain},
	{http.MethodPost, "/api/v1/runs/{run_id}/steps/{step}/settle", true, api.settle},
	{http.MethodPost, "/api/v1/runs/{run_id}/resume", true, ofRun(api.resume)},
}

// ofNoRun is the answer of a route whose path names no run.
func ofNoRun(f func(api, http.ResponseWriter, *http.Request)) func(api, http.ResponseWriter, *http.Request, string, uint64) {
	return func(a api, w http.ResponseWriter, r *http.Request, _ string, _ uint64) { f(a, w, r) }
}

// ofRun is the answer of a route whose path names a run and no step.
func ofRun(f func(api, http.ResponseWriter, *http.Request, string)) func(api, http.ResponseWriter, *http.Request, string, uint64) {
	return func(a api, w http.ResponseWriter, r *http.Request, runID string, _ uint64) { f(a, w, r, runID) }
}

// match reports whether path is one of the route's, and gives the run and the
// step it names. A run is not empty and a step is a number in its plain form.
func (rt route) match(path string) (runID string, step uint64, ok bool) {
	want, got := strings.Split(rt.path, "/"), strings.Split(path, "/")
	if len(want) != len(got) {
		return "", 0, false
	}
	for i, part := range want {
		switch part {
		case "{run_id}":
			if runID = got[i]; runID == "" {
				return "", 0, false
			}
		case "{step}":
			if step, ok = stepNumber(got[i]); !ok {
				return "", 0, false
			}
		default:
			if got[i] != part {
				return "", 0, false
			}
		}
	}
	return runID, step, true
}
