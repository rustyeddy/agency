# Event and state machine engines

**Go design proposal · December 27, 2026**

A connection attempt times out. Should we retry, give up, or ignore a timeout
from an earlier attempt? The timer service knows when the deadline passed.
Only the connection state machine knows which attempt is active and how many
retries remain.

That distinction gives us two independently useful components.

- The **event engine** accepts events from sources and delivers them to the
  handler registered for a target. An ordinary Go function can be a handler.
- The **state machine** uses the current state and an incoming event to select
  a transition. Its callback updates application data and describes the work
  to schedule.

**The transition table owns the destination state.** A callback can request
a connection, start a timer, or schedule an agent run. The executor performs
that work after the transition commits. A later event reports the outcome.

Start with public Go packages that run in memory inside the host process.
Applications can import the dispatcher or drive a machine directly. The
daemon uses the same packages. The Go excerpts are proposed interfaces.
See [SDK architecture](sdk-architecture.md), [ADR 0002](adr/0002-event-processing.md)
and the [durable workflow design](workflow-state-machine.md).

## 1. Follow one event through the system

```mermaid
flowchart TD
    S[Timer, network or file source] --> Q[Queue by target]
    Q --> D[Dispatch one event]
    D --> H[Application handler]
    D --> M[Machine handler]
    M --> T[Select transition and run callback]
    T --> C[Commit state, data and pending actions]
    C --> X[Execute actions]
    X -->|Result event| Q
```

A dispatch target identifies one running instance, such as `connection/17`.
An external resource can be shared by several instances. Its adapter must
coordinate conflicting operations separately. Instances can share a
definition. Each has its own state, application data,
timers and event order. A slow connection attempt should leave the dispatcher
free to handle a file change or another connection.

## 2. Events and messages

An event records a fact. An action requests work. For example,
`connection.open` is an action and `connection.established` is an event.
The envelope carries routing and history. Its payload carries the message
specific to the event type.

```go
type EventType string

type Event struct {
    ID        string
    Type      EventType
    Source    string
    Target    string
    Timestamp time.Time
    CauseID   string
    Data      json.RawMessage
}

type Action struct {
    Type string
    Data json.RawMessage
}

type ScheduledAction struct {
    ID, Target, CauseID string
    Action Action
}
```

The producer assigns a stable event ID and reuses it on redelivery.
`Timestamp` records occurrence time. The dispatcher orders events by queue
acceptance, since source clocks may disagree. `CauseID` can point to the
action or event that caused this one. It may be empty for an external input.

| Event type               | Source              | Message fields                                                  |
|--------------------------|---------------------|-----------------------------------------------------------------|
| `timer.expired`          | Timer service       | Timer name, generation, deadline                                |
| `packet.received`        | Network reader      | Protocol, local and remote endpoints, packet bytes or reference |
| `file.modified`          | File watcher        | Path, observed modification time, optional content digest       |
| `file.renamed`           | File watcher        | Old path and new path                                           |
| `connection.established` | Connection executor | Attempt generation and connection reference                     |
| `process.exited`         | Process supervisor  | Run ID, exit code, output reference                             |
| `agent.completed`        | Agent executor      | Run ID, result reference, usage                                 |

Decode and validate each payload against its registered message type before
evaluating guards. Treat accepted payloads as immutable. Copy mutable byte
buffers at ingress so a network reader can safely reuse its buffer. Use
artifact references for large outputs. A packet adapter can also translate
raw traffic into higher-level protocol events before queueing.

## 3. Event engine API

> **Implemented:** the [`engine`](../engine/dispatcher.go) package provides this
> in-memory dispatcher. See [ADR 0005](adr/0005-event-dispatcher.md). It
> delivers events and does not execute actions.

```go
type Handler func(context.Context, Event) error

type DeliveryFailure struct {
    EventID string
    Err     error
}

type DispatchReport struct {
    Failures    map[string]DeliveryFailure
    Undelivered map[string]int
}

func NewDispatcher(queueCapacity int) (*Dispatcher, error)
func (d *Dispatcher) Subscribe(target string, handler Handler) error
func (d *Dispatcher) Ready() <-chan struct{}
func (d *Dispatcher) Emit(ctx context.Context, event Event) error
func (d *Dispatcher) Run(ctx context.Context) (DispatchReport, error)
```

A subscriber can be a plain handler or an adapter that invokes a machine and
commits its decision. Register every handler, call `Run`, and emit once
`Ready` is closed. A dispatcher is used once.

- **Routing.** One handler per target, chosen by `Event.Target` alone.
  Duplicate registrations and unknown targets are rejected, and there is no
  default route. IDs are not deduplicated and payloads are not interpreted.
- **Acceptance.** A successful `Emit` means the event was queued, not handled.
  The queue holds `queueCapacity` waiting events per target, in addition to
  the one being handled. A full queue waits for room, caller cancellation,
  shutdown or target failure. `Event.Data` is copied on acceptance. In-memory
  acceptance provides no crash recovery.
- **Ordering.** One event at a time per target, in acceptance order. Different
  targets run concurrently. A handler must not make a blocking `Emit` call on
  its own dispatcher, since a full queue may depend on that handler returning.
  Return follow-up work through actions.
- **Errors.** A handler error stops delivery and admission for its target and
  is reported with the event ID. There is no retry or resume. Other targets
  continue. Handler panics are not recovered.
- **Shutdown.** Cancelling the `Run` context closes admission and cancels
  running handlers, which must cooperate. `Run` waits for them, then reports
  the failures and the number of accepted events per target that no handler
  was called for.

Errors from `Emit` match `ErrUnknownTarget`, `ErrTargetFailed`,
`ErrDispatcherNotRunning`, `ErrDispatcherStopped` or the caller's context
error with `errors.Is`.

### Internal structure

A registry keyed by target holds each handler, a buffered channel and one
worker goroutine. A mutex guards admission and lifecycle bookkeeping. It is
never held while waiting or while calling application code.

### Future work

The following are proposals and are not implemented.

- A shared ready queue served by a worker pool, in place of a worker per
  target.
- Removing subscriptions while running: stop new admissions and drain accepted
  work before releasing the target.
- Sources managed by the dispatcher, cancelled on shutdown. A source receives
  only the function it needs to submit an event.
- Pausing a failed target until the caller resolves it, then resuming.
- Fan-out, through a separate API.

```go
// Proposed; not implemented.
type Emit func(context.Context, Event) error

type Source interface {
    Run(ctx context.Context, emit Emit) error
}
```

Keep blocking I/O in a separate executor pool, so that an instance awaiting a
result retains its state without occupying a worker. A timer service can use a
deadline heap and a single wake-up timer for all targets.

## 4. State machine API

> **Implemented:** the [`engine`](../engine/machine.go) package provides this
> decision API, split into a shared `Definition` and a per-instance `Machine`
> as described in [ADR 0004](adr/0004-state-machine-api.md). Its signatures
> differ from the sketch below in places. The dispatcher is described in
> section 3.
>
> **Implemented:** an in-memory [`Runtime`](../engine/runtime.go) validates,
> commits and executes decisions, as described in
> [ADR 0006](adr/0006-action-execution-and-timers.md). It does not deduplicate
> event IDs or check executor schemas or policy.
>
> **Implemented:** the [`engine/durable`](../engine/durable/runner.go) package
> runs one instance with saved state, deduplicated events and reconciled
> actions, as described in [ADR 0007](adr/0007-durable-runner.md).

The table is an ordered collection for display and inspection. Build an
index by `(From, Event)` at registration. Transitions with the same key
must have mutually exclusive guards.

```go
type State string

type Guard[C any] func(C, Event) bool
type Callback[C any] func(*C, Event) ([]Action, error)

type Transition[C any] struct {
    From     State
    Event    EventType
    Guard    Guard[C]
    To       State
    Callback Callback[C]
}

type Machine[C any] struct {
    state State
    data  C
    clone func(C) C
    table map[State]map[EventType][]Transition[C]
}
```

Use the same decision boundary for in-memory and durable runners:

```go
type Decision[C any] struct {
    From, To State
    Data C
    Actions []Action
    BaseRevision uint64
}

// Proposed signature; implementation omitted.
func (m *Machine[C]) Decide(e Event, revision uint64) (Decision[C], error)
```

`Decide` reads the snapshot at the supplied revision and leaves it unchanged.
The owner serializes calls and installs a decision only if the revision is
still current. A direct caller can keep the snapshot and revision in memory.
The durable runner follows [ADR 0003](adr/0003-durable-actions.md).

| Function | Contract |
| --- | --- |
| `Handler` | Receives a routed event and reports whether processing succeeded. |
| `Guard[C]` | Reads the current data and event. A nil guard always matches. |
| `Callback[C]` | Edits a private working copy and returns action descriptions. A nil callback permits a state-only transition. |
| `clone` | Produces independent working data. A value copy suffices for the connection example. Mutable maps, slices and pointers require deeper copying. |
| Action executor | Performs an approved operation and emits its result with the original target and action ID. |

Guards and callbacks must give the same answer for the same inputs. Keep
I/O, random ID generation, goroutines and clock reads outside them. Supply
time through the event. A value receiver alone cannot prevent a guard from
mutating a shared map, so enforce read-only access or isolate the input.

### Selecting and committing a transition

1. The runner validates the event and checks for a previously handled ID on
   this target. It passes the current snapshot and event to the machine.
2. Find the rows for the current state and event type. Evaluate all candidate
   guards against the same starting data.
3. Require one match. Record an unhandled event if none qualify. Multiple
   matches signal a definition error. Never break a tie by table order.
4. Clone the instance data. Run the selected callback on the copy. Return
   the proposed destination, data and actions as a decision.
5. The runner validates actions against executor schemas and policy, assigns
   stable IDs and commits the decision against its base revision. On error
   discard the proposal. A revision conflict requires a fresh decision.
6. Release committed actions for execution. The triggering event ID becomes
   the scheduled action's `CauseID`; the result event cites the action ID.

A self-transition runs its callback even though the state name stays the same.
An expected operational failure, such as a refused connection, belongs in a
result event. A callback error means the engine could not make a valid decision.
A stale event can be recorded and consumed without changing the instance.

### Workflows as data

> **Implemented:** the [`engine/flow`](../engine/flow/flow.go) package reads a
> workflow from JSON, validates it and compiles it to a `Definition`. It runs in
> process; the host supplies the executors. See
> [ADR 0008](adr/0008-external-workflows.md).

```json
{
  "id": "document-review",
  "version": "1",
  "initial": "drafting",
  "states": {
    "drafting": {
      "do": {"agent": "writer"},
      "on": {"ready": "checking", "blocked": "stopped"},
      "max_visits": 3,
      "exhausted": "stopped"
    },
    "checking": {
      "do": {"worker": "check-links"},
      "on": {"passed": "approval", "failed": "drafting"}
    },
    "approval": {
      "do": {"approval": "release"},
      "on": {"granted": "done", "changes": "drafting"}
    },
    "done": {"end": true},
    "stopped": {"end": true}
  }
}
```

Entering a state requests its one action, from an agent, a worker or an
approval. The keys of `on` are the only outcomes it may report. Create an
instance in the state `new` and send it `start`, with its input as the event
data.

Each entry to a state adds one to the instance's `step`. A request carries the
step, and the event reporting an outcome must repeat it, so the late result of
an earlier step matches no transition.

`max_visits` limits how often a state is entered. Here the fourth transition to
`drafting` goes to `stopped`, its `exhausted` state, instead. Every cycle must
pass through a state with `max_visits` or an approval, so that agents cannot
loop without limit.

A worker step may state how many attempts it has:

```json
"do": {"worker": "check-links", "attempts": 3}
```

The number is how often the step may be claimed in all: if a worker's claim
expires and an attempt is left, the step is offered again. Left out, the step is
never repeated automatically, which 1 also means. State it only for a step that
is safe to repeat, because a worker whose claim expired may already have done
some or all of the work.

The package does not check who sent an event. A host must accept the outcome of
an approval only from the operator.

## 5. Worked example — connection retries

The application sets the address and retry limit when it creates the instance.
A generation identifies one connection attempt. It increases across retries
and subsequent connections, even when the retry count returns to zero.

```go
type Connection struct {
    Address    string
    Retries    int
    MaxRetries int
    Generation uint64
}

const (
    Idle        State = "idle"
    Connecting  State = "connecting"
    Established State = "established"

    Connect    EventType = "connect.requested"
    Connected  EventType = "connection.established"
    Timeout    EventType = "timer.expired"
    Disconnect EventType = "disconnect.requested"
)

var transitions = []Transition[Connection]{
    // From         Event       Guard       To           Callback
    {Idle,          Connect,    nil,        Connecting,  onConnect},
    {Connecting,    Connected,  nil,        Established, onConnected},
    {Connecting,    Timeout,    canRetry,   Connecting,  onRetry},
    {Connecting,    Timeout,    exhausted,  Idle,        onFailure},
    {Established,   Disconnect, nil,        Idle,        onDisconnect},
}
```

This table covers the timeout path. Before dispatch, the connection adapter
checks that a timeout belongs to the active `connect` timer and that a
completion belongs to the active attempt. It drops stale events with a
diagnostic and releases any late connection handle. A complete protocol
would also cover immediate refusal, remote close and cancellation.

```go
func canRetry(c Connection, _ Event) bool {
    return c.Retries < c.MaxRetries
}

func exhausted(c Connection, _ Event) bool {
    return c.Retries >= c.MaxRetries
}

func onConnect(c *Connection, e Event) ([]Action, error) {
    c.Retries = 0
    return beginAttempt(c, e)
}

func onRetry(c *Connection, e Event) ([]Action, error) {
    c.Retries++
    return beginAttempt(c, e)
}

func beginAttempt(c *Connection, e Event) ([]Action, error) {
    c.Generation++
    deadline := e.Timestamp.Add(10 * time.Second)
    return []Action{
        StartTimer("connect", c.Generation, deadline),
        OpenConnection(c.Address, c.Generation),
    }, nil
}
```

The action constructors in these examples are application helpers that
encode typed parameters into `Action.Data`. A connection executor owns the
socket and keys its operations by target and generation. Opening a newer
generation retires the previous attempt. A delayed request for an older
generation cannot replace the active connection.

```go
func onConnected(c *Connection, _ Event) ([]Action, error) {
    return []Action{CancelTimer("connect", c.Generation)}, nil
}

func onFailure(c *Connection, _ Event) ([]Action, error) {
    return []Action{
        CloseConnection(c.Generation),
        ReportFailure(c.Address, c.Retries),
    }, nil
}

func onDisconnect(c *Connection, _ Event) ([]Action, error) {
    return []Action{CloseConnection(c.Generation)}, nil
}
```

### A timeout races a successful connection

With `MaxRetries = 1`, a fresh instance permits two attempts. Suppose the
dispatcher accepts the following events in order.

| Input | State after handling | Retries | Generation | Result |
| --- | --- | ---: | ---: | --- |
| Connect requested | Connecting | 0 | 1 | Arm timer and open connection |
| Timer 1 expires | Connecting | 1 | 2 | Arm timer and retry |
| Attempt 1 succeeds late | Connecting | 1 | 2 | Release the stale handle |
| Attempt 2 succeeds | Established | 1 | 2 | Cancel timer 2 |
| Queued expiry for timer 2 arrives | Established | 1 | 2 | Ignore the inactive timer |

If timer 2 expires while still connecting, the `exhausted` row returns the
machine to `Idle`. It requests cleanup and reports failure. No third attempt
is scheduled.

## 6. Timers and execution order

> **Implemented:** [`Timers`](../engine/timer.go) and the
> [`Runtime`](../engine/runtime.go) provide this in memory. The caller supplies
> each timer generation. See
> [ADR 0006](adr/0006-action-execution-and-timers.md).

Identify a timer by target and name. Setting it again advances its generation.
Cancellation applies only to the named generation. The timer service tracks
the latest generation and its active or cancelled status so a delayed start
cannot rearm a cancelled timer. A queued expiry still needs validation.

For direct event-engine clients, expose set and cancel operations through a
timer service. Machine callbacks request the same operations as actions.
Use an injected clock to test the service without sleeping.

In this example the ten-second interval starts at the triggering event's
timestamp. A late dispatch can therefore yield an already-due deadline.
If the interval should begin when dialing starts, let the executor emit
`dial.started` and calculate the deadline from that event.

The runtime assigns each action a stable ID and preserves submission order
per target. Completion order can differ. Where one operation requires the
success of another, model that dependency with a result event and a new
transition.

## 7. Durability and Agency

The in-memory API is useful for testing the table. A durable runner persists
accepted inputs before acknowledging them and uses the same decision logic:

1. Stage the next state, data and actions against the instance revision.
2. Atomically record the consumed event ID, definition version, new revision,
   state, data and pending actions with stable IDs. Include timer changes.
3. Dispatch committed actions. Persist completion evidence and enqueue the
   corresponding result events reliably.
4. On restart, rebuild the instance, restore timers from absolute deadlines
   and reconcile unfinished actions with the external system.

For example, GitHub may have merged a PR just before the worker crashed.
Read the PR and verify the approved head before recording success. If the
outcome remains uncertain, pause for reconciliation. Replaying the journal
must never issue another merge.

In Agency, a bounded model run can be an action. Its output arrives as data
for validation. A merge transition separately requires current approval,
the exact reviewed commit and verified checks. Revalidate those conditions
at execution. Keep GitHub policy, model selection and repository details in
the workflow and adapters.

## 8. First implementation and acceptance tests

Start with the event engine, a fake clock and one connection machine. Keep
the queue private and the transition table inspectable. Add the durable
runner before using the design for consequential external writes.

| Test | Expected behavior |
| --- | --- |
| Two targets and one slow executor | Each target processes events serially. The other target continues. |
| Queue at capacity | A cancelled producer gets an error without silently losing an accepted event. |
| Zero retries allowed | The first timeout ends the attempt. |
| Two guards match | The machine reports ambiguity and runs neither callback. |
| Callback mutates a map and fails | Original data and state survive. No action escapes. |
| Timer reset and late completion | An older generation cannot affect the active one. |
| Duplicate input ID | The same target commits the event once within the deduplication window. |
| Crash after an external write | Recovery checks external evidence before considering another attempt. |

Before freezing the API, decide how long to retain processed IDs, how to
resolve a failed delivery on resume, and whether any application needs a
specialized in-memory packet path. The connection example can exercise the
core callback and transition contracts without a model provider, network
connection or database.
