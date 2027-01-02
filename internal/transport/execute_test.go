package transport

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/rustyeddy/agency/engine/durable"
	"github.com/rustyeddy/agency/internal/content"
	"github.com/rustyeddy/agency/internal/flowrun"
)

// fakeHost answers every call with err, or else with what it holds.
type fakeHost struct {
	err     error
	created bool
	closed  bool
	detail  flowrun.RunDetail
	started flowrun.StartRequest
}

func (f *fakeHost) Workflows() ([]flowrun.HostedWorkflow, error) {
	return []flowrun.HostedWorkflow{}, f.err
}

func (f *fakeHost) Register(context.Context, []byte) (flowrun.WorkflowRef, bool, error) {
	return flowrun.WorkflowRef{ID: "w", Version: "1"}, f.created, f.err
}

func (f *fakeHost) Runs() []flowrun.HostedRun {
	if f.closed {
		return nil
	}
	return []flowrun.HostedRun{}
}

func (f *fakeHost) StartOnce(_ context.Context, r flowrun.StartRequest) (flowrun.HostedRun, bool, error) {
	f.started = r
	return flowrun.HostedRun{RunID: "R", Status: "failed"}, f.created, f.err
}

func (f *fakeHost) Inspect(string) (flowrun.RunDetail, error) { return f.detail, f.err }

func (f *fakeHost) Today() (flowrun.DayUsage, bool) {
	return flowrun.DayUsage{Day: "2027-01-02", MaxTokens: 5}, true
}

func (f *fakeHost) Offers(string) []flowrun.Offer {
	if f.closed {
		return nil
	}
	return []flowrun.Offer{}
}

func (f *fakeHost) Claim(context.Context, string, uint64, string, time.Duration) (flowrun.Assignment, error) {
	return flowrun.Assignment{Token: "SECRET-CLAIM"}, f.err
}

func (f *fakeHost) Renew(context.Context, string, uint64, string, time.Duration) (time.Time, error) {
	return time.Time{}, f.err
}

func (f *fakeHost) Report(context.Context, string, uint64, string, flowrun.WorkerResult) error {
	return f.err
}

func (f *fakeHost) Decide(context.Context, string, uint64, flowrun.Decision) error { return f.err }

func (f *fakeHost) OfferAgain(context.Context, string, uint64, string, string) error { return f.err }

func (f *fakeHost) Settle(context.Context, string, uint64, string, string, flowrun.WorkerResult) error {
	return f.err
}

func (f *fakeHost) Resume(context.Context, string) error { return f.err }

func (f *fakeHost) Watch() *flowrun.Watch { return nil }

const (
	testToken     = "ABCDEFGHIJKLMNOPQRSTUVWXYZ"
	operatorToken = "ZYXWVUTSRQPONMLKJIHGFEDCBA"
)

var testTokens = Tokens{Client: testToken, Operator: operatorToken}

// call is a request with the token, changed by change.
func call(h http.Handler, method, path, body string, change ...func(*http.Request)) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Host = "127.0.0.1:8090"
	r.Header.Set("Authorization", "Bearer "+testToken)
	for _, c := range change {
		c(r)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

const goodStart = `{"request_id":"a","workflow":{"id":"w","version":"1"},"input":{"n":1}}`

func TestExecuteRoutes(t *testing.T) {
	f := &fakeHost{}
	h := ExecuteHandler(f, testTokens)
	for _, tc := range []struct {
		method, path, body string
		created            bool
		status             int
		want               string
	}{
		{"GET", "/api/health", "", false, 200, `{"mode":"execute","ok":true}`},
		{"GET", "/api/v1/workflows", "", false, 200, `{"workflows":[]}`},
		{"POST", "/api/v1/workflows", "{}", true, 201, `{"created":true,"id":"w","version":"1"}`},
		{"POST", "/api/v1/workflows", "{}", false, 200, `"created":false`},
		{"GET", "/api/v1/runs", "", false, 200, `{"runs":[]}`},
		{"POST", "/api/v1/runs", goodStart, true, 201, `"run_id":"R"`},
		{"POST", "/api/v1/runs", goodStart, false, 200, `"run_id":"R"`},
		{"GET", "/api/v1/runs/R", "", false, 200, `"input":null`},
		{"GET", "/api/v1/usage", "", false, 200, `"max_tokens":5`},
		{"GET", "/", "", false, 404, `"error"`},
		{"GET", "/api/manager/agents", "", false, 404, `"error"`},
		{"GET", "/api/v1/runs/", "", false, 404, `"error"`},
		{"GET", "/api/v1/runs/R/more", "", false, 404, `"error"`},
		{"POST", "/api/health", "", false, 405, `"error"`},
		{"DELETE", "/api/v1/workflows", "", false, 405, `"error"`},
		{"PUT", "/api/v1/runs", "", false, 405, `"error"`},
		{"POST", "/api/v1/runs/R", "", false, 405, `"error"`},
		{"POST", "/api/v1/usage", "", false, 405, `"error"`},
	} {
		f.created = tc.created
		w := call(h, tc.method, tc.path, tc.body)
		if w.Code != tc.status || !strings.Contains(w.Body.String(), tc.want) {
			t.Errorf("%s %s: %d %s", tc.method, tc.path, w.Code, w.Body)
		}
		location := ""
		if tc.method == "POST" && tc.path == "/api/v1/runs" && tc.status == 201 {
			location = "/api/v1/runs/R"
		}
		if got := w.Header().Get("Location"); got != location {
			t.Errorf("%s %s: Location %q", tc.method, tc.path, got)
		}
		if w.Header().Get("Access-Control-Allow-Origin") != "" {
			t.Error("a CORS header")
		}
	}
	if r := f.started; r.ID != "a" || r.Workflow != (flowrun.WorkflowRef{ID: "w", Version: "1"}) || string(r.Input) != `{"n":1}` {
		t.Errorf("started = %+v", r)
	}
}

func TestExecuteBodies(t *testing.T) {
	h := ExecuteHandler(&fakeHost{}, testTokens)
	for name, tc := range map[string]struct {
		path, body string
		status     int
	}{
		"empty":              {"/api/v1/runs", "", 400},
		"not an object":      {"/api/v1/runs", "[]", 400},
		"two objects":        {"/api/v1/runs", "{} {}", 400},
		"key twice":          {"/api/v1/runs", `{"request_id":"a","request_id":"b"}`, 400},
		"unknown field":      {"/api/v1/runs", `{"path":"/etc"}`, 400},
		"other case":         {"/api/v1/runs", `{"Request_ID":"a"}`, 400},
		"unknown of a ref":   {"/api/v1/runs", `{"request_id":"a","workflow":{"id":"w","version":"1","dir":"x"}}`, 400},
		"wrong type":         {"/api/v1/runs", `{"request_id":1}`, 400},
		"large start":        {"/api/v1/runs", strings.Repeat(" ", content.MaxBytes+1<<17), 413},
		"large bundle":       {"/api/v1/workflows", strings.Repeat(" ", 1<<20+1), 413},
		"largest bundle":     {"/api/v1/workflows", strings.Repeat(" ", 1<<20), 200},
		"input is not there": {"/api/v1/runs", `{"request_id":"a","workflow":{"id":"w","version":"1"}}`, 200},
		"input is null":      {"/api/v1/runs", `{"request_id":"a","workflow":{"id":"w","version":"1"},"input":null}`, 200},
		"no request ID":      {"/api/v1/runs", `{"workflow":{"id":"w","version":"1"}}`, 400},
		"null request ID":    {"/api/v1/runs", `{"request_id":null,"workflow":{"id":"w","version":"1"}}`, 400},
		"no workflow":        {"/api/v1/runs", `{"request_id":"a"}`, 400},
		"null workflow":      {"/api/v1/runs", `{"request_id":"a","workflow":null}`, 400},
		"no workflow ID":     {"/api/v1/runs", `{"request_id":"a","workflow":{"version":"1"}}`, 400},
		"null workflow ID":   {"/api/v1/runs", `{"request_id":"a","workflow":{"id":null,"version":"1"}}`, 400},
		"no version":         {"/api/v1/runs", `{"request_id":"a","workflow":{"id":"w"}}`, 400},
		"null version":       {"/api/v1/runs", `{"request_id":"a","workflow":{"id":"w","version":null}}`, 400},
		"largest input":      {"/api/v1/runs", startWith(`"` + strings.Repeat("a", content.MaxBytes-2) + `"`), 200},
		"input too large":    {"/api/v1/runs", startWith(`"` + strings.Repeat("a", content.MaxBytes-1) + `"`), 413},
		"white space inside": {"/api/v1/runs", startWith("[" + strings.Repeat(" ", content.MaxBytes-1) + "]"), 413},
	} {
		if w := call(h, "POST", tc.path, tc.body); w.Code != tc.status {
			t.Errorf("%s: %d %s", name, w.Code, w.Body)
		}
	}
}

// startWith is a good start with an input.
func startWith(input string) string {
	return `{"request_id":"a","workflow":{"id":"w","version":"1"},"input":` + input + `}`
}

// The server must not answer anything itself.
func TestServeExecuteOptionsAsterisk(t *testing.T) {
	listener, err := ListenLoopback("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- ServeExecute(ctx, listener, ExecuteHandler(&fakeHost{}, testTokens), TokenFiles{}) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	for _, tc := range []struct {
		header string
		status int
	}{
		{"Host: localhost", 401},
		{"Host: example.com", 403},
		{"Host: localhost\r\nOrigin: null", 403},
		{"Host: localhost\r\nAuthorization: Bearer " + testToken, 404},
	} {
		header, status := tc.header, tc.status
		conn, err := net.Dial("tcp", listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		if err := conn.SetDeadline(time.Now().Add(time.Minute)); err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(conn, "OPTIONS * HTTP/1.1\r\n"+header+"\r\nConnection: close\r\n\r\n"); err != nil {
			t.Fatal(err)
		}
		res, err := http.ReadResponse(bufio.NewReader(conn), nil)
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(res.Body)
		_ = res.Body.Close()
		if err != nil || res.StatusCode != status || !strings.Contains(string(body), `"error"`) {
			t.Errorf("%q: %d %s %v", header, res.StatusCode, body, err)
		}
	}
}

func TestExecuteErrors(t *testing.T) {
	for _, tc := range []struct {
		err    error
		status int
	}{
		{flowrun.ErrNoWorkflow, 404},
		{flowrun.ErrNoRun, 404},
		{flowrun.ErrReserved, 409},
		{flowrun.ErrRegistered, 409},
		{flowrun.ErrRequestReused, 409},
		{content.ErrTooLarge, 413},
		{flowrun.ErrRefused, 422},
		{flowrun.ErrHostClosed, 503},
		{errors.New("SECRET-CAUSE"), 500},
		{flowrun.ErrNotOffered, 409},
		{flowrun.ErrNotRunning, 409},
		{flowrun.ErrNotWaiting, 409},
		{flowrun.ErrDecided, 409},
		{flowrun.ErrNotFailed, 409},
		{durable.ErrClaimed, 409},
		{durable.ErrClaimEnded, 409},
		{durable.ErrFinished, 409},
		{durable.ErrLost, 409},
		{durable.ErrNotLost, 409},
		{durable.ErrPaused, 409},
		{flowrun.ErrBadOutcome, 422},
	} {
		h := ExecuteHandler(&fakeHost{err: fmt.Errorf("context: %w", tc.err)}, testTokens)
		for _, w := range []*httptest.ResponseRecorder{
			call(h, "GET", "/api/v1/workflows", ""),
			call(h, "POST", "/api/v1/workflows", "{}"),
			call(h, "POST", "/api/v1/runs", goodStart),
			call(h, "GET", "/api/v1/runs/R", ""),
		} {
			var body struct{ Error string }
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || w.Code != tc.status || body.Error == "" {
				t.Errorf("%v: %d %s", tc.err, w.Code, w.Body)
			}
			if strings.Contains(w.Body.String(), "SECRET") {
				t.Errorf("the cause is shown: %s", w.Body)
			}
		}
	}
	h := ExecuteHandler(&fakeHost{closed: true}, testTokens)
	if w := call(h, "GET", "/api/v1/runs", ""); w.Code != 503 {
		t.Errorf("runs of a closed host: %d", w.Code)
	}
}

func TestExecuteWho(t *testing.T) {
	h := ExecuteHandler(&fakeHost{}, testTokens)
	hosts := map[string]int{
		"localhost": 200, "LocalHost:8090": 200, "127.0.0.1": 200, "127.9.9.9:1": 200, "[::1]": 200, "[::1]:8090": 200,
		"": 403, "example.com": 403, "localhost.example.com:80": 403, "10.0.0.1:8090": 403, "0.0.0.0": 403, "[::]:80": 403,
	}
	for host, status := range hosts {
		for _, path := range []string{"/api/health", "/api/v1/runs"} {
			if w := call(h, "GET", path, "", func(r *http.Request) { r.Host = host }); w.Code != status {
				t.Errorf("Host %q, %s: %d", host, path, w.Code)
			}
		}
	}
	for _, origin := range []string{"", "null", "http://localhost:8090", "https://example.com"} {
		for _, path := range []string{"/api/health", "/api/v1/runs"} {
			if w := call(h, "GET", path, "", func(r *http.Request) { r.Header.Set("Origin", origin) }); w.Code != 403 {
				t.Errorf("Origin %q, %s: %d", origin, path, w.Code)
			}
		}
	}
	for _, authorization := range []string{"", "Bearer", "Bearer ", "Bearer wrong", "Basic " + testToken, testToken,
		"Bearer " + testToken + "x"} {
		for _, path := range []string{"/api/v1/runs", "/unknown"} {
			w := call(h, "GET", path, "", func(r *http.Request) { r.Header.Set("Authorization", authorization) })
			if w.Code != 401 || w.Header().Get("WWW-Authenticate") != "Bearer" {
				t.Errorf("%q, %s: %d", authorization, path, w.Code)
			}
		}
		if w := call(h, "GET", "/api/health", "", func(r *http.Request) {
			r.Header.Set("Authorization", authorization)
		}); w.Code != 200 {
			t.Errorf("health with %q: %d", authorization, w.Code)
		}
	}
}

func TestExecuteRunDetail(t *testing.T) {
	expires := time.Date(2027, 1, 2, 3, 4, 5, 0, time.UTC)
	f := &fakeHost{detail: flowrun.RunDetail{
		HostedRun: flowrun.HostedRun{RunID: "R"},
		Input:     json.RawMessage(`"in"`),
		Outputs:   map[string]json.RawMessage{"s": json.RawMessage(`1`)},
		Approval: &flowrun.Approval{Name: "publish", State: "approval", Step: 3, Outcomes: []string{"granted"},
			Input: json.RawMessage(`"NOT-HERE"`)},
		Work: &flowrun.WorkDetail{Name: "build", State: "building", Step: 2, Attempts: 1, Worker: "me", Expires: expires},
	}}
	h := ExecuteHandler(f, testTokens)
	body := call(h, "GET", "/api/v1/runs/R", "").Body.String()
	for _, want := range []string{`"input":"in"`, `"outputs":{"s":1}`,
		`"approval":{"name":"publish","state":"approval","step":3,"outcomes":["granted"]}`,
		`"attempts":1,"lost":false,"worker":"me","expires":"2027-01-02T03:04:05Z"`} {
		if !strings.Contains(body, want) {
			t.Errorf("no %s in %s", want, body)
		}
	}
	if strings.Contains(body, "NOT-HERE") || strings.Contains(body, "token") {
		t.Error(body)
	}
	f.detail.Work.Lost = true
	if body := call(h, "GET", "/api/v1/runs/R", "").Body.String(); strings.Contains(body, `"worker"`) ||
		strings.Contains(body, `"expires"`) {
		t.Error(body)
	}
}

func TestListenLoopback(t *testing.T) {
	for _, address := range []string{":0", "0.0.0.0:0", "[::]:0"} {
		if l, err := ListenLoopback(address); err == nil {
			_ = l.Close()
			t.Errorf("%q accepted", address)
		}
	}
	for _, address := range []string{"127.0.0.1:0", "localhost:0"} {
		l, err := ListenLoopback(address)
		if err != nil {
			t.Errorf("%q: %v", address, err)
			continue
		}
		_ = l.Close()
	}
}
