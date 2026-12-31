# Architecture decision records

Use an ADR for a decision that changes how applications use Agency, how
packages depend on each other, or what guarantees the runtime makes. Keep
examples and evolving implementation plans in the [design docs](../sdk-architecture.md).

| ADR | Status | Decision |
| --- | --- | --- |
| [0001](0001-sdk-first.md) | Accepted | Build the CLI and daemon from the public Go SDK |
| [0002](0002-event-processing.md) | Accepted | Separate event delivery, transition decisions and execution |
| [0003](0003-durable-actions.md) | Accepted | Commit workflow decisions before executing actions |
| [0004](0004-state-machine-api.md) | Proposed | Put the state machine, events and actions in the public `engine` package |
| [0005](0005-event-dispatcher.md) | Proposed | Deliver events through a bounded channel and one worker per target |
| [0006](0006-action-execution-and-timers.md) | Proposed | Execute actions serially per target and run timers in memory |
| [0007](0007-durable-runner.md) | Proposed | Persist one instance as full snapshots and reconcile unfinished actions |
| [0008](0008-external-workflows.md) | Accepted | Run agentic workflows as declarative state machines with external workers |

## Recording a decision

1. Copy the outline below to `NNNN-short-title.md`, using the next number,
   and add a row above. Start with **Proposed**.
2. Record the trade-offs and alternatives. Link the relevant design and any
   earlier decisions. On agreement, update the record and index to **Accepted**
   and record the date. Acceptance describes direction; implementation can follow.
3. Mark a declined proposal **Rejected**. To change an accepted decision,
   add a new ADR and link both ways. Mark the old one **Superseded by ADR NNNN**
   in the record and index. Preserve the original reasoning.

```markdown
# ADR NNNN: Decision title

Status: Proposed
Date: YYYY-MM-DD

## Context
What problem and constraints led to this decision?

## Decision
What will we do, and what alternatives did we consider?

## Consequences
What becomes easier, what costs do we accept, and what remains open?
```
