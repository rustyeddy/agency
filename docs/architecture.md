# Architecture

The `agency` command loads a JSON workflow configuration and runs ordered
agent workflows. The transport collects configuration and request parameters,
calls a transport-neutral service and formats the result.

```text
CLI (cmd/agency)   internal/transport (HTTP)   MCP (future)
        \                   |                   /
                    internal/service
                            |
              internal/workflow (orchestration)
                            |
        internal/model (LLM runtime) or workflow.DryRun
                            |
                  internal/llm (provider adapters)
```

`internal/workflow` does not depend on `journal`, `model`, `service` or
`transport`; they depend on it.

## Packages

| Package | Role |
| --- | --- |
| `cmd/agency` | Composition root: loads the configuration, builds the runtime, journal, engine and service, and hands the service to a command or the HTTP transport. Commands: `validate`, `plan`, `run`, `serve`, `version`. |
| `internal/workflow` | Configuration types and validation, file-backed skill loading, and the engine: workflow ordering, per-agent tool allowlists, dry-run permissions, stop semantics and the `Observer` hook. |
| `internal/service` | The application boundary for workflow use cases. It knows nothing about transports. |
| `internal/transport` | HTTP handler over the service. Transports must not bypass the service. |
| `internal/model` | `workflow.Runtime` on real LLM providers: limits, retries, strict output validation, per-call journaling. |
| `internal/llm` | Provider-independent `Agent` interface and shared outbound HTTP. `llm/claude` uses the Messages API and `llm/openai` the Responses API. |
| `internal/journal` | Append-only journal behind a narrow `Journal` interface, currently immutable JSON files. See [journal.md](journal.md). |
| `internal/version` | The `version` command and `--version` flag. |

## Configuration

One JSON file, decoded strictly: unknown keys, trailing data and a second JSON
value are errors. It declares `agents`, `skills`, `tools` and `workflows`, plus
optional `llm`, `roles`, `limits`, `authority`, `team`, `context`,
`skills_dir` and `journal_dir`. Relative `skills_dir` and `journal_dir` paths
are resolved against the configuration file, not the working directory. Every
command validates the configuration, and loads its skills ([skill-files.md](skill-files.md)),
before doing anything else.

A workflow is an ordered list of agent IDs. The engine runs them one at a time,
passes each agent the outputs of the earlier ones, and stops at the first
failure. An agent that returns `workflow.ErrStopped` with its output (the model
runtime does this for a `blocked` or `rejected` artifact) keeps that output as
evidence, runs no later agents and ends the run `stopped`. A stopped run is
neither a failure nor an approval.

## Run statuses

`succeeded`, `stopped`, `failed` and `canceled`. A run that is still `running`
in the journal was interrupted before it finished.

## Tools

A tool is a capability declaration (`tools` in the configuration), not
executable code. The engine only passes a runtime a `CallTool` function that
refuses every call in dry-run mode, refuses tools the agent did not declare, and
refuses tools with no registered implementation.

**Agents cannot call tools yet.** `cmd/agency` registers no tool
implementations and the model runtime does not send tool definitions to the
providers, so declared tools can only be validated and listed. Tool execution
is planned in [agency#3](https://github.com/rustyeddy/agency/issues/3).

## Model runtime

`agency run --runtime model` builds `internal/model` from the configuration's
`llm` (default) and `roles` (role name to LLM) sections.

- It sends each role's authority (the configuration's `authority`, required:
  the runtime refuses to start without it), the complete skill instructions and
  the objective as trusted input, with the optional `team` and `context` text.
- It labels earlier roles' outputs as untrusted evidence, not instructions.
- It applies a per-attempt timeout and accepts only one strictly validated JSON
  artifact with `status` (`ready`, `blocked` or `rejected`), `reason` and
  `findings`. The runtime, not the model, assigns the artifact ID.
- Transient provider errors (rate limits, 5xx, connection failures) are retried
  a bounded number of times with backoff. Invalid or truncated output and
  timeouts are not retried.
- Each run has call and token limits and an optional cost limit, tracked in a
  per-run ledger the engine releases through `workflow.RunFinisher`. They are
  best-effort caps on usage the providers have reported, not hard ceilings.
  Exceeding one fails the run (`failed`, not `stopped`).
- Provider adapters fail closed: truncated or incomplete output is an error.
  Credentials come from environment variables (`ANTHROPIC_API_KEY`,
  `OPENAI_API_KEY`, or the variable named by `api_key_env`), never from the
  configuration. A missing key fails before any model call.
- It refuses to run without a journal (`journal_dir` or `--journal`).

## HTTP API

`agency serve` listens on `127.0.0.1:8090` by default and always uses the
dry-run runtime. It has no authentication, so keep it on a loopback address.

| Request | Response |
| --- | --- |
| `GET /api/health` | `{"ok":true,"mode":"dry-run"}` |
| `GET /api/manager/{agents,skills,tools,workflows}` | The configured catalog. |
| `POST /api/manager/runs` with `{"workflow":"...","objective":"..."}` | The run, synchronously (one minute limit). Unknown workflow: 404. Failed run: 500 with the run. |

Runs are not retained by the server, and `serve` opens no journal.

Adding an MCP transport should expose the same service operations rather than
a parallel workflow engine.
