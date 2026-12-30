//go:build unix

package internal

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rustyeddy/agency/engine"
	"github.com/rustyeddy/agency/engine/durable"
)

var topicTestPins = PullPins{Digest: "d", RunID: "run", Repo: "acme/tiny", BaseBranch: "main", Base: "b",
	Branch: "agency/x", Commit: "c", Title: "t", Body: "body", Issue: 7}

// pulls is a fake GitHub: open is the number of the matching pull request there,
// 0 if none. Create makes lands the open one, if set, then gives reply and
// create.
type pulls struct {
	open, lands, reply      int
	preflight, find, create error
	register                error
	recordThenFail          bool
	crash                   bool          // Create panics, as a process that dies.
	cancel                  func()        // If set, Create calls it.
	entered, release        chan struct{} // If set, Create waits between them.

	creates int
	reads   []int // The numbers given to Register.
	records []int
}

func (p *pulls) Preflight(context.Context, PullPins) error { return p.preflight }

func (p *pulls) Find(context.Context, PullPins) (int, error) { return p.open, p.find }

func (p *pulls) Create(context.Context, PullPins) (int, error) {
	p.creates++
	if p.entered != nil {
		p.entered <- struct{}{}
		<-p.release
	}
	if p.lands > 0 {
		p.open = p.lands
	}
	if p.crash {
		panic("crash")
	}
	if p.cancel != nil {
		p.cancel()
	}
	return p.reply, p.create
}

func (p *pulls) Register(_ context.Context, _ PullPins, number int) error {
	p.reads = append(p.reads, number)
	if p.register != nil {
		return p.register
	}
	if !slices.Contains(p.records, number) {
		p.records = append(p.records, number)
	}
	if p.recordThenFail {
		p.recordThenFail = false
		return errors.New("crash after the record")
	}
	return nil
}

func openPulls(t *testing.T, store *durable.Store, h PullHost) *Pull {
	t.Helper()
	w, err := OpenPull(PullConfig{Store: store, Instance: "pr-1", Pins: topicTestPins, Host: h})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { w.Close() })
	return w
}

// publishPulls opens, publishes and closes.
func publishPulls(t *testing.T, store *durable.Store, h PullHost) (PullOutcome, error) {
	t.Helper()
	w := openPulls(t, store, h)
	defer w.Close()
	return w.Publish(t.Context())
}

func TestPull(t *testing.T) {
	store, h := topicTestNewStore(t), &pulls{reply: 3, lands: 3}
	w := openPulls(t, store, h)
	out, err := w.Publish(t.Context())
	if err != nil || out != (PullOutcome{State: PullRecorded, Number: 3, Opened: true}) {
		t.Fatalf("%+v, %v", out, err)
	}
	want := PullOutcome{State: PullRecorded, Number: 3}
	if out, err = w.Publish(t.Context()); err != nil || out != want {
		t.Fatalf("again: %+v, %v", out, err)
	}
	w.Close()
	if out, err = publishPulls(t, store, h); err != nil || out != want {
		t.Fatalf("reopened: %+v, %v", out, err)
	}
	if h.creates != 1 || !slices.Equal(h.reads, []int{3}) {
		t.Errorf("%d creates, reads %v", h.creates, h.reads)
	}
}

func TestPullExisting(t *testing.T) {
	store, h := topicTestNewStore(t), &pulls{open: 5}
	for range 2 {
		out, err := publishPulls(t, store, h)
		if err != nil || out != (PullOutcome{State: PullExisting, Number: 5}) {
			t.Fatalf("%+v, %v", out, err)
		}
	}
	if h.creates != 0 || len(h.reads) != 0 {
		t.Errorf("%d creates, reads %v", h.creates, h.reads)
	}
}

func TestPullRefused(t *testing.T) {
	for name, h := range map[string]*pulls{
		"preflight": {preflight: errors.New("no")},
		"find":      {find: errors.New("no")},
	} {
		t.Run(name, func(t *testing.T) {
			store := topicTestNewStore(t)
			out, err := publishPulls(t, store, h)
			if err != nil || out.State != PublicationApproved || out.Refused != "no" || h.creates != 0 {
				t.Fatalf("%+v, %v, %d creates", out, err, h.creates)
			}
			*h = pulls{reply: 3}
			if out, err = publishPulls(t, store, h); err != nil || !out.Opened || out.Refused != "" || h.creates != 1 {
				t.Errorf("%+v, %v, %d creates", out, err, h.creates)
			}
		})
	}
}

// A saved create that did not begin is carried out once.
func TestPullReopenPending(t *testing.T) {
	store, h := topicTestNewStore(t), &pulls{reply: 3}
	w := openPulls(t, store, h)
	err := w.runner.Submit(t.Context(), engine.Event{ID: "1", Type: eventPull, Source: "host", Target: "pr-1", Data: []byte("{}")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.runner.Step(t.Context()); err != nil {
		t.Fatal(err)
	}
	if a := w.runner.Status().Actions; len(a) != 1 || a[0].Started || h.creates != 0 {
		t.Fatalf("%+v", a)
	}
	w.Close()
	for range 2 {
		if _, err := publishPulls(t, store, h); err != nil {
			t.Fatal(err)
		}
	}
	if h.creates != 1 || len(h.reads) != 1 {
		t.Errorf("%d creates, reads %v", h.creates, h.reads)
	}
}

// A started create is never sent again, however little is known of it.
func TestPullStartedCreate(t *testing.T) {
	for name, first := range map[string]pulls{
		"crash":         {crash: true},
		"lost response": {create: errors.New("connection lost")},
		"no number":     {},
	} {
		t.Run(name, func(t *testing.T) {
			store, h := topicTestNewStore(t), &first
			func() {
				defer func() { _ = recover() }()
				_, err := publishPulls(t, store, h)
				if !errors.Is(err, errUncertain) || h.create != nil && !errors.Is(err, h.create) {
					t.Errorf("%v", err)
				}
			}()
			h.crash = false
			for range 2 {
				_, err := publishPulls(t, store, h)
				if !errors.Is(err, durable.ErrAmbiguousOutcome) || !errors.Is(err, errUncertain) ||
					!strings.Contains(err.Error(), "will not be sent again") || h.creates != 1 {
					t.Fatalf("%v, %d creates", err, h.creates)
				}
			}
			// It appears after all, or the operator opens it.
			h.open = 3
			out, err := publishPulls(t, store, h)
			if err != nil || out != (PullOutcome{State: PullExisting, Number: 3, Found: true}) {
				t.Fatalf("%+v, %v", out, err)
			}
			out, err = publishPulls(t, store, h)
			if err != nil || out != (PullOutcome{State: PullExisting, Number: 3}) || h.creates != 1 || len(h.reads) != 0 {
				t.Errorf("%+v, %v, %d creates, reads %v", out, err, h.creates, h.reads)
			}
		})
	}
}

func TestPullUnusableReplyWithAMatch(t *testing.T) {
	for name, h := range map[string]*pulls{
		"failed":    {lands: 3, create: errors.New("connection lost")},
		"no number": {lands: 3},
	} {
		t.Run(name, func(t *testing.T) {
			out, err := publishPulls(t, topicTestNewStore(t), h)
			if err != nil || out != (PullOutcome{State: PullExisting, Number: 3, Found: true}) || h.creates != 1 || len(h.reads) != 0 {
				t.Errorf("%+v, %v, %d creates, reads %v", out, err, h.creates, h.reads)
			}
		})
	}
}

func TestPullCancelledCreate(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	h := &pulls{create: errors.New("killed"), cancel: cancel}
	_, err := openPulls(t, topicTestNewStore(t), h).Publish(ctx)
	if !errors.Is(err, errUncertain) || !errors.Is(err, context.Canceled) {
		t.Errorf("%v", err)
	}
}

// The number is saved before the readback, which is retried from it.
func TestPullReadbackFails(t *testing.T) {
	store, h := topicTestNewStore(t), &pulls{reply: 3, lands: 3, register: errors.New("no answer")}
	for range 2 {
		if _, err := publishPulls(t, store, h); !errors.Is(err, h.register) {
			t.Fatal(err)
		}
	}
	h.register, h.open = nil, 0
	out, err := publishPulls(t, store, h)
	if err != nil || out != (PullOutcome{State: PullRecorded, Number: 3, Opened: true}) {
		t.Fatalf("%+v, %v", out, err)
	}
	if h.creates != 1 || !slices.Equal(h.reads, []int{3, 3, 3}) {
		t.Errorf("%d creates, reads %v", h.creates, h.reads)
	}
}

func TestPullCrashAfterTheRecord(t *testing.T) {
	store, h := topicTestNewStore(t), &pulls{reply: 3, recordThenFail: true}
	if _, err := publishPulls(t, store, h); err == nil {
		t.Fatal("no error")
	}
	out, err := publishPulls(t, store, h)
	if err != nil || out.State != PullRecorded || h.creates != 1 || !slices.Equal(h.records, []int{3}) {
		t.Errorf("%+v, %v, %d creates, records %v", out, err, h.creates, h.records)
	}
}

// Of overlapping calls, only one is credited with the one create.
func TestPullOverlapping(t *testing.T) {
	store := topicTestNewStore(t)
	h := &pulls{reply: 3, entered: make(chan struct{}), release: make(chan struct{})}
	w := openPulls(t, store, h)
	if second, err := OpenPull(PullConfig{Store: store, Instance: "pr-1", Pins: topicTestPins, Host: h}); !errors.Is(err, durable.ErrLocked) {
		if err == nil {
			second.Close()
		}
		t.Fatalf("second open: %v", err)
	}
	opened := make(chan bool)
	publish := func() {
		out, err := w.Publish(t.Context())
		if err != nil || out.State != PullRecorded {
			t.Errorf("%+v, %v", out, err)
		}
		opened <- out.Opened
	}
	go publish()
	<-h.entered
	go publish()
	// Time for the second call to get as far as it can.
	time.Sleep(50 * time.Millisecond)
	close(h.release)
	if a, b := <-opened, <-opened; a == b || h.creates != 1 {
		t.Errorf("opened %t and %t, %d creates", a, b, h.creates)
	}
}

func TestPullOtherPins(t *testing.T) {
	store, h := topicTestNewStore(t), &pulls{}
	openPulls(t, store, h).Close()
	for name, change := range map[string]func(*PullPins){
		"digest": func(p *PullPins) { p.Digest = "e" },
		"run":    func(p *PullPins) { p.RunID = "other" },
		"repo":   func(p *PullPins) { p.Repo = "acme/other" },
		"ref":    func(p *PullPins) { p.BaseBranch = "trunk" },
		"base":   func(p *PullPins) { p.Base = "e" },
		"topic":  func(p *PullPins) { p.Branch = "agency/y" },
		"commit": func(p *PullPins) { p.Commit = "e" },
		"title":  func(p *PullPins) { p.Title = "u" },
		"body":   func(p *PullPins) { p.Body = "other" },
		"issue":  func(p *PullPins) { p.Issue = 8 },
	} {
		other := topicTestPins
		change(&other)
		if w, err := OpenPull(PullConfig{Store: store, Instance: "pr-1", Pins: other, Host: h}); err == nil {
			w.Close()
			t.Errorf("%s: opened", name)
		}
	}
	if h.creates != 0 {
		t.Error("created")
	}
}
