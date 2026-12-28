# ADR 0004: Public state machine API with staged decisions

Status: Proposed
Date: 2026-12-27

## Context

Applications need to import a state machine and drive it in their own process,
without a dispatcher, daemon or model provider. [ADR 0001](0001-sdk-first.md)
asks for public Go packages, and [ADR 0002](0002-event-processing.md) separates
the transition decision from delivery and execution. The API has to keep a
failed or discarded decision from changing an instance. See
[event and state machine engines](../event-state-engine.md#4-state-machine-api).

## Decision

- Publish three packages: `event` (the envelope), `action` (a description of
  work) and `machine` (tables, guards and decisions). `machine` imports the
  other two, which do not import it.
- Split a shared, immutable `Definition` from a per-instance `Machine`. A
  machine holds its state, data and revision. The alternative, one type holding
  both, would rebuild and validate the table for every instance.
- Require the application to supply `clone`, which copies its data without
  sharing mutable memory. Reflection-based copying was not chosen: it cannot
  know which pointers or unexported fields are meant to be shared.
- Change a machine in two steps: `Decide` against a base revision, then
  `Commit`. A decision from a revision that is no longer current is refused.
  A single apply step was not chosen: a durable runner must record a decision
  before installing it.
- Return an unhandled event as a result, since it can be a normal occurrence.
  Return ambiguity and a stale revision as errors. Table order never breaks a
  tie.
- The table fixes the destination. A callback edits a copy of the data and
  describes actions, but cannot choose the state.
- A machine does no locking. Its owner serializes calls.

## Consequences

Tables can be tested with ordinary Go values, and a failed callback leaves
nothing to undo. Applications must write a correct `clone`; a shallow one
silently breaks isolation. Data is copied for every guard, callback, snapshot
and commit, which costs more for large values. The event engine, timers, action
execution, persistence and restoring an instance at a saved revision remain
open.
