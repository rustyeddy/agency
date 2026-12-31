# ADR 0008: Run agentic workflows as declarative state machines with external workers

Status: Accepted
Date: 2026-12-31

## Context

Agency is for agentic workflows: work done largely by LLM agents, each with a
role, instructions and skills. Its central job is to manage those agents: which
agent does a step, which provider and model its role runs on, what it may do,
what it costs, and what it produced.

Workflows of different kinds will share it: software development, content, long
computations and device monitoring. Some will be separate processes, and some
will not be written in Go. Besides agents they need state that survives a
restart, timers, approvals and a record of what happened.

[ADR 0001](0001-sdk-first.md) lets a Go application embed the engine, and lets
remote clients select definitions installed on the server. That leaves out a
workflow in another language, because guards and callbacks are Go functions.
[ADR 0003](0003-durable-actions.md) already commits a decision before its actions
run and returns their results as events, so an action can run in another process
without changing who decides.

## Decision

Agency runs the agents and owns the state of a remote workflow. The workflow
supplies its state machine as data, naming the agents that do its steps, and
carries out in worker processes only the steps that are not an agent's. Embedded
Go workflows keep working as they do today, without a server.

**Agents are the primary kind of action.** A step is done by an agent, by a
worker, by the operator as an approval, or by Agency itself, such as a GitHub
write. For an agent's step, Agency assembles
the role, authority, skills and input, chooses the route, enforces the limits,
makes the calls and journals each one with its tokens and cost. A worker never
needs a model provider or its credentials.

**Agency houses agents and skills.** A workflow is registered as a versioned
bundle: its state machine, its agents with their roles and tools, and its skills
with their instructions. Agency validates and stores it, and the journal
identifies the exact instructions a step used. Commands and the API list the
workflows, agents, roles and skills, and show how each role is routed and what it
has cost.

**The workflow names roles; the operator decides routes.** A bundle says which
role an agent has. The operator's configuration maps roles to providers, models
and fallbacks, and sets the limits and the shared authority. A bundle cannot
choose a provider, raise a limit or grant a tool the operator has not allowed.

**An agent reports an outcome; the table decides what follows.** Agency accepts
from an agent only an outcome its step declares. An agent cannot name a state or
give an approval.

**Definitions are data.** A client registers a versioned, immutable table of
states, outcomes, next states, actions, timers and loop limits. It is decoded
strictly and compiled to an `engine.Definition`. It holds no expressions, code,
commands or credentials. An agent or worker makes a domain decision by choosing
which declared outcome to return. An instance keeps the version it started with.

**Workers pull.** A worker claims an action for a limited time, renews the claim
while it works, and submits a result event. It needs no listener, and work waits
while it is offline. The action ID is stable. A result carries its claim, so one
from an expired claim is refused, and submitting the same result again is
harmless.

**A lost worker is an uncertain outcome.** Each action type in a definition says
whether it is safe to repeat. When a claim expires, a repeatable action is
offered again up to its retry limit. Any other action pauses the instance for the
operator. The default is not repeatable.

**Agency performs shared actions itself.** Agent steps, approvals and GitHub
writes are reserved for Agency, so that routing, limits, journaling and authority
are the same for every workflow. A table cannot grant authority: a GitHub write
checks for an operator's approval of exactly the content being written, whatever
the table says.

**REST for commands, SSE for notification.** Clients register definitions, start
and inspect instances, submit events, and claim and finish actions over HTTP with
JSON. An OpenAPI document is the contract for other languages. SSE says that
work is available or an instance changed; it is a hint, and a client that missed
one reads the current state. WebSockets and raw TCP add nothing needed here. An
MCP adapter can be added over the same service.

**One command.** This extends `agency serve`. It stays dry-run by default, and
the configuration enables execution.

**Security from the first version.** Execution requires a bearer token, which
`serve` generates into a file only its user can read. It listens on loopback by
default and checks `Host` and `Origin`. Approvals need a separate operator token,
required before any GitHub write is offered. GitHub writes are limited to
repositories the operator has configured.

**Content, not paths.** Requests and results carry content or a reference to
stored content, never a path on the server or worker. Large content is stored
once and referenced, because each commit saves a full snapshot
([ADR 0007](0007-durable-runner.md)).

### What belongs elsewhere

Agency coordinates agents and steps; it is not a data pipeline. High-rate data
such as video frames and sensor samples stays in the application, which submits
only significant events. Control loops and safety interlocks for physical devices
run on or beside the device and must stay safe when Agency is unreachable.

### Alternatives

- **One application containing every workflow.** The simplest to build and
  debug, and the right choice for one or two Go workflows. It excludes other
  languages and ties the releases and failures of unrelated workflows together.
- **The workflow owns its state and calls Agency for services.** Simpler for
  Agency, but each workflow and language would build its own persistence,
  recovery and timers.
- **Agency calls the workflow at a URL.** Every workflow would need a listener
  and its own authentication, and calls made while it is down would be lost or
  need a retry queue.

## Consequences

A workflow becomes a table, its agents and skills, and a few handlers in any
language. It gets agent execution, routing, cost control, recovery, timers and
approvals without building them. The agents, spending and state of every workflow
can be inspected in one place.

We accept these costs:

- We maintain a small workflow server, a wire protocol and a table format, each
  of which must stay compatible.
- `serve` becomes a shared dependency: while it is down, remote workflows stop
  advancing.
- `engine/durable` must change. A running action now delays the instance's events
  and timers, which a remote action must not do, and `serve` must manage many
  instances where a runner owns one.
- `serve` is no longer always dry-run and unauthenticated. The documents that say
  so must change when execution is added.
- The operator token prevents accidental self-approval. It does not stop a
  hostile process running as the same user, which can read the file.

Keep tables simple: conditions, expressions, parallel branches and child
workflows are out of scope. Logic belongs in agents and handlers.

The [workflow catalog](../catalog.md) describes how a bundle is packaged, how it
relates to the operator's configuration and how tools reach its agents.

Open: how a bundle is registered and updated; claim durations; content storage
and retention; and running `serve` in a container.
