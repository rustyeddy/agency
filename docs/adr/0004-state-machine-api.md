# ADR 0004: State machine API

Status: Proposed
Date: 2026-12-28

## Context

[ADR 0001](0001-sdk-first.md) puts application behavior in a public Go SDK,
and [ADR 0002](0002-event-processing.md) separates event delivery, transition
decisions and execution. The first implemented slice is the decision part: an
in-process state machine that another Go module can import and drive, with no
dispatcher, executor or store. See
[event and state machine engines](../event-state-engine.md).

The API has to keep guards and callbacks from changing an instance by
accident, and let a later runner persist a decision before installing it.

## Decision

- **One public package, `engine`.** It holds the event envelope, the action
  description and `Machine`. Separate `event`, `action` and `machine` packages
  would add imports without an independent consumer in this slice.
- **Separate responsibilities.** Delivery, decisions and execution stay
  separate, as ADR 0002 requires. That does not require separate Go packages
  for the event envelope and the action description.
- **Definition and instance.** A `Definition` is the immutable transition
  table, shared between instances. A `Machine` is one instance: its state,
  data and revision.
- **Application-supplied `clone`.** A definition requires a function that
  copies the data without sharing maps, slices or pointers. Reflection-based
  copying was not chosen.
- **Decide, then commit.** `Decide` proposes a transition against a base
  revision and leaves the machine unchanged. `Commit` installs it only if that
  revision is still current.
- **Errors and results.** An unhandled event is a result, not an error.
  Ambiguity (more than one matching row) and a stale revision are errors.
- **The table owns the destination.** A callback cannot choose it, and editing
  a decision does not change it.
- **The owner serializes calls.** A `Machine` does no locking.

## Consequences

Transitions can be tested with ordinary Go values, and a runner can persist a
decision between deciding and committing. Applications must write a correct
`clone`: a shallow one silently breaks isolation. Guards and callbacks must be
deterministic and free of I/O, which the package cannot enforce. Every
decision clones the data once for each guard and again for the callback.

Event delivery, deduplication, timers, action execution, persistence and
restoring an instance at a saved revision remain open.
