# ADR 0006: In-memory action execution and timers

Status: Proposed
Date: 2026-12-29

## Context

[ADR 0004](0004-state-machine-api.md) describes actions without executing them,
and [ADR 0005](0005-event-dispatcher.md) delivers events without knowing about
machines. An embedded Go application still has to commit decisions, run their
actions, return the results as events and expire timeouts. See
[event and state machine engines](../event-state-engine.md), sections 4 and 6.

## Decision

- **A `Runtime` owns the loop.** It decides and commits in the dispatcher
  handler, and calls executors outside it.
- **Serial execution per target.** One goroutine per target runs its actions in
  submission order. Concurrent execution within a target would give up that
  order, and a shared pool is not yet needed.
- **Unbounded action queues.** The handler must never block. With a bounded
  queue, the handler could wait for room in the action queue while the action
  goroutine waits for room in the event queue to deliver a result.
- **Validation before commit.** Every action of a decision must be schedulable,
  or the target fails and nothing from the decision happens.
- **Executor errors are reported and do not fail the target.** The state is
  already committed. Later actions still run, there is no retry and no result
  event. An expected operational failure is a result, not an error.
- **Callers supply timer generations.** The machine holds the generation in its
  data, so callbacks stay pure and a guard can reject a stale expiry. A
  service-assigned generation would have to be reported back to the machine.
- **Timer actions bypass the action queue.** A slow executor cannot delay a
  timeout or its cancellation.
- **In memory only.** Durable admission and execution remain the subject of
  [ADR 0003](0003-durable-actions.md).

## Consequences

An application can run the whole loop, and test its timeouts without sleeping.
A timer action takes effect at commit, possibly before executor actions listed
ahead of it have started.

Known limits:

- Action queues have no bound.
- A slow action delays later actions of its own target.
- Timer generation records are kept for the life of the service.

Pending timers, queued actions and events are lost at shutdown; the report
counts actions and events, not timers still pending. Persistence, restart
recovery, retries, resuming a failed target and event deduplication remain open.
