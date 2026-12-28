# ADR 0002: Separate event delivery, transition decisions and execution

Status: Accepted

Date: 2026-12-27

## Context

Some event consumers need only a function. Others need stateful decisions
and actions that may take hours. Running those actions inside dispatch would
tie up workers and make transition tests depend on external services.

## Decision

Allow plain handlers and machine-backed handlers. Serialize delivery per
instance. A deterministic machine selects one guarded transition; its table
owns the destination. A callback edits isolated data and describes actions.
The runner commits the decision and the executor reports outcomes as events.
Keep all three mechanisms usable without a model provider.

## Consequences

Transition tests can use ordinary Go values. Executors must correlate results
with actions and applications must handle stale completions. Per-instance
ordering leaves coordination of shared external resources to adapters.
See [event and state machine engines](../event-state-engine.md).
