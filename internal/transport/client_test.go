//go:build unix

package transport

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/rustyeddy/agency/internal/flowrun"
)

func tokenDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if _, _, err := LoadTokens(dir); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestClientLoopbackOnly(t *testing.T) {
	dir := tokenDir(t)
	for _, address := range []string{"", "127.0.0.1", "localhost", ":8090", "0.0.0.0:8090", "[::]:8090",
		"10.0.0.1:8090", "example.com:8090", "localhost.example.com:80", "http://127.0.0.1:8090",
		"127.0.0.1:8090/x", "127.0.0.1:80@example.com:80"} {
		if _, err := NewClient(address, dir); err == nil || !strings.Contains(err.Error(), "loopback") {
			t.Errorf("%q: %v", address, err)
		}
	}
	for _, address := range []string{"127.0.0.1:8090", "127.9.9.9:1", "localhost:8090", "[::1]:8090"} {
		if _, err := NewClient(address, dir); err != nil {
			t.Errorf("%q: %v", address, err)
		}
	}
	if err := loopbackOnly("tcp", "10.0.0.1:80", nil); err == nil {
		t.Error("a name that resolves elsewhere is connected")
	}
}

func TestClientMakesNoToken(t *testing.T) {
	dir := t.TempDir()
	if _, err := NewClient("127.0.0.1:8090", dir); err == nil || !strings.Contains(err.Error(), "agency serve --execute") {
		t.Error(err)
	}
	if _, err := os.Lstat(filepath.Join(dir, "operator-token")); !os.IsNotExist(err) {
		t.Error("a token was made", err)
	}
}

func TestClientNoRedirectNoProxy(t *testing.T) {
	var elsewhere atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { elsewhere.Add(1) }))
	t.Cleanup(other.Close)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
	}))
	t.Cleanup(server.Close)
	t.Setenv("HTTP_PROXY", other.URL)
	t.Setenv("http_proxy", other.URL)
	c, err := NewClient(strings.TrimPrefix(server.URL, "http://"), tokenDir(t))
	if err != nil {
		t.Fatal(err)
	}
	if c.http.Transport.(*http.Transport).Proxy != nil {
		t.Error("a proxy")
	}
	if err := c.Resume(context.Background(), "R"); err == nil || !strings.Contains(err.Error(), "307") {
		t.Error(err)
	}
	if n := elsewhere.Load(); n != 0 {
		t.Errorf("%d requests elsewhere", n)
	}
}

func TestClientDoneOnlyIfSaid(t *testing.T) {
	var status atomic.Int32
	var body atomic.Value
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(int(status.Load()))
		_, _ = w.Write([]byte(body.Load().(string)))
	}))
	t.Cleanup(server.Close)
	c, err := NewClient(strings.TrimPrefix(server.URL, "http://"), tokenDir(t))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	requests := map[string]func() error{
		"decide": func() error { return c.Decide(ctx, "R", 2, flowrun.Decision{Outcome: "o"}) },
		"offer":  func() error { return c.OfferAgain(ctx, "R", 2, "me", "why") },
		"settle": func() error { return c.Settle(ctx, "R", 2, "me", "why", flowrun.WorkerResult{Outcome: "o"}) },
		"resume": func() error { return c.Resume(ctx, "R") },
	}
	for _, tc := range []struct {
		status int
		body   string
		done   bool
	}{
		{200, `{"ok":true}` + "\n", true},
		{200, "", false},
		{200, `{"ok":`, false},
		{200, `{"ok":true} more`, false},
		{200, `{}`, false},
		{200, `null`, false},
		{200, `{"ok":false}`, false},
		{200, `{"ok":"true"}`, false},
		{200, `{"runs":[]}`, false},
		{200, `{"ok":true,"other":1}`, false},
		{201, `{"ok":true}`, false},
		{204, "", false},
	} {
		status.Store(int32(tc.status))
		body.Store(tc.body)
		for name, request := range requests {
			if err := request(); (err == nil) != tc.done {
				t.Errorf("%s, %d %q: %v", name, tc.status, tc.body, err)
			}
		}
	}
}

func TestClientNoAnswer(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	address := strings.TrimPrefix(server.URL, "http://")
	server.Close()
	c, err := NewClient(address, tokenDir(t))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Runs(context.Background()); err == nil || !strings.Contains(err.Error(), "agency serve --execute") {
		t.Error(err)
	}
}
