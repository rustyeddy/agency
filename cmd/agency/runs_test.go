//go:build unix

package main

import (
	"bufio"
	"context"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/rustyeddy/agency/internal/flowrun"
	"github.com/rustyeddy/agency/internal/transport"
)

const startW = `{"request_id":"%","workflow":{"id":"w","version":"1"},"input":"the topic"}`

// startRun starts a run of w with a request ID, and returns its ID.
func (s *served) startRun(request string) string {
	s.t.Helper()
	code, run := s.call("POST", "/api/v1/runs", strings.Replace(startW, "%", request, 1))
	id, _ := run["run_id"].(string)
	if code != 201 || id == "" {
		s.t.Fatalf("%d %v", code, run)
	}
	return id
}

// await waits until a member of the run has a value.
func (s *served) await(id, member, value string) {
	s.t.Helper()
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(10 * time.Millisecond) {
		code, run := s.call("GET", "/api/v1/runs/"+id, "")
		if code == 200 && run[member] == value {
			return
		}
		if code != 200 || run["status"] == "failed" || time.Now().After(deadline) {
			s.t.Fatalf("%d %v", code, run)
		}
	}
}

// post sends a request that must be answered with status.
func (s *served) post(path, body string, status int) map[string]any {
	s.t.Helper()
	code, out := s.call("POST", path, body)
	if code != status {
		s.t.Fatalf("%s %s: %d %v, want %d", path, body, code, out, status)
	}
	return out
}

// hostOf serves a host of the rig's catalog in this process.
func hostOf(t *testing.T, r *runRig) *served {
	t.Helper()
	c, _, err := loadCatalog(r.catalog, true)
	if err != nil {
		t.Fatal(err)
	}
	host, err := flowrun.OpenHost(context.Background(), flowrun.HostOptions{Catalog: c, Journal: r.journal})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = host.Close() })
	tokens := transport.Tokens{Client: strings.Repeat("c", 26), Operator: strings.Repeat("o", 26)}
	server := httptest.NewServer(transport.ExecuteHandler(host, tokens))
	t.Cleanup(server.Close)
	return &served{t: t, base: server.URL, token: tokens.Client}
}

func TestWorkOverHTTP(t *testing.T) {
	r := newRunRig(t, workThenApprove, plainAnswer, plainAnswer)
	s := hostOf(t, r)
	first, second := s.startRun("a"), s.startRun("b")
	s.await(first, "waiting_for", "worker")
	s.await(second, "waiting_for", "worker")

	code, out := s.call("GET", "/api/v1/offers?worker=x", "")
	if list, _ := out["offers"].([]any); code != 200 || len(list) != 2 {
		t.Fatalf("%d %v", code, out)
	}
	step := "/api/v1/runs/" + first + "/steps/2/"
	stream := s.events() // Before the claim, so that all it causes is told.
	got := s.post(step+"claim", `{"worker":"process-1","seconds":60}`, 200)
	claim, _ := got["claim"].(string)
	// No answer but that of the claim holds its secret.
	unseen := func() {
		t.Helper()
		for _, path := range []string{"/api/v1/runs/" + first, "/api/v1/runs", "/api/v1/offers", "/api/v1/offers?worker=x"} {
			code, out := s.call("GET", path, "")
			if code != 200 || claim == "" || strings.Contains(fmt.Sprint(out), claim) {
				t.Errorf("%s: %d %v", path, code, out)
			}
		}
	}
	unseen()
	outputs, _ := got["outputs"].(map[string]any)
	if claim == "" || got["run_id"] != first || got["workflow_version"] != "1" || got["worker"] != "x" ||
		got["attempt"] != float64(1) || got["input"] != "the topic" || outputs["work"] == nil || got["expires"] == nil {
		t.Fatalf("%v", got)
	}
	s.post(step+"claim", `{"worker":"process-2"}`, 409)
	if renewed := s.post(step+"renew", `{"claim":"`+claim+`","seconds":120}`, 200); renewed["expires"] == nil {
		t.Errorf("%v", renewed)
	}
	// The claim of another step is not good for this one.
	other := "/api/v1/runs/" + second + "/steps/2/"
	theirs, _ := s.post(other+"claim", `{"worker":"process-2","seconds":1}`, 200)["claim"].(string)
	s.post(step+"report", `{"claim":"`+theirs+`","outcome":"ok"}`, 409)
	s.post(step+"report", `{"claim":"`+claim+`","outcome":"nope"}`, 422)

	report := `{"claim":"` + claim + `","outcome":"ok","reason":"built","output":{"n":1}}`
	s.post(step+"report", report, 200)
	s.post(step+"report", report, 200)
	s.post(step+"report", `{"claim":"`+claim+`","outcome":"ok","reason":"else"}`, 409)
	s.post(step+"renew", `{"claim":"`+claim+`"}`, 409)

	// A claim that ended.
	s.await(second, "status", "lost")
	s.post(other+"renew", `{"claim":"`+theirs+`"}`, 409)
	s.post(other+"report", `{"claim":"`+theirs+`","outcome":"ok"}`, 409)

	s.await(first, "waiting_for", "approval")
	unseen()
	for {
		line, err := stream.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(line, claim) {
			t.Fatalf("an event holds the claim: %q", line)
		}
		if strings.HasPrefix(line, "data: ") && strings.Contains(line, first) {
			break
		}
	}
	approval := "/api/v1/runs/" + first + "/steps/3/"
	s.post(approval+"claim", `{"worker":"process-1"}`, 409)
	s.post(approval+"report", `{"claim":"`+claim+`","outcome":"granted"}`, 409)
	s.post("/api/v1/runs/nope/steps/3/claim", `{"worker":"process-1"}`, 404)
}

// events opens the stream and returns a reader of its lines.
func (s *served) events() *bufio.Reader {
	s.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	s.t.Cleanup(cancel)
	req, err := http.NewRequestWithContext(ctx, "GET", s.base+"/api/v1/events", nil)
	if err != nil {
		s.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+s.token)
	res, err := http.DefaultTransport.RoundTrip(req)
	if err != nil {
		s.t.Fatal(err)
	}
	s.t.Cleanup(func() { _ = res.Body.Close() })
	in := bufio.NewReader(res.Body)
	if line, err := in.ReadString('\n'); res.StatusCode != 200 || line != "event: ready\n" {
		s.t.Fatalf("%d %q %v", res.StatusCode, line, err)
	}
	return in
}

func TestEventsOfAHost(t *testing.T) {
	r := newRunRig(t, workThenApprove, plainAnswer)
	s := hostOf(t, r)
	in := s.events()
	id := s.startRun("a")
	for {
		line, err := in.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		if strings.HasPrefix(line, "data: ") && strings.Contains(line, id) {
			return
		}
	}
}

func TestServeWorkToTheEnd(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	r := newRunRig(t, workThenApprove, plainAnswer, "no answer at all")
	capRig(t, r)
	s := startServe(t, r)
	server := strings.TrimPrefix(s.base, "http://")
	runs := func(args ...string) string {
		t.Helper()
		out, err := runCLI(t, append([]string{"runs", "--server", server}, args...)...)
		if err != nil {
			t.Fatalf("runs %v: %v", args, err)
		}
		return out
	}
	refused := func(want string, args ...string) {
		t.Helper()
		_, err := runCLI(t, append([]string{"runs", "--server", server}, args...)...)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("runs %v: %v, want %q", args, err, want)
		}
	}

	id := s.startRun("a")
	s.await(id, "waiting_for", "worker")
	step := "/api/v1/runs/" + id + "/steps/2/"
	lose := func() {
		t.Helper()
		s.post(step+"claim", `{"worker":"process-1","seconds":1}`, 200)
		s.await(id, "status", "lost")
	}
	// A client's token is not the operator's.
	s.post(step+"offer", `{"by":"me","reason":"why"}`, 403)
	refused("no lost step", "offer", id, "--reason", "why")
	lose()
	wantAll(t, runs("list"), id, "lost")
	wantAll(t, runs("show", id), "Status: lost\n", "Lost: yes\n", "State: building\n")
	wantAll(t, runs("show", id, "--json"), `"lost": true`)
	refused("is 2, not 3", "offer", id, "--reason", "why", "--step", "3")
	refused("--reason is required", "offer", id)
	wantAll(t, runs("offer", id, "--reason", "restarted"), "Offered step 2")
	lose()

	output := filepath.Join(t.TempDir(), "output")
	writeFile(t, output, "not JSON")
	refused("not one JSON value", "settle", id, "--outcome", "ok", "--reason", "by hand", "--output-file", output)
	writeFile(t, output, `{"n":1}`)
	refused("422", "settle", id, "--outcome", "nope", "--reason", "by hand")
	wantAll(t, runs("settle", id, "--outcome", "ok", "--reason", "by hand", "--output-file", output), "Settled run")

	s.await(id, "waiting_for", "approval")
	refused("both required", "decide", id)
	refused("both required", "decide", id, "--outcome", "granted")
	refused("409", "decide", id, "--step", "2", "--outcome", "granted")
	for _, spelled := range []string{"010", "03", "0x3", "+3", "0_3"} {
		for _, args := range [][]string{{"decide", id, "--outcome", "granted"}, {"offer", id, "--reason", "why"},
			{"settle", id, "--outcome", "ok", "--reason", "why"}} {
			refused("plain decimal number", append(args, "--step", spelled)...)
		}
	}
	// In a terminal the flags do not stand in for the question.
	piped := terminal
	answers(t, strings.NewReader("granted\nfine\n"))
	refused("not accepted in a terminal", "decide", id, "--step", "3", "--outcome", "granted")
	refused("not 2", "decide", id, "--step", "2")
	wantAll(t, runs("decide", id), "Decided run "+id+", step 3: granted")
	terminal = piped
	// The same again.
	runs("decide", id, "--step", "3", "--outcome", "granted", "--reason", "fine")
	s.await(id, "status", "finished")

	// A failed run is resumed.
	failed := s.startRun("b")
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(10 * time.Millisecond) {
		_, run := s.call("GET", "/api/v1/runs/"+failed, "")
		if run["status"] == "failed" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%v", run)
		}
	}
	good, err := os.ReadFile(filepath.Join(r.seen, "stream.1"))
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(r.seen, "stream."+strconv.Itoa(r.calls()+1)), string(good))
	refused("409", "resume", id)
	wantAll(t, runs("resume", failed), "Resumed run "+failed)
	s.await(failed, "waiting_for", "worker")

	// An open stream does not hold the shutdown.
	s.events()
	began := time.Now()
	s.signal(syscall.SIGTERM)
	if d := time.Since(began); d > 3*time.Second {
		t.Errorf("the server took %v to end", d)
	}
}

func TestRunsMakesNoToken(t *testing.T) {
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	if _, err := runCLI(t, "runs", "list"); err == nil || !strings.Contains(err.Error(), "agency serve --execute") {
		t.Error(err)
	}
	if err := filepath.WalkDir(state, func(path string, _ fs.DirEntry, err error) error {
		if path != state {
			t.Errorf("%s was made", path)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}
