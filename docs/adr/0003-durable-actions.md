# ADR 0003: Commit workflow decisions before executing actions

Status: Accepted

Date: 2026-12-27

## Context

A process can crash between a successful external write and recording its
outcome. Replaying a callback that publishes a document could publish it twice.
Saving only the next state could also lose work that never started.

## Decision

For durable workflows, atomically record the consumed event, instance revision,
definition version, next state and data, timer changes and pending actions
with stable IDs. Release actions only after commit. Persist results and their
delivery together. On recovery, check external evidence before retrying any
uncertain write. Pause when the outcome cannot be established.

## Consequences

Rebuilding local state performs no external writes. Storage must support
atomic commits and adapters must provide readback or a safe way to identify
completed operations. The runtime cannot guarantee exactly-once effects in
an arbitrary external system. In-memory execution remains useful for tests
and transient work. The storage backend remains open.
See [workflow persistence](../workflow-state-machine.md#persistence).
