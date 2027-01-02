# ADR 0007: Persist one instance as full snapshots and reconcile unfinished actions

Status: Proposed
Date: 2026-12-29

## Context

[ADR 0003](0003-durable-actions.md) requires decisions to be committed before
their actions run, and left the storage backend open. An embedded workflow must
resume after a process interruption without losing accepted events or blindly
repeating an external action, and without a database server or broker. See
[workflow persistence](../workflow-state-machine.md#persistence).

## Decision

The `engine/durable` package runs one instance per `Runner`, deciding with the
same `Machine.Decide` as in-memory execution.

**Backend.** The store reuses the journal's immutable JSON files, in a directory
of its own. An embedded database was the alternative; it would add a dependency
and a second storage format.

**Snapshot per commit.** Each commit appends one record holding the complete
instance: definition version, state, revision, data, unprocessed events,
accepted event IDs, actions and timers. One append is therefore one atomic
commit. A log of changes would be smaller but needs replay and multi-record
atomicity. Each attempt has a random revision ID, so a commit against a stale
base always fails, even with identical content. Opaque payloads are stored as
base64 so that their bytes do not change.

**Owner lock.** A runner holds an exclusive `flock` on the instance until it is
closed or its process dies.

**Started marker.** An action is saved as `started` before its adapter is
called. A `pending` action found on restart is safe to execute; a `started` one
may already have taken effect.

**Reconciliation.** A `started` action is never executed until its adapter has
reconciled it by action ID and external evidence. `Done` records the completion
and its result event in one commit. `NotDone` permits execution, and may be
returned only when the action has not taken effect, no earlier request can still
take effect, and executing is safe. Anything else is ambiguous.

**Pause.** The runner pauses on an ambiguous outcome, an `Execute` error, an
unavailable definition version, a rejected decision or a stale commit. A pause
is held in memory only, so a new `Open` evaluates the cause again. Submitted
events are still accepted. Opening and restoring call no adapter, guard or
callback.

**External actions.** A host may declare action types that are finished from
outside; none of them has an adapter. Such an action is saved as `waiting`, and
the runner goes on with timers, events and other actions. `Complete` takes the
action ID and records the completion in one commit, together with its result
event unless the result type is empty, also while an action runs or the runner
is paused. It goes by the saved status, not the configuration. A digest of the
completion is saved, so that the same one submitted again has no effect and a
different one is refused. Completions are compared byte for byte: a retry that
changes only JSON whitespace is a different completion. Who may complete an
action is for the host to decide.

**Claims.** A worker may claim a waiting action for a limited time, five minutes
if none is given and at most an hour, and renews or completes it with a secret
token until the claim expires. A claimed action may be of any external type, so
the host must keep workers from claiming what is the operator's. A renewal sets the expiry to now plus the
duration, so it may also shorten the claim. After a successful completion, its
holder may repeat the same one with the same token, however late, without
effect. While an action is claimed, `Complete` refuses it. An expired claim is
handled by
`Step`: the action waits again if the host allows another attempt, and is
otherwise saved as `lost`. Without such a setting there is one attempt. While an
action is lost, the runner is paused: `Step`, `Run` and `Claim` report it, and
`Complete` refuses the action, while events are still accepted and other claims
can still be renewed and completed. Unlike the other pauses, this one follows
from the saved state, so it remains after a new `Open`.

**Settling.** A person settles a lost action, saying who decided and why.
`Offer` lets it be claimed once more: it removes the claim and makes the action
waiting. The claims made still count, so if the next one expires too the action
is lost again, unless the host now allows more. `Settle` finishes the action
with an outcome the person gives, as `Complete` would; the same one submitted
again has no effect. The decision and its effect are saved in one commit, and
the decisions stay with the action. Both also work while an adapter runs or the
runner is paused for another cause. Once no action is lost, `Step` goes on
without a new `Open`, and the host calls `Run` again. The package does not check
who decides, or whether the machine accepts the result event: the host must let
only the operator settle an action, and must check the outcome, as an event that
the machine ignores leaves the instance with nothing to do.

## Consequences

An instance resumes from its last commit, and an uncertain external write is
repeated only when its adapter says that is safe. The runtime still cannot
guarantee exactly-once effects in an arbitrary external system.

Known limits:

- Every commit stores a full snapshot and keeps all earlier ones. Processed IDs
  and finished actions are never pruned.
- A running action delays event handling and timer expiry for its instance only
  if it has an adapter.
- A waiting action cannot be withdrawn. It stays unfinished until completed, even
  if the instance has moved on.
- Every claim and renewal stores a full snapshot.
- A claim whose answer never reached the worker uses up an attempt.
- Time passes for claims while the host is stopped or the computer sleeps.
- Adapters must tolerate being called again after `NotDone`.
- Supported only on the platforms with `flock`: Linux, macOS, FreeBSD, NetBSD,
  OpenBSD and DragonFly BSD.
- One definition version per runner; there is no migration.

A manual skip operation, automatic retry, compaction and other backends remain
open. A dispatcher for many instances is no longer open in this module, as
`internal/flowrun` has one; this package still runs one instance per `Runner`.
