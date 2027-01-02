# Workflow state machine

Status: proposed design. See [SDK architecture](sdk-architecture.md),
[event and state machine engines](event-state-engine.md) and
[architecture decisions](adr/README.md). This document defines a
durable, idempotent state machine over an external source of truth (GitHub
first), with write-capable deterministic verbs, bounded model sub-runs, and
authorization as explicit events. It supersedes the narrow "one bounded run"
meaning of *workflow*; that run remains the engine's execution unit and becomes
a sub-run inside the machine.

The machine is a **general-purpose engine**: it defines no states and knows no
domain. An SDLC lifecycle, a website editing pipeline, and an operations
workflow for a trading system are all instances of it, differing only in
their state definitions, target adapters, verbs, and sub-runs. The SDLC is
the first and reference instance, not the model.

Related: [architecture.md](architecture.md), [sdlc.md](sdlc.md),
[journal.md](journal.md).

## Why

[`agency develop`](develop.md) already checkpoints work, resumes runs and
gates publishing and merging on approval. Those operations live in the Go
development workflow. Moving common lifecycle behavior into the SDK:

- lets other applications reuse checkpoint, verification and resume logic,
- makes the lifecycle (issue → develop → review → respond → merge → cleanup)
  explicit, auditable, and resumable,
- lets different agents and providers own different states of the same pipeline,
- keeps the engine's trust invariants while extending its capability.

## Definitions

- **Workflow** — a durable state machine definition: states, events, and
  guarded transitions, plus the sub-runs and verbs each state may use.
- **Instance** — one run with a stable ID used for event routing. The SDLC
  also reserves a target key (repository + issue/PR number) while active.
- **Target** — the external artifact the machine acts on (a GitHub repo's
  issue/PR, a website checkout, a trading system's API resource). The
  target's source of truth, reached through its adapter, is authoritative;
  the machine never owns a copy it trusts without re-reading.
- **Sub-run** — one bounded engine run (agents, skills, limits, journal) that a
  transition schedules. All existing engine guarantees apply inside a sub-run:
  call/token/cost limits, read-only tools, untrusted output.
- **Verb** — a deterministic, declared write action (for example `open_pr`,
  `merge_pr`, `post_comment`). Verbs are typed capabilities, never free-form
  commands. Models never emit executable write actions; they produce data
  (verdicts, drafts, scopes) that a verb acts on after validation.
- **Event** — a re-derivable fact about the world or the pipeline:
  `pr.opened`, `review.comment`, `ci.finished`, `head.changed`,
  `human.approved`, `run.completed`.

## Core rules

1. **Reconcile before deciding.** The runner obtains a fresh observation from
   the adapter before a target-dependent decision. Guards and callbacks use
   that captured input without I/O. If the world disagrees with
   the machine's expectation (PR merged out-of-band, head moved, issue closed
   by hand), the machine transitions on the *world's* state and journals the
   divergence. The machine's stored state is a cache of the last verified
   observation, never an authority.
2. **Idempotent transitions.** Each transition is safe to replay: verbs carry
   exact pins (the SHA they act on, the digest they apply) so a replay either
   matches the already-completed action or refuses. An uncertain response
   triggers readback, never a blind retry.
3. **Models propose, verbs dispose.** Model output is untrusted data. A
   transition validates it (exact-SHA evidence, bounded size, expected shape)
   before any verb runs. No model response can name a command, a worktree path,
   or an authority.
4. **Authorization is an event.** Destructive or publishing states are
   reachable only through explicit authorization events (`human.approved` for
   the exact SHA) recorded in the journal. Approvals are SHA-pinned; a
   superseded or dismissed approval does not satisfy a later transition. Never
   infer authority from issue text, a model verdict, or a green rollup.
5. **Serialize per instance.** The SDLC refuses a second active run for the
   same target. Where multiple instances share a resource, the adapter must
   enforce resource-level constraints and revalidate pins at execution.
6. **Fail closed.** Any unverified input (missing commit, changed pin,
   oversized evidence, malformed model answer) stops the transition with an
   error state. The machine never "does its best"; it stops and reports what
   exists.

## Targets and adapters

The machine never talks to an external system directly; it talks to a
**target adapter** that implements a small interface:

- `observe(target) -> Snapshot` — re-read the authoritative state; the
  transition guard's input.
- `emit_events(Snapshot, Snapshot) -> [Event]` — diff two observations into
  events (`pr.opened`, `file.changed`, `position.opened`, ...).
- `verb(name, pins, input) -> Result` — execute one declared write verb
  against the target, idempotently, returning readback evidence.

Adapters ship with the machine:

| Adapter | Source of truth | Example targets | Example verbs |
| --- | --- | --- | --- |
| `github` | GitHub (gh CLI/API) | repo + issue/PR number | `post_issue`, `open_pr`, `merge_pr`, `post_comment` |
| `filesystem` | a directory tree | a website checkout | `write_file`, `move_path`, `render_asset` |
| `http` | a REST API | a trading system's API | typed domain verbs declared per endpoint |

A website pipeline is the same machine with a `filesystem` target (or `github`
when the site lives in a repo): states `drafting → staged → previewed →
approved → published`, verbs like `write_file` carrying content digests, and a
`link-checked`/`rendered` guard instead of a CI guard. A trading-system
workflow targets an API: states `proposed → risk-checked → approved →
deployed → verified`, with an audit-log observation instead of PR metadata.
The machine's rules — reconcile, idempotency, pinned verbs, authorization
events, fail closed — are identical across all of them.

Contract requirements for every adapter:

- The adapter, not the machine, defines what "the truth" is and how to
  re-read it cheaply enough for every transition.
- Verbs are typed and pinned by the adapter; the machine only carries them
  through guards and journals them.
- An adapter must be testable against a stub (local bare repo, temp
  directory, fake HTTP server) with no network — the existing test rule.

## State model for the SDLC instance

The first instance of the machine. States, with the event that enters them and
the guard that must hold:

| State        | Entered by                                                         | Guard                                                                                                         |
|--------------|--------------------------------------------------------------------|---------------------------------------------------------------------------------------------------------------|
| `proposed`   | `issue.posted` (new; posts an issue) or selection of an open issue | issue verified open                                                                                           |
| `developing` | `develop.start`                                                    | scope verified against pinned inventory, ≤ 4 packages, red regression identified                              |
| `candidate`  | `develop.completed`                                                | full module build + regression green + coverage + offline gate; result is a staged diff, never auto-committed |
| `in-review`  | `pr.opened`                                                        | PR verified open with exact base/head; draft only                                                             |
| `revising`   | `review.comment` or `review.changes-requested`                     | findings mapped to the reviewed head                                                                          |
| `approved`   | `review.approved` **and** `human.approved(SHA)`                    | approval current, not superseded; CI observed separately                                                      |
| `merged`     | `merge.applied`                                                    | merge verified by readback; GitHub already removed the topic branch                                           |
| `cleaned`    | `cleanup.applied`                                                  | workflow-owned worktree and local branches gone; unowned artifacts intact; issue closure verified             |

Loops: `in-review → revising → in-review` repeats until `review.approved`.
Any state may transition to `stopped` (a gate refused) or `abandoned` (target
closed or superseded); both are terminal and journaled with the evidence.

## Events (SDLC instance)

Events are derived, not trusted. For GitHub-backed targets they come from
re-reading GitHub (gh CLI / API) at the start of each transition:

- `issue.posted`, `issue.closed`, `issue.comment`
- `develop.start`, `develop.completed`, `develop.failed`
- `pr.opened`, `head.changed`, `ci.finished` (status observed, not trusted)
- `review.comment`, `review.approved`, `review.changes-requested`, `review.dismissed`
- `human.approved(sha)`, `human.rejected`
- `run.completed`, `run.failed`

`head.changed` anywhere before a pinned action discards the action and returns
to the state whose guard re-verifies.

## Verbs (github adapter)

Declared, typed write capabilities. Each verb states its source of truth, its
pin requirement, and its preview/apply form where irreversible:

| Verb                | Effect                                   | Pin                       | Preview/apply                      |
|---------------------|------------------------------------------|---------------------------|------------------------------------|
| `post_issue`        | create an issue                          | title/body digest         | apply only, idempotent by backlink |
| `create_worktree`   | local worktree from a verified base SHA  | exact base SHA            | direct                             |
| `commit_candidate`  | commit the verified diff                 | diff digest               | preview then apply                 |
| `push_topic`        | push only the verified topic ref         | ref + SHA                 | preview then apply                 |
| `open_pr`           | open or reuse a draft PR                 | head SHA                  | preview then apply                 |
| `post_comment`      | comment on PR/issue                      | target + SHA              | direct, readback                   |
| `merge_pr`          | merge the approved PR                    | head SHA + approval event | preview then apply                 |
| `cleanup_worktrees` | remove workflow-owned worktrees/branches | recorded ownership        | preview then apply                 |

Configuration declares which verbs a workflow (and per transition) may use;
sub-runs never see write verbs. Verbs run without a shell, with bounded
environment, exactly like today's command tools, and every invocation is
journaled with its pins and result.

## Model sub-runs inside transitions

Each model call remains a bounded engine sub-run:

- pinned provider/model per state (scope inference, implementation, review),
- tool-free or read-only tools only,
- per-run limits (calls, tokens, cost) enforced as today,
- output validated before a transition consumes it; a failed or partial
  sub-run is a `run.failed` event, never a silent fallback.

The existing `workflows/sdlc` `plan` and `review` JSON workflows become the
read-only sub-run definitions for the `developing` and `in-review` states
unchanged.

## Persistence

- **Admission.** Persist accepted inputs before acknowledging them. Deduplicate
  by instance and event ID. Each instance has one execution owner.
- **Commit.** Following [ADR 0003](adr/0003-durable-actions.md), atomically
  record the consumed event ID, definition version, next revision, state,
  application data, timer changes and pending actions with stable IDs.
  Reject a stale base revision. Only committed work can reach an executor.
- **Completion.** Save result evidence and enqueue the corresponding event
  atomically. Restore timers from absolute deadlines. Reconcile pending
  actions by ID and external evidence; pause on ambiguous outcomes.
- **Journal (append-only).** Every event, transition, verb call,
  pin, and model verdict is journaled with digests. The journal remains the
  evidence store; old journals must stay readable (the
  `internal/journal/testdata/old-engine` fixture rule).
- **Instance state.** The current state, the last verified observation, and
  resume pointers (checkpoint IDs, session IDs) are snapshotted per
  transition. Snapshots are derived from the journal; the machine can rebuild
  from the journal alone after a crash.
- **The target's source of truth is authoritative.** On resume, reconcile
  first: re-read the target and transition on what is actually true.

## Definition and configuration

Start with versioned Go transition tables and registered guards, callbacks
and executors. Keep existing JSON for bounded agent runs. The following is
a possible future description of the graph for inspection. It omits guards
and cannot authorize execution. It is outside the current strict JSON schema.

```json
{
  "workflow": "sdlc-lifecycle",
  "states": {
    "developing": {
      "on": {"develop.start": "developing", "develop.completed": "candidate"},
      "sub_run": "workflows/sdlc/plan.json",
      "verbs": ["create_worktree"]
    },
    "in-review": {
      "on": {"pr.opened": "in-review", "review.approved": "approved"},
      "sub_run": "workflows/sdlc/review.json",
      "verbs": ["post_comment"]
    }
  },
  "transitions_require_reconcile": true
}
```

An embedded host registers definitions in process. A remote client selects
an installed version by name. If the recorded version is unavailable on
resume, pause until it is restored or an explicit migration is approved.

## Authorization and transport

- Write verbs require the authorization events their guard names; the guard
  evaluation is deterministic code, not a model.
- The SDK validates the principal, approval scope and current pins before
  execution. A caller-supplied event name cannot establish identity or grant
  authority. The CLI collects operator input; embedded hosts provide their
  own approval interface.
- `agency serve` is dry-run, unauthenticated and loopback by default. With
  `--execute` it [runs workflows](architecture.md#executing-workflows) for local
  clients that hold its token. Remote execution requires a separate
  authorization design.

## Migration from the current Go implementation

1. Build the public event, machine and runner packages. Exercise an embedded
   document review with a fake executor, including pause, revision and resume.
2. Wrap `internal/workflow` as a bounded agent executor. Keep its strict
   configuration and existing journal readers. Test recovery offline before
   introducing consequential writes.
3. Use `internal/delivery` and `internal/develop` as the behavior reference.
   Move observation and read-only review first. Keep existing runs resumable
   through their original implementation until migration is verified.
4. Adapt publication, merge and cleanup one operation at a time. Preserve
   `internal/publish` evidence checks and the CLI's separate approvals.
   Test a crash after each write and before recording its result.
5. Expose supported operations through the shared SDK service. Verify CLI
   compatibility and compare embedded and remote behavior using fake adapters.

## What must not change

- Strict configuration decoding; frozen journal fixture readability.
- Model workers never emit commands, paths, or authority.
- Preview-before-apply for every irreversible write; readback over retry.
- Per-run model limits and the dry-run default.
- Separation of authorization per phase (merge authority is never inferred).
- The existing `internal/workflow` engine stays independent of providers
  and transport. Public machine types remain usable without an agent runtime.
