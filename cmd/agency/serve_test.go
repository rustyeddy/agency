//go:build unix

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// capRig gives the rig's catalog a daily cap.
func capRig(t *testing.T, r *runRig) {
	t.Helper()
	data, err := os.ReadFile(r.catalog)
	if err != nil {
		t.Fatal(err)
	}
	text := strings.TrimSuffix(strings.TrimSpace(string(data)), "}") +
		`, "daily": {"max_tokens": 1000, "max_cost_usd": 1000}}`
	writeFile(t, r.catalog, text)
}

func TestServeRefusals(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	r := newRunRig(t, writeThenApprove, plainAnswer)
	uncapped := r.catalog + ".uncapped"
	data, err := os.ReadFile(r.catalog)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, uncapped, string(data))
	capRig(t, r)
	// A refusal that does not refuse would serve until this is over.
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	executing := func(more ...string) []string {
		return append([]string{"serve", "--execute", "--journal", r.journal, "--catalog", r.catalog,
			"--listen", "127.0.0.1:0"}, more...)
	}
	for name, tc := range map[string]struct {
		args []string
		want string
	}{
		"journal without execute": {[]string{"serve", "--journal", r.journal}, "--journal needs --execute"},
		"catalog without execute": {[]string{"serve", "--catalog", r.catalog}, "--catalog needs --execute"},
		"agents without execute":  {[]string{"serve", "--max-agents", "2"}, "--max-agents needs --execute"},
		"config":                  {executing("--config", "x.json"), "--config is not used"},
		"no journal":              {[]string{"serve", "--execute", "--catalog", r.catalog}, "--journal is required"},
		"no agents":               {executing("--max-agents", "0"), "at least 1"},
		"empty catalog":           {executing("--catalog", ""), "--catalog needs a file"},
		"no cap":                  {executing("--catalog", uncapped), "daily cap"},
		"no host":                 {executing("--listen", ":0"), "not a loopback address"},
		"every address":           {executing("--listen", "0.0.0.0:0"), "not a loopback address"},
	} {
		var out, errOut bytes.Buffer
		err := execute(ctx, tc.args, &out, &errOut)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v", name, err)
		}
		if _, err := os.Stat(r.journal); !os.IsNotExist(err) {
			t.Fatalf("%s: a journal was made: %v", name, err)
		}
	}
}

// logged passes on every line of the log.
type logged chan []byte

func (l logged) Write(p []byte) (int, error) {
	select {
	case l <- bytes.Clone(p):
	default:
	}
	return len(p), nil
}

// served is a running `serve --execute`.
type served struct {
	t           *testing.T
	base, token string
	stop        context.CancelFunc
	done        chan error
}

func startServe(t *testing.T, r *runRig) *served {
	t.Helper()
	log := make(logged, 100)
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(log, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	ctx, cancel := context.WithCancel(context.Background())
	s := &served{t: t, stop: cancel, done: make(chan error, 1)}
	t.Cleanup(cancel)
	go func() {
		s.done <- execute(ctx, []string{"serve", "--execute", "--journal", r.journal, "--catalog", r.catalog,
			"--listen", "127.0.0.1:0"}, io.Discard, io.Discard)
	}()
	deadline := time.After(time.Minute)
	for {
		select {
		case line := <-log:
			var entry struct {
				Msg, Address, Mode string
				TokenFile          string `json:"token_file"`
			}
			if err := json.Unmarshal(line, &entry); err != nil || entry.Msg != "agency listening" {
				continue
			}
			data, err := os.ReadFile(entry.TokenFile)
			if err != nil {
				t.Fatal(err)
			}
			s.base, s.token = "http://"+entry.Address, strings.TrimSpace(string(data))
			if entry.Mode != "execute" || bytes.Contains(line, []byte(s.token)) {
				t.Fatalf("log: %s", line)
			}
			return s
		case err := <-s.done:
			t.Fatalf("serve ended: %v", err)
		case <-deadline:
			t.Fatal("serve did not listen")
		}
	}
}

func (s *served) call(method, path, body string) (int, map[string]any) {
	s.t.Helper()
	req, err := http.NewRequest(method, s.base+path, strings.NewReader(body))
	if err != nil {
		s.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+s.token)
	client := &http.Client{Timeout: time.Minute, Transport: &http.Transport{DisableKeepAlives: true}}
	res, err := client.Do(req)
	if err != nil {
		s.t.Fatal(err)
	}
	defer res.Body.Close()
	var out map[string]any
	if err := json.NewDecoder(res.Body).Decode(&out); err != nil {
		s.t.Fatal(err)
	}
	return res.StatusCode, out
}

// onApproval waits until the run waits for its approval.
func (s *served) onApproval(id string) {
	s.t.Helper()
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(10 * time.Millisecond) {
		code, run := s.call("GET", "/api/v1/runs/"+id, "")
		if code == 200 && run["waiting_for"] == "approval" {
			return
		}
		if code != 200 || run["status"] == "failed" || time.Now().After(deadline) {
			s.t.Fatalf("%d %v", code, run)
		}
	}
}

func (s *served) signal() {
	s.t.Helper()
	s.stop()
	select {
	case err := <-s.done:
		if err != nil {
			s.t.Fatal(err)
		}
	case <-time.After(time.Minute):
		s.t.Fatal("serve did not end")
	}
}

func TestServeExecute(t *testing.T) {
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	r := newRunRig(t, writeThenApprove, plainAnswer)
	capRig(t, r)
	const body = `{"request_id":"a","workflow":{"id":"w","version":"1"},"input":"the topic"}`

	s := startServe(t, r)
	code, run := s.call("POST", "/api/v1/runs", body)
	id, _ := run["run_id"].(string)
	if code != 201 || id == "" {
		t.Fatalf("%d %v", code, run)
	}
	s.onApproval(id)
	s.signal()
	token := s.token

	s = startServe(t, r)
	if s.token != token {
		t.Error("the token changed")
	}
	if _, err := os.Stat(filepath.Join(state, "agency", "serve", "token")); err != nil {
		t.Error(err)
	}
	s.onApproval(id)
	if code, run = s.call("POST", "/api/v1/runs", body); code != 200 || run["run_id"] != id {
		t.Errorf("%d %v", code, run)
	}
	s.signal()
	if r.calls() != 1 {
		t.Errorf("%d calls", r.calls())
	}
}
