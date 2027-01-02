package transport

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// fakeWatch tells what is sent to changes.
type fakeWatch struct{ changes chan []string }

func (f fakeWatch) Next(ctx context.Context) ([]string, error) {
	select {
	case ids := <-f.changes:
		return ids, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (fakeWatch) Close() {}

func watching(changes chan []string) http.Handler {
	return executeHandler(&fakeHost{}, testTokens, func() watcher { return fakeWatch{changes} })
}

// stream opens the events of the server at base.
func stream(t *testing.T, base string) (*http.Response, *bufio.Reader) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	t.Cleanup(cancel)
	req, err := http.NewRequestWithContext(ctx, "GET", base+"/api/v1/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+testToken)
	res, err := http.DefaultTransport.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = res.Body.Close() })
	return res, bufio.NewReader(res.Body)
}

// lines reads as many lines as are wanted, and compares them.
func lines(t *testing.T, in *bufio.Reader, want ...string) {
	t.Helper()
	for _, w := range want {
		got, err := in.ReadString('\n')
		if err != nil || got != w+"\n" {
			t.Fatalf("%q, %v, want %q", got, err, w)
		}
	}
}

// The server's limits are shorter than the stream.
func TestEventsAfterTheLimits(t *testing.T) {
	changes := make(chan []string)
	server := httptest.NewUnstartedServer(watching(changes))
	server.Config.ReadTimeout = 100 * time.Millisecond
	server.Config.WriteTimeout = 100 * time.Millisecond
	server.Start()
	t.Cleanup(server.Close)

	res, in := stream(t, server.URL)
	if res.StatusCode != 200 || res.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatal(res.Status, res.Header)
	}
	lines(t, in, "event: ready", "data: {}", "")
	time.Sleep(300 * time.Millisecond)
	changes <- []string{"a", "b"}
	lines(t, in, "event: runs", `data: {"run_ids":["a","b"]}`, "")
}

func TestEventsCommentWhileQuiet(t *testing.T) {
	old := quietTime
	quietTime = 10 * time.Millisecond
	// Restored after the server is closed, as cleanups run in reverse order.
	t.Cleanup(func() { quietTime = old })
	server := httptest.NewServer(watching(make(chan []string)))
	t.Cleanup(server.Close)
	_, in := stream(t, server.URL)
	lines(t, in, "event: ready", "data: {}", "", ":", "", ":", "")
}

// A reader that takes nothing leaves the stream in a write.
func TestEventsShutdownWhileWriting(t *testing.T) {
	listener, err := ListenLoopback("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	changes := make(chan []string)
	done := make(chan error, 1)
	go func() { done <- ServeExecute(ctx, listener, watching(changes), TokenFiles{}) }()

	conn, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.(*net.TCPConn).SetReadBuffer(4 << 10); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(conn, "GET /api/v1/events HTTP/1.1\r\nHost: localhost\r\n"+
		"Authorization: Bearer "+testToken+"\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	// Far more than the buffers of a connection hold.
	changes <- []string{strings.Repeat("a", 64<<20)}
	time.Sleep(500 * time.Millisecond)

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the server did not end")
	}
}

func TestEventsTooManyAndShutdown(t *testing.T) {
	listener, err := ListenLoopback("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- ServeExecute(ctx, listener, watching(make(chan []string)), TokenFiles{}) }()
	defer cancel()
	base := "http://" + listener.Addr().String()

	var open []*bufio.Reader
	for range maxStreams {
		_, in := stream(t, base)
		lines(t, in, "event: ready", "data: {}", "")
		open = append(open, in)
	}
	if res, _ := stream(t, base); res.StatusCode != http.StatusTooManyRequests {
		t.Errorf("the next stream: %s", res.Status)
	}

	cancel()
	// Well within the five seconds of a shutdown that waits in vain.
	select {
	case err := <-done:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the server did not end")
	}
	for _, in := range open {
		if line, err := in.ReadString('\n'); err == nil {
			t.Errorf("after the end: %q", line)
		}
	}
}
