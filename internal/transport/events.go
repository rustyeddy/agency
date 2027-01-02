package transport

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"time"
)

const (
	// maxStreams is how many streams of events there are at once.
	maxStreams = 64
	// writeTime is what each write of a stream has.
	writeTime = 10 * time.Second
)

// quietTime is the time without a change after which a comment line is sent. A
// variable for tests.
var quietTime = 20 * time.Second

// stoppingKey is the key, in the context of a request, of the channel that is
// closed when the server stops.
type stoppingKey struct{}

// watcher is what a stream needs of a flowrun.Watch.
type watcher interface {
	Next(context.Context) ([]string, error)
	Close()
}

// events is a stream of server-sent events, which says which runs changed.
func (a api) events(w http.ResponseWriter, r *http.Request) {
	select {
	case a.streams <- struct{}{}:
		defer func() { <-a.streams }()
	default:
		fail(w, http.StatusTooManyRequests, "there are too many streams of events")
		return
	}
	// Before ready, so that nothing after it is missed.
	watch := a.watch()
	defer watch.Close()

	// The server's limits are for short requests. A connection that cannot have
	// deadlines, as in a test, needs none.
	conn := http.NewResponseController(w)
	_ = conn.SetReadDeadline(time.Time{})
	send := func(text string) bool {
		_ = conn.SetWriteDeadline(time.Now().Add(writeTime))
		if _, err := io.WriteString(w, text); err != nil {
			return false
		}
		return conn.Flush() == nil
	}
	// The end of the answer is written after the return, and has its own time.
	defer func() { _ = conn.SetWriteDeadline(time.Now().Add(writeTime)) }()

	ctx, cancel := context.WithCancel(r.Context())
	changes := make(chan []string)
	go func() {
		defer close(changes)
		for {
			ids, err := watch.Next(ctx)
			if err != nil {
				return
			}
			select {
			case changes <- ids:
			case <-ctx.Done():
				return
			}
		}
	}()
	defer func() {
		cancel()
		for range changes {
		}
	}()

	stopping, _ := r.Context().Value(stoppingKey{}).(<-chan struct{}) // Nil without ServeExecute.
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	if !send("event: ready\ndata: {}\n\n") {
		return
	}
	quiet := time.NewTimer(quietTime)
	defer quiet.Stop()
	for {
		var text string
		select {
		case <-stopping:
			return
		case <-ctx.Done():
			return
		case ids, open := <-changes:
			if !open {
				return
			}
			data, err := json.Marshal(map[string][]string{"run_ids": ids})
			if err != nil {
				return
			}
			text = "event: runs\ndata: " + string(data) + "\n\n"
		case <-quiet.C:
			text = ":\n\n"
		}
		if !send(text) {
			return
		}
		quiet.Reset(quietTime)
	}
}
