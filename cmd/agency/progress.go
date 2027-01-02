package main

// The printer of the progress of a `develop start` or `resume`. It writes to
// stderr from its own goroutine, so that a slow or closed terminal never stalls
// or fails a run: what cannot be queued is dropped, and write errors are
// ignored.

import (
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rustyeddy/agency/internal/delivery"
	"github.com/rustyeddy/agency/internal/develop"
)

// progressInterval is how often a long stage says that it is still running. A
// variable for tests.
var progressInterval = time.Minute

const (
	progressBuffer = 256
	// progressWait bounds waiting for what was queued to be written.
	progressWait = time.Second
)

// progressItem is an event or a fixed text.
type progressItem struct {
	event   develop.Event
	text    string
	at      time.Time     // When it was sent.
	written chan struct{} // Closed once the item was written; may be nil.
}

type progressPrinter struct {
	w        io.Writer
	interval time.Duration
	items    chan progressItem
	done     chan struct{} // Closed when the goroutine has ended.

	abandoned atomic.Bool // Set when close gave up: nothing more is written.

	mu     sync.Mutex // Guards closed and the closing of items.
	closed bool
}

// newProgressPrinter starts a printer on w, which only it writes until close.
func newProgressPrinter(w io.Writer) *progressPrinter {
	p := &progressPrinter{w: w, interval: progressInterval,
		items: make(chan progressItem, progressBuffer), done: make(chan struct{})}
	go p.run()
	return p
}

// send queues an item, or drops it if the queue is full or closed. It never
// blocks, and reports whether the item was queued.
func (p *progressPrinter) send(item progressItem) bool {
	item.at = time.Now()
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return false
	}
	select {
	case p.items <- item:
		return true
	default:
		return false
	}
}

// event queues an event. It may be called from any goroutine.
func (p *progressPrinter) event(e develop.Event) { p.send(progressItem{event: e}) }

// announce says where a run keeps its work, and waits a while for that to be
// written, so that it is said before the work starts.
func (p *progressPrinter) announce(b delivery.Begun) {
	var text strings.Builder
	announce(&text, b.Worktree, b.Journal, b.MaxUSD)
	written := make(chan struct{})
	if !p.send(progressItem{text: text.String(), written: written}) {
		return
	}
	select {
	case <-written:
	case <-time.After(progressWait):
	}
}

// close stops the printer, waiting a while for what was queued to be written. It
// reports whether the printer ended, so that w is free for others. If not, what
// is still queued is dropped.
func (p *progressPrinter) close() bool {
	p.mu.Lock()
	if !p.closed {
		p.closed = true
		close(p.items)
	}
	p.mu.Unlock()
	select {
	case <-p.done:
		return true
	case <-time.After(progressWait):
		p.abandoned.Store(true)
		return false
	}
}

// boundedWriter waits only a while for each write to w, and ignores its errors.
// A write that takes longer is left behind.
type boundedWriter struct {
	w     io.Writer
	stuck bool // Set once a write was left behind.
}

func (b *boundedWriter) Write(p []byte) (int, error) {
	text, written := string(p), make(chan struct{})
	go func() {
		defer close(written)
		_, _ = io.WriteString(b.w, text)
	}()
	select {
	case <-written:
	case <-time.After(progressWait):
		b.stuck = true
	}
	return len(p), nil
}

func (p *progressPrinter) run() {
	defer close(p.done)
	var (
		ticker *time.Ticker
		tick   <-chan time.Time // Nil while no stage is open.
		open   develop.StageStarted
		began  time.Time
	)
	stop := func() {
		if ticker != nil {
			ticker.Stop()
			ticker, tick = nil, nil
		}
	}
	defer stop()
	for {
		select {
		case item, ok := <-p.items:
			if !ok {
				return
			}
			switch e := item.event.(type) {
			case develop.StageStarted:
				stop()
				open, began = e, item.at
				ticker = time.NewTicker(p.interval)
				tick = ticker.C
			case develop.StageEnded:
				stop()
			}
			text := item.text
			if item.event != nil {
				text = progressLine(item.event)
			}
			if text != "" && !p.abandoned.Load() {
				_, _ = io.WriteString(p.w, text)
			}
			if item.written != nil {
				close(item.written)
			}
		case <-tick:
			if p.abandoned.Load() {
				continue
			}
			_, _ = fmt.Fprintf(p.w, "%s: %s still running (%s)\n",
				roundName(open.Round), stageName(open.Stage, open.Argv), elapsed(time.Since(began)))
		}
	}
}

// stageName names a stage, with its command if it is one; the command is quoted,
// so that nothing in it is acted on by a terminal.
func stageName(stage develop.Stage, argv []string) string {
	if stage == develop.StageCheck || stage == develop.StageFormat {
		return fmt.Sprintf("%s %q", stage, strings.Join(argv, " "))
	}
	return string(stage)
}

// roundName starts the lines of a round; round 0 is that of a recheck.
func roundName(round int) string {
	if round == 0 {
		return "recheck"
	}
	return fmt.Sprintf("round %d", round)
}

// progressLine is the line of an event, or empty if it has none.
func progressLine(event develop.Event) string {
	switch e := event.(type) {
	case develop.StageStarted:
		note := ""
		if e.Model != "" {
			note = " (" + e.Model + ")"
			if e.Paid {
				note = " (" + e.Model + ", paid)"
			}
		}
		return fmt.Sprintf("%s: %s running%s\n", roundName(e.Round), stageName(e.Stage, e.Argv), note)
	case develop.StageEnded:
		result := "failed"
		switch {
		case e.Stage == develop.StageCheck && !e.Failed:
			result = "passed"
		case !e.Failed:
			return ""
		}
		return fmt.Sprintf("%s: %s %s (%s)\n", roundName(e.Round), stageName(e.Stage, e.Argv), result, elapsed(e.Elapsed))
	case develop.Committed:
		return fmt.Sprintf("round %d: committed %.7s\n", e.Round, e.Commit)
	case develop.Reviewed:
		plural := "s"
		if e.Findings == 1 {
			plural = ""
		}
		return fmt.Sprintf("round %d: reviewer %s, %d finding%s\n", e.Round, e.Verdict, e.Findings, plural)
	}
	return ""
}

// elapsed is d to the second, as 45s, 3m02s or 1h02m03s.
func elapsed(d time.Duration) string {
	s := int64(d.Round(time.Second) / time.Second)
	switch {
	case s >= 3600:
		return fmt.Sprintf("%dh%02dm%02ds", s/3600, s/60%60, s%60)
	case s >= 60:
		return fmt.Sprintf("%dm%02ds", s/60, s%60)
	}
	return fmt.Sprintf("%ds", s)
}
