package engine_test

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rustyeddy/agency/engine"
)

// deadline returns a context that bounds every wait in a test.
func deadline(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func receive[T any](t *testing.T, ctx context.Context, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-ctx.Done():
		t.Fatalf("waiting: %v", ctx.Err())
		panic("unreachable")
	}
}

func newDispatcher(t *testing.T, capacity int) *engine.Dispatcher {
	t.Helper()
	d, err := engine.NewDispatcher(capacity)
	if err != nil {
		t.Fatalf("NewDispatcher: %v", err)
	}
	return d
}

func subscribe(t *testing.T, d *engine.Dispatcher, target string, h engine.Handler) {
	t.Helper()
	if err := d.Subscribe(target, h); err != nil {
		t.Fatalf("Subscribe %q: %v", target, err)
	}
}

// runDispatcher runs d until the returned function is called, which cancels
// Run and returns its report.
func runDispatcher(t *testing.T, ctx context.Context, d *engine.Dispatcher) func() engine.DispatchReport {
	t.Helper()
	runCtx, cancel := context.WithCancel(ctx)
	t.Cleanup(cancel)
	type result struct {
		report engine.DispatchReport
		err    error
	}
	done := make(chan result, 1)
	go func() {
		report, err := d.Run(runCtx)
		done <- result{report, err}
	}()
	receive(t, ctx, d.Ready())
	return func() engine.DispatchReport {
		t.Helper()
		cancel()
		r := receive(t, ctx, done)
		if r.err != nil {
			t.Fatalf("Run: %v", r.err)
		}
		return r.report
	}
}

func message(id, target string) engine.Event {
	return engine.Event{ID: id, Target: target}
}

func emit(t *testing.T, ctx context.Context, d *engine.Dispatcher, e engine.Event) {
	t.Helper()
	if err := d.Emit(ctx, e); err != nil {
		t.Fatalf("Emit %q: %v", e.ID, err)
	}
}

// waitingContext closes waiting when Done is first called. Emit calls Done only
// when it is about to wait for room, so this shows that a producer is blocked.
type waitingContext struct {
	context.Context
	once    sync.Once
	waiting chan struct{}
}

func (c *waitingContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.waiting) })
	return c.Context.Done()
}

// emitBlocked starts an Emit, waits until it blocks on a full queue and returns
// the channel that receives its result.
func emitBlocked(t *testing.T, ctx context.Context, d *engine.Dispatcher, e engine.Event) <-chan error {
	t.Helper()
	wc := &waitingContext{Context: ctx, waiting: make(chan struct{})}
	result := make(chan error, 1)
	go func() { result <- d.Emit(wc, e) }()
	select {
	case <-wc.waiting:
	case err := <-result:
		t.Fatalf("Emit %q returned without blocking: %v", e.ID, err)
	case <-ctx.Done():
		t.Fatalf("waiting: %v", ctx.Err())
	}
	return result
}

// gate is a handler that announces each event and then holds it until released.
type gate struct {
	started chan engine.Event
	release chan struct{}
}

func newGate() *gate {
	return &gate{started: make(chan engine.Event, 100), release: make(chan struct{})}
}

func (g *gate) handle(ctx context.Context, e engine.Event) error {
	g.started <- e
	select {
	case <-g.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (g *gate) finish(t *testing.T, ctx context.Context) {
	t.Helper()
	select {
	case g.release <- struct{}{}:
	case <-ctx.Done():
		t.Fatalf("releasing: %v", ctx.Err())
	}
}

func ignore(context.Context, engine.Event) error { return nil }

func TestDispatcherArgumentsAndLifecycle(t *testing.T) {
	ctx := deadline(t)
	for _, capacity := range []int{0, -1} {
		if d, err := engine.NewDispatcher(capacity); err == nil || d != nil {
			t.Errorf("NewDispatcher(%d) = %v, %v", capacity, d, err)
		}
	}

	d := newDispatcher(t, 1)
	if err := d.Subscribe("", ignore); err == nil {
		t.Error("empty target accepted")
	}
	if err := d.Subscribe("a", nil); err == nil {
		t.Error("nil handler accepted")
	}
	subscribe(t, d, "a", ignore)
	if err := d.Subscribe("a", ignore); err == nil {
		t.Error("duplicate target accepted")
	}
	if err := d.Emit(ctx, message("1", "a")); !errors.Is(err, engine.ErrDispatcherNotRunning) {
		t.Errorf("Emit before Run: %v", err)
	}
	select {
	case <-d.Ready():
		t.Error("ready before Run")
	default:
	}

	stop := runDispatcher(t, ctx, d)
	if err := d.Subscribe("b", ignore); err == nil {
		t.Error("late subscription accepted")
	}
	for _, target := range []string{"", "nobody"} {
		if err := d.Emit(ctx, message("1", target)); !errors.Is(err, engine.ErrUnknownTarget) {
			t.Errorf("Emit to %q: %v", target, err)
		}
	}
	if _, err := d.Run(ctx); err == nil {
		t.Error("concurrent Run accepted")
	}

	stop()
	if err := d.Emit(ctx, message("1", "a")); !errors.Is(err, engine.ErrDispatcherStopped) {
		t.Errorf("Emit after shutdown: %v", err)
	}
	if _, err := d.Run(ctx); err == nil {
		t.Error("repeated Run accepted")
	}
}

func TestDispatcherOrdersEachTarget(t *testing.T) {
	ctx := deadline(t)
	d := newDispatcher(t, 10)

	var active atomic.Int32
	g := newGate()
	subscribe(t, d, "a", func(ctx context.Context, e engine.Event) error {
		if n := active.Add(1); n != 1 {
			t.Errorf("%d concurrent calls for one target", n)
		}
		defer active.Add(-1)
		return g.handle(ctx, e)
	})
	other := make(chan string, 1)
	subscribe(t, d, "b", func(_ context.Context, e engine.Event) error {
		other <- e.ID
		return nil
	})
	stop := runDispatcher(t, ctx, d)

	want := []string{"5", "3", "1", "4", "2"}
	for i, id := range want {
		e := message(id, "a")
		e.Timestamp = time.Unix(int64(len(want)-i), 0)
		emit(t, ctx, d, e)
	}
	got := []string{receive(t, ctx, g.started).ID}

	// The first call for a is blocked; b still makes progress.
	emit(t, ctx, d, message("b1", "b"))
	if id := receive(t, ctx, other); id != "b1" {
		t.Errorf("b handled %q", id)
	}

	for len(got) < len(want) {
		g.finish(t, ctx)
		got = append(got, receive(t, ctx, g.started).ID)
	}
	g.finish(t, ctx)
	if !slices.Equal(got, want) {
		t.Errorf("order = %v, want %v", got, want)
	}
	if report := stop(); len(report.Failures) != 0 || len(report.Undelivered) != 0 {
		t.Errorf("report = %+v", report)
	}
}

func TestDispatcherDrivesMachine(t *testing.T) {
	ctx := deadline(t)
	def := define(t,
		engine.Transition[data]{From: "idle", Event: "start", To: "running"},
		engine.Transition[data]{From: "running", Event: "finish", To: "done"},
	)
	m := def.New("idle", initial())

	d := newDispatcher(t, 2)
	states := make(chan engine.State, 2)
	subscribe(t, d, "job", func(_ context.Context, e engine.Event) error {
		decision, err := m.Decide(e, m.Snapshot().Revision)
		if err != nil {
			return err
		}
		if err := m.Commit(decision); err != nil {
			return err
		}
		states <- m.Snapshot().State
		return nil
	})
	stop := runDispatcher(t, ctx, d)

	emit(t, ctx, d, engine.Event{ID: "1", Type: "start", Target: "job"})
	emit(t, ctx, d, engine.Event{ID: "2", Type: "finish", Target: "job"})
	for _, want := range []engine.State{"running", "done"} {
		if got := receive(t, ctx, states); got != want {
			t.Errorf("state = %q, want %q", got, want)
		}
	}
	if report := stop(); len(report.Failures) != 0 {
		t.Errorf("failures = %+v", report.Failures)
	}
}

func TestDispatcherQueueCapacity(t *testing.T) {
	ctx := deadline(t)
	d := newDispatcher(t, 2)
	g := newGate()
	subscribe(t, d, "a", g.handle)
	stop := runDispatcher(t, ctx, d)

	emit(t, ctx, d, message("1", "a"))
	receive(t, ctx, g.started)
	// Two events wait behind the one in flight, and Emit returns for both.
	emit(t, ctx, d, message("2", "a"))
	emit(t, ctx, d, message("3", "a"))

	fourth := emitBlocked(t, ctx, d, message("4", "a"))
	cancelCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	cancelled := emitBlocked(t, cancelCtx, d, message("cancelled", "a"))
	cancel()
	if err := receive(t, ctx, cancelled); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled Emit: %v", err)
	}
	select {
	case err := <-fourth:
		t.Fatalf("Emit returned with the queue full: %v", err)
	default:
	}

	g.finish(t, ctx)
	if err := receive(t, ctx, fourth); err != nil {
		t.Fatalf("blocked Emit: %v", err)
	}
	var got []string
	for range 3 {
		got = append(got, receive(t, ctx, g.started).ID)
		g.finish(t, ctx)
	}
	// Nothing from the cancelled producer precedes a later event.
	emit(t, ctx, d, message("last", "a"))
	got = append(got, receive(t, ctx, g.started).ID)
	g.finish(t, ctx)

	if want := []string{"2", "3", "4", "last"}; !slices.Equal(got, want) {
		t.Errorf("delivered %v, want %v", got, want)
	}
	if report := stop(); len(report.Undelivered) != 0 {
		t.Errorf("undelivered = %v", report.Undelivered)
	}
}

func TestDispatcherCopiesPayload(t *testing.T) {
	ctx := deadline(t)
	d := newDispatcher(t, 1)
	g := newGate()
	subscribe(t, d, "a", g.handle)
	stop := runDispatcher(t, ctx, d)

	emit(t, ctx, d, message("1", "a"))
	receive(t, ctx, g.started)

	buf := []byte(`{"n":1}`)
	e := message("2", "a")
	e.Data = buf
	emit(t, ctx, d, e)
	copy(buf, `{"n":9}`)

	g.finish(t, ctx)
	if got := string(receive(t, ctx, g.started).Data); got != `{"n":1}` {
		t.Errorf("data = %s", got)
	}
	g.finish(t, ctx)
	stop()
}

func TestDispatcherHandlerFailure(t *testing.T) {
	ctx := deadline(t)
	d := newDispatcher(t, 1)
	boom := errors.New("boom")
	g := newGate()
	subscribe(t, d, "a", func(ctx context.Context, e engine.Event) error {
		if err := g.handle(ctx, e); err != nil {
			return err
		}
		return boom
	})
	other := make(chan string, 1)
	subscribe(t, d, "b", func(_ context.Context, e engine.Event) error {
		other <- e.ID
		return nil
	})
	stop := runDispatcher(t, ctx, d)

	emit(t, ctx, d, message("a1", "a"))
	receive(t, ctx, g.started)
	emit(t, ctx, d, message("a2", "a"))
	blocked := []<-chan error{
		emitBlocked(t, ctx, d, message("a3", "a")),
		emitBlocked(t, ctx, d, message("a4", "a")),
	}

	g.finish(t, ctx)
	for _, result := range blocked {
		if err := receive(t, ctx, result); !errors.Is(err, engine.ErrTargetFailed) {
			t.Errorf("blocked Emit: %v", err)
		}
	}
	if err := d.Emit(ctx, message("a5", "a")); !errors.Is(err, engine.ErrTargetFailed) {
		t.Errorf("Emit to failed target: %v", err)
	}
	emit(t, ctx, d, message("b1", "b"))
	receive(t, ctx, other)

	report := stop()
	failure := report.Failures["a"]
	if len(report.Failures) != 1 || failure.EventID != "a1" || !errors.Is(failure.Err, boom) {
		t.Errorf("failures = %+v", report.Failures)
	}
	if len(report.Undelivered) != 1 || report.Undelivered["a"] != 1 {
		t.Errorf("undelivered = %v", report.Undelivered)
	}
	if n := len(g.started); n != 0 {
		t.Errorf("%d events delivered after the failure", n)
	}
}

func TestDispatcherShutdown(t *testing.T) {
	ctx := deadline(t)
	d := newDispatcher(t, 2)
	g := newGate()
	subscribe(t, d, "a", g.handle) // returns ctx.Err on shutdown
	stop := runDispatcher(t, ctx, d)

	emit(t, ctx, d, message("1", "a"))
	receive(t, ctx, g.started)
	emit(t, ctx, d, message("2", "a"))
	emit(t, ctx, d, message("3", "a"))
	blocked := []<-chan error{
		emitBlocked(t, ctx, d, message("4", "a")),
		emitBlocked(t, ctx, d, message("5", "a")),
	}

	report := stop()
	for _, result := range blocked {
		if err := receive(t, ctx, result); !errors.Is(err, engine.ErrDispatcherStopped) {
			t.Errorf("blocked Emit: %v", err)
		}
	}
	if err := d.Emit(ctx, message("6", "a")); !errors.Is(err, engine.ErrDispatcherStopped) {
		t.Errorf("Emit after shutdown: %v", err)
	}
	if len(report.Failures) != 0 {
		t.Errorf("failures = %+v", report.Failures)
	}
	if len(report.Undelivered) != 1 || report.Undelivered["a"] != 2 {
		t.Errorf("undelivered = %v", report.Undelivered)
	}
	if n := len(g.started); n != 0 {
		t.Errorf("%d events delivered after shutdown", n)
	}
}

// cancelledAfterCheck passes its first Err check and reports cancellation from
// then on, like a context cancelled while the payload is being copied.
type cancelledAfterCheck struct {
	context.Context
	checks atomic.Int32
}

func (c *cancelledAfterCheck) Err() error {
	if c.checks.Add(1) == 1 {
		return nil
	}
	return context.Canceled
}

func TestDispatcherCancelledDuringAdmission(t *testing.T) {
	ctx := deadline(t)
	d := newDispatcher(t, 1)
	handled := make(chan string, 2)
	subscribe(t, d, "a", func(_ context.Context, e engine.Event) error {
		handled <- e.ID
		return nil
	})
	stop := runDispatcher(t, ctx, d)

	err := d.Emit(&cancelledAfterCheck{Context: ctx}, message("cancelled", "a"))
	if !errors.Is(err, context.Canceled) {
		t.Errorf("Emit: %v", err)
	}
	emit(t, ctx, d, message("next", "a"))
	if id := receive(t, ctx, handled); id != "next" {
		t.Errorf("handled %q", id)
	}
	if report := stop(); len(report.Undelivered) != 0 {
		t.Errorf("undelivered = %v", report.Undelivered)
	}
}

func TestDispatcherRunWithCancelledContext(t *testing.T) {
	d := newDispatcher(t, 1)
	subscribe(t, d, "a", ignore)
	ctx, cancel := context.WithCancel(deadline(t))
	cancel()
	if _, err := d.Run(ctx); err != nil {
		t.Fatalf("Run: %v", err)
	}
	select {
	case <-d.Ready():
		t.Error("ready although admission never opened")
	default:
	}
}

// A context that can never be cancelled has a nil Done channel, which must not
// be taken to mean that Run was never called. Run cannot return here, so its
// goroutines last until the test binary exits.
func TestDispatcherRunWithNoncancelableContext(t *testing.T) {
	ctx := deadline(t)
	d := newDispatcher(t, 1)
	handled := make(chan string, 1)
	subscribe(t, d, "a", func(_ context.Context, e engine.Event) error {
		handled <- e.ID
		return nil
	})
	go func() {
		report, err := d.Run(context.Background())
		t.Errorf("Run returned: %+v, %v", report, err)
	}()
	receive(t, ctx, d.Ready())

	emit(t, ctx, d, message("1", "a"))
	if id := receive(t, ctx, handled); id != "1" {
		t.Errorf("handled %q", id)
	}
	if err := d.Subscribe("b", ignore); err == nil {
		t.Error("late subscription accepted")
	}
	if _, err := d.Run(ctx); err == nil {
		t.Error("concurrent Run accepted")
	}
}

// observedContext announces the first Err check made after it is armed.
type observedContext struct {
	context.Context
	armed   atomic.Bool
	checked chan struct{}
}

func (c *observedContext) Err() error {
	err := c.Context.Err()
	if c.armed.CompareAndSwap(true, false) {
		close(c.checked)
	}
	return err
}

// heldContext blocks in Err, which Emit calls with the dispatcher's lock held.
type heldContext struct {
	context.Context
	once          sync.Once
	held, release chan struct{}
}

func (c *heldContext) Err() error {
	c.once.Do(func() {
		close(c.held)
		<-c.release
	})
	return c.Context.Err()
}

func TestDispatcherKeepsFailureFromBeforeShutdown(t *testing.T) {
	ctx := deadline(t)
	cancelCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	runCtx := &observedContext{Context: cancelCtx, checked: make(chan struct{})}

	d := newDispatcher(t, 1)
	boom := errors.New("boom")
	g := newGate()
	subscribe(t, d, "a", func(ctx context.Context, e engine.Event) error {
		if err := g.handle(ctx, e); err != nil {
			return err
		}
		return boom
	})
	subscribe(t, d, "b", ignore)

	done := make(chan engine.DispatchReport, 1)
	go func() {
		report, err := d.Run(runCtx)
		if err != nil {
			t.Errorf("Run: %v", err)
		}
		done <- report
	}()
	receive(t, ctx, d.Ready())
	emit(t, ctx, d, message("a1", "a"))
	receive(t, ctx, g.started)

	// Hold the lock with an emission to b while a's handler fails.
	held := &heldContext{Context: ctx, held: make(chan struct{}), release: make(chan struct{})}
	result := make(chan error, 1)
	go func() { result <- d.Emit(held, message("b1", "b")) }()
	receive(t, ctx, held.held)
	runCtx.armed.Store(true)
	g.finish(t, ctx)
	receive(t, ctx, runCtx.checked)
	cancel()
	close(held.release)

	if err := receive(t, ctx, result); !errors.Is(err, engine.ErrDispatcherStopped) {
		t.Errorf("Emit during shutdown: %v", err)
	}
	report := receive(t, ctx, done)
	if failure := report.Failures["a"]; failure.EventID != "a1" || !errors.Is(failure.Err, boom) {
		t.Errorf("failures = %+v", report.Failures)
	}
}

func TestDispatcherConcurrentShutdown(t *testing.T) {
	ctx := deadline(t)
	d := newDispatcher(t, 2)
	targets := []string{"a", "b", "c"}

	var total atomic.Int32
	enough := make(chan struct{})
	var accepted, invoked [3]atomic.Int32
	for i, target := range targets {
		subscribe(t, d, target, func(context.Context, engine.Event) error {
			invoked[i].Add(1)
			if total.Add(1) == 100 {
				close(enough)
			}
			return nil
		})
	}
	stop := runDispatcher(t, ctx, d)

	var producers sync.WaitGroup
	for range 4 {
		for i, target := range targets {
			producers.Go(func() {
				for {
					if err := d.Emit(ctx, message("1", target)); err != nil {
						if !errors.Is(err, engine.ErrDispatcherStopped) {
							t.Errorf("Emit: %v", err)
						}
						return
					}
					accepted[i].Add(1)
				}
			})
		}
	}
	receive(t, ctx, enough)
	report := stop()
	producers.Wait()

	for i, target := range targets {
		if got, want := report.Undelivered[target], int(accepted[i].Load()-invoked[i].Load()); got != want {
			t.Errorf("undelivered[%q] = %d, want %d", target, got, want)
		}
	}
}
