# Agency SDK architecture

**Design direction:** [ADR 0001](adr/0001-sdk-first.md). Apart from the
packages listed as implemented, the package names and interfaces below are
proposals. See
[architecture](architecture.md) for what ships today and the
[ADR index](adr/README.md) for decisions and their status.

An application can run Agency inside its own process or connect to a daemon
built from the same Go packages. The smallest embedding is a state machine
driven by the application's own event loop. It needs no Agency executable,
HTTP listener, database server or model credentials.

```text
Go application or CLI                 Remote application or CLI
         |                                       |
         |                                client over HTTP
         |                                       |
         |                              daemon / server adapter
         |                                       |
         +---------- public SDK service ---------+
                            |
                    runner and storage
                            |
             event delivery -> machine decision
                            |
                    committed actions
                            |
              registered executors -> result events
```

## Choose where execution lives

| Concern | Embedded | Remote |
| --- | --- | --- |
| Lifecycle | Host constructs, starts and shuts down the runner | Daemon owns the runner; disconnecting ends the request only |
| Definitions | Host registers native guards, callbacks and executors | Client names a definition and version registered by the daemon |
| State and timers | Host supplies storage and clock | Daemon restores instances and timers from its store |
| Authority | Host supplies a verified principal and policy | Server authenticates the caller and maps identity into SDK policy |

For example, an editor can start a document review locally and inspect it
through the embedded service. A shared review service can install the same
definition and expose those operations to remote editors. A running instance
stays with its owner. Switching clients does not transfer state or execution.

## Public package boundaries

Imports are relative to `github.com/rustyeddy/agency`.

These are the packages of the SDK described here that are implemented:

| Package | Responsibility |
| --- | --- |
| `engine` | Typed transition tables, guards and staged decisions, with event envelopes and action descriptions; callable without a dispatcher ([ADR 0004](adr/0004-state-machine-api.md)) |
| `engine/flow` | Workflows defined as JSON data, with agent, worker and approval steps: strict validation and compilation to an `engine.Definition` ([the format](event-state-engine.md#workflows-as-data)) |
| `accounting` | Model-call accounting: count an attempted call, account its result, and total calls, tokens and metered cost for a caller's budget decisions |

`accounting` imports only the standard library. It holds no limits, admission
policy, provider code or storage. Its caller's adapter normalizes usage and
decides which cost to trust, and the caller persists whatever must outlive the
process. An unknown count, cost, route or billing stays unknown, a reported zero
is a known zero, and the cost of a subscription plan's call is never counted as
metered spend. A `Tally` is not safe for concurrent use.

The rest are future components and not part of the SDK yet. Their package
boundaries and names remain open.

| Future component | Responsibility |
| --- | --- |
| Event delivery | Sources, subscriptions and ordered dispatch |
| Executors | Executor registration and execution of described actions |
| Timers | Clock-driven deadlines |
| Runner | Instance lifecycle, commit, recovery and executor coordination |
| `store` | Commit and recovery contracts with interchangeable implementations |
| `agency` (module root) | High-level construction and shared service types |
| `client`, `server` | Remote service implementation and HTTP adapter |

Keep message types and decisions independent of execution: `engine` imports
only the standard library, and the runner composes it with the other
components. The root package must not import the client or server. Model
execution is an optional adapter. Keep implementation details private and
ensure external callers can construct every required public type. Existing
`internal/workflow` remains the bounded agent engine behind an adapter.

## Shared management contract

Illustrative Go signatures, with request and result types omitted:

```go
type Service interface {
    Start(context.Context, StartRequest) (Instance, error)
    Get(context.Context, string) (Instance, error)
    List(context.Context, ListRequest) (Page, error)
    Emit(context.Context, EventRequest) error
    Pause(context.Context, string) error
    Resume(context.Context, string) error
    Abandon(context.Context, string) error
}
```

`Start` returns an instance ID after admission. `Emit` acknowledges acceptance;
inspect the instance for completion. A durable service persists accepted input
before acknowledging it. Reuse request IDs after uncertain responses. Both
implementations expose typed errors for conflicts, denied operations, missing
instances and unsupported capabilities. A cancelled request may already have
committed; query its outcome before resubmitting.

Pause stops new action dispatch while retaining pending work and incoming
results. Resume reconciles before continuing. Abandon stops future workflow
work and records outstanding effects for reconciliation. Neither pause nor
abandon can undo an external write.

## Host and transport responsibilities

- The host injects storage, clock, executors, providers and policy. It controls
  cancellation and shutdown through Go contexts. Libraries return errors and
  approval requests to callers. The CLI handles prompts, output and exit codes.
- The server decodes bounded requests, authenticates callers and restricts
  accessible resources. The SDK enforces authorization, validation and action
  pins in both modes. An arbitrary event claiming approval conveys no authority.
  Remote clients cannot upload callbacks, executable commands or credentials
  as workflow definitions.
- Today's `agency serve` is dry-run, unauthenticated and loopback by default.
  [`agency serve --execute`](architecture.md#executing-workflows)
  ([ADR 0008](adr/0008-external-workflows.md)) runs workflows for local clients:
  it listens on loopback only and needs a token. Listening on other addresses
  requires an approved security design.

## Delivery and verification

1. Exercise the [`engine` package](event-state-engine.md#4-state-machine-api),
   which implements the state machine, event envelopes and action
   descriptions, from an external Go module with no network and no model
   provider: [`examples/state-machine`](../examples/state-machine/main.go).
   Event delivery and timers, tested with a fake clock, are still to come.
2. Add the [durable runner](workflow-state-machine.md#persistence). Test
   recovery before dispatch and after a write whose result was lost.
3. Adapt bounded agent runs and existing CLI flows incrementally. Preserve
   existing configuration, journal compatibility and dry-run behavior.
4. Run one service contract suite against embedded and in-process HTTP
   implementations with fake executors. Check equivalent state, error and
   authorization outcomes for supported operations, including rejected
   approvals and duplicate requests. Keep remote writes disabled pending review.
