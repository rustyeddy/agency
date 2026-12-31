//go:build unix

package main

import (
	"bytes"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rustyeddy/agency/internal/delivery"
	"github.com/rustyeddy/agency/internal/develop"
)

// lockedBuffer is a buffer that can be read while the printer writes to it.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// stuckWriter blocks every write until released.
type stuckWriter struct{ release chan struct{} }

func (w stuckWriter) Write(p []byte) (int, error) {
	<-w.release
	return len(p), nil
}

func TestProgressLines(t *testing.T) {
	argv := []string{"make", "check"}
	long := 3*time.Minute + 2*time.Second
	for _, tt := range []struct {
		event develop.Event
		want  string
	}{
		{develop.StageStarted{Round: 1, Stage: develop.StageCoder, Model: "claude-sonnet-5-6"}, "round 1: coder running (claude-sonnet-5-6)\n"},
		{develop.StageStarted{Round: 2, Stage: develop.StageCoder, Model: "m", Paid: true}, "round 2: coder running (m, paid)\n"},
		{develop.StageStarted{Round: 1, Stage: develop.StageCoder}, "round 1: coder running\n"},
		{develop.StageStarted{Round: 1, Stage: develop.StageReviewer, Model: "gpt-6.2-sol"}, "round 1: reviewer running (gpt-6.2-sol)\n"},
		{develop.StageStarted{Round: 1, Stage: develop.StageCheck, Argv: argv}, "round 1: check \"make check\" running\n"},
		{develop.StageStarted{Round: 1, Stage: develop.StageFormat, Argv: argv}, "round 1: format \"make check\" running\n"},
		{develop.StageEnded{Round: 1, Stage: develop.StageCheck, Argv: argv, Elapsed: long}, "round 1: check \"make check\" passed (3m02s)\n"},
		{develop.StageEnded{Round: 1, Stage: develop.StageCheck, Argv: argv, Elapsed: long, Failed: true}, "round 1: check \"make check\" failed (3m02s)\n"},
		{develop.StageEnded{Round: 1, Stage: develop.StageFormat, Argv: argv}, ""},
		{develop.StageEnded{Round: 1, Stage: develop.StageFormat, Argv: argv, Failed: true}, "round 1: format \"make check\" failed (0s)\n"},
		{develop.StageEnded{Round: 1, Stage: develop.StageCoder}, ""},
		{develop.StageEnded{Round: 1, Stage: develop.StageCoder, Elapsed: 45 * time.Second, Failed: true}, "round 1: coder failed (45s)\n"},
		{develop.StageEnded{Round: 1, Stage: develop.StageReviewer}, ""},
		{develop.StageEnded{Round: 1, Stage: develop.StageReviewer, Elapsed: time.Second, Failed: true}, "round 1: reviewer failed (1s)\n"},
		{develop.Committed{Round: 1, Commit: "15eeafe0123456789"}, "round 1: committed 15eeafe\n"},
		{develop.Reviewed{Round: 1, Verdict: "APPROVE"}, "round 1: reviewer APPROVE, 0 findings\n"},
		{develop.Reviewed{Round: 1, Verdict: "BLOCKED", Findings: 1}, "round 1: reviewer BLOCKED, 1 finding\n"},
		{develop.Reviewed{Round: 1, Verdict: "BLOCKED", Findings: 2}, "round 1: reviewer BLOCKED, 2 findings\n"},
		// Nothing a terminal would act on.
		{develop.StageStarted{Round: 1, Stage: develop.StageCheck, Argv: []string{"echo", "\x1b[2J\r\n\u202e"}},
			`round 1: check "echo \x1b[2J\r\n\u202e" running` + "\n"},
	} {
		if got := progressLine(tt.event); got != tt.want {
			t.Errorf("%#v: %q, want %q", tt.event, got, tt.want)
		}
	}
}

func TestElapsed(t *testing.T) {
	for _, tt := range []struct {
		d    time.Duration
		want string
	}{
		{0, "0s"},
		{45 * time.Second, "45s"},
		{59600 * time.Millisecond, "1m00s"},
		{3*time.Minute + 2*time.Second, "3m02s"},
		{time.Hour + 2*time.Minute + 3*time.Second, "1h02m03s"},
	} {
		if got := elapsed(tt.d); got != tt.want {
			t.Errorf("%s: %q, want %q", tt.d, got, tt.want)
		}
	}
}

func TestProgressStillRunning(t *testing.T) {
	old := progressInterval
	t.Cleanup(func() { progressInterval = old })
	progressInterval = 10 * time.Millisecond
	var out lockedBuffer
	p := newProgressPrinter(&out)
	defer p.close()
	argv := []string{"make", "check"}
	p.event(develop.StageStarted{Round: 1, Stage: develop.StageCheck, Argv: argv})
	const still = `round 1: check "make check" still running (`
	for end := time.Now().Add(10 * time.Second); !strings.Contains(out.String(), still); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("no line: %q", out.String())
		}
	}
	p.event(develop.StageEnded{Round: 1, Stage: develop.StageCheck, Argv: argv})
	// Once this is written, so was the end.
	p.announce(delivery.Begun{Worktree: "w", Journal: "j"})
	before := out.String()
	time.Sleep(10 * progressInterval)
	if after := out.String(); after != before {
		t.Errorf("written after the end: %q", strings.TrimPrefix(after, before))
	}
}

func TestProgressNeverStalls(t *testing.T) {
	w := stuckWriter{make(chan struct{})}
	p := newProgressPrinter(w)
	t.Cleanup(func() {
		close(w.release)
		<-p.done
	})
	began := time.Now()
	for range progressBuffer + 100 {
		p.event(develop.Committed{Round: 1, Commit: "15eeafe"})
	}
	if took := time.Since(began); took >= progressWait {
		t.Errorf("sending took %s", took)
	}
	began = time.Now()
	if p.close() {
		t.Error("close says that a stuck printer ended")
	}
	if took := time.Since(began); took > progressWait+5*time.Second {
		t.Errorf("close took %s", took)
	}
	p.event(develop.Committed{Round: 1}) // After close: dropped.
}

func TestProgressWriteErrors(t *testing.T) {
	p := newProgressPrinter(failingWriter{})
	p.event(develop.StageStarted{Round: 1, Stage: develop.StageCoder})
	p.announce(delivery.Begun{Worktree: "w", Journal: "j", MaxUSD: 1})
	p.event(develop.Reviewed{Round: 1, Verdict: "APPROVE"})
	p.close()
	select {
	case <-p.done:
	default:
		t.Error("the printer did not end")
	}
}
