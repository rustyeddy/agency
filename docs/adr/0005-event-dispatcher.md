# ADR 0005: Channel-backed event dispatcher

Status: Proposed
Date: 2026-12-28

## Context

[ADR 0002](0002-event-processing.md) requires delivery to be serialized per
instance and kept separate from decisions and execution. An embedded Go
application needs to hand an event to a handler without writing that
serialization itself. This first slice is in memory only. See
[event and state machine engines](../event-state-engine.md).

## Decision

- **A bounded channel and one worker per target.** Targets are registered
  before the dispatcher runs. Each queue holds a fixed number of waiting
  events besides the one in flight, and a full queue makes producers wait.
- **No shared worker pool yet.** A pool needs a ready queue and per-target
  ownership, and enqueue has to be synchronized with worker release so that no
  event is stranded. With a fixed set of targets, a goroutine each is simpler.
  A pool can be reconsidered for large or changing sets of targets, or to
  limit total concurrency.
- **Acceptance is not delivery.** A successful `Emit` means the event was
  queued. Cancelling the caller's context afterwards does not withdraw it.
- **Shutdown does not drain.** Cancelling the run context closes admission and
  cancels running handlers. Events never handed to a handler are counted in
  the report, not delivered or persisted.
- **A handler error stops its target.** The first failure is recorded, later
  events are refused or left undelivered, and other targets continue. Skipping
  the event would let later ones act on state the failed one never produced.
  Retry and resume are not provided.

## Consequences

Delivery order and backpressure are easy to reason about, and a slow target
does not delay others. Goroutines and queue memory grow with the number of
targets, and nothing limits how many handlers run at once. Handlers must honor
cancellation, or `Run` does not return, and must not block on `Emit` to their
own dispatcher. A report gives counts, not the undelivered events, so an
application that needs them must keep its own record. A failed target stays
failed for the life of the dispatcher.
