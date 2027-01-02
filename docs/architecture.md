# Architecture

This page describes the current implementation. For the planned public Go
packages and deployment options, see [SDK architecture](sdk-architecture.md)
and the [architecture decision records](adr/README.md).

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

`internal/workflow` does not depend on `journal`, `model`, `tool`, `service` or
`transport`; they depend on it.

## Packages

| Package | Role |
| --- | --- |
| `cmd/agency` | The commands: flags, questions and output, wired to the packages below. Commands: `validate`, `plan`, `run`, `serve`, `metrics`, `resolve`, `develop`, `runs`, `version`. `catalog` lists and shows the workflow catalog, and `catalog run` runs one of its workflows through `internal/flowrun`. `serve --execute` puts the `Host` of `internal/flowrun` behind the [HTTP API](#http-api), and `runs` is the [operator's commands](#the-operators-commands) for such a server. `develop` does not use the engine or the service. `plan TARGET` uses `internal/planner` to write a plan and `internal/delivery` to post it. |
| `internal/workflow` | Configuration types and validation, file-backed skill loading, and the engine: workflow ordering, per-agent tool allowlists, dry-run permissions, stop semantics and the `Observer` hook. |
| `internal/catalog` | Loads workflow bundles (state machine, agents, skills) and checks them against the operator's file. Also reads a bundle given as one JSON value, to be registered. The operator's file may set a [daily cap](catalog.md#daily-cap) on hosted runs. Runs nothing; `agency catalog` lists and shows it. See [catalog.md](catalog.md). |
| `internal/flowrun` | Runs one workflow of the catalog, its agents and approvals, on the model runtime and `engine/durable`, journals every step, and lists and resumes saved runs. It asks and prints nothing; `agency catalog run`, `runs` and `resume` do. Its `Host` owns many runs in one process, takes the decisions of their approvals, and offers their worker steps to workers, which claim them and report, while the operator settles one whose worker disappeared. It also keeps [registered workflows](catalog.md#registered-workflows) and starts runs of them. A start with a request ID begins one run however often it is asked. A journal has one `Host` at a time. `agency serve --execute` offers it [over HTTP](#executing-workflows). With a [daily cap](catalog.md#daily-cap), it adds up what its runs used on the day, from their `model_call` records, and starts no agent step once the cap is reached. |
| `internal/service` | The application boundary for workflow use cases. `Open` builds the runtime, the tools, the journal and the engine from the configuration. It knows nothing about transports. |
| `internal/transport` | The HTTP handlers and the server loop: the dry-run API over the service, and the executing API over the `Host` of `internal/flowrun`, with its table of routes (`routes.go`), its two tokens and its stream of events. Its `Client` calls that API as the operator, on loopback only. Transports must not bypass these. |
| `internal/model` | `workflow.Runtime` on real LLM providers: limits, retries, the tool loop, strict output validation, per-call and per-tool-call journaling. |
| `internal/repo` | The `--repo` target: identity, `.agency.json` settings and instructions read from the base commit, pull request pinning through `gh`, and the end-of-run check. See [sdlc.md](sdlc.md). It also holds the GitHub reads that `agency develop` uses. Its `Push` and `CreateDraft`, used only by an approved `agency develop publish`, and `MarkReady` and `MergePull`, used only by an approved `agency develop merge`, are the module's only writes to GitHub; `PullFastForward`, of the same command, is its only write to the checkout. None of them is a tool. |
| `internal/target` | The operator's repository map (`~/.config/agency/repos.json`) and resolving `example 72` or a GitHub URL to one confirmed target. Read-only. |
| `internal/develop` | From an approved plan to a reviewed commit in a git worktree, journaled and resumable. It reads the plan file. It deletes only a merged run's worktrees and branches, on request. Run by [`agency develop`](develop.md). |
| `internal/delivery` | The use cases of `agency develop`, and the posting of a plan comment for `agency plan`; it returns data and typed errors, and the command does the asking and printing. |
| `internal/planner` | Has a model write the development plan of an open issue, on the Claude Code subscription only, over a snapshot of the default branch. It writes only the journal and, on request, a new plan file. |
| `internal/publish` | What publishing an approved run puts on GitHub: the evidence it needs, the scan, title, body and digest. No network, git or `gh`; sends nothing. Used by [`agency develop publish`](develop.md#publish). |
| `internal/tool` | The command tool: executable resolution, environment, process handling and output limits. |
| `internal/proc` | Running external programs: no shell, minimal environment, bounded output, process-group kill. Shared by command tools and the plan providers. |
| `internal/llm` | Provider-independent `Agent` interface (text and tool calls) and shared outbound HTTP. `llm/claude` uses the Messages API and `llm/openai` the Responses API. Provider `openrouter` reuses `llm/claude` against OpenRouter's Anthropic-format endpoint, with bearer authentication and its provider, cost and BYOK response fields; the direct Claude provider ignores those fields. `llm/codex` and `llm/claudecode` run the official CLIs on a subscription plan (see the README), report `Billing: plan` and a quota snapshot, and expose `QuotaReader`; the model runtime reads the quota before a plan call and switches to the role's fallback. |
| `internal/content` | Stores large JSON values once, in files named by their digest, and puts a reference in their place. `internal/flowrun` uses it for the input and outputs of a run. See [journal.md](journal.md#content). |
| `internal/journal` | Append-only journal behind a narrow `Journal` interface, currently immutable JSON files. See [journal.md](journal.md). |
| `internal/version` | The `version` command and `--version` flag. |
| `accounting` | Public model-call accounting shared by `internal/model` and `internal/develop`; see [Model-call accounting](#model-call-accounting). |

## Model-call accounting

Both callers of models count and total their calls with `accounting.Tally`. Each
keeps its own limits and persistence:

| | `internal/model` (`agency run`) | `internal/develop` (`agency develop`) |
| --- | --- | --- |
| Tally | One per run, in memory, under the runtime's lock; dropped by `FinishRun`. `RestoreRun` can rebuild it from the journal's records. | One per delivery, rebuilt on resume from the recorded calls. |
| Persistence | A `model_call` journal record after each attempt, for reports and for `RestoreRun`. `agency catalog resume` uses `RestoreRun`; `agency run` has no resume and does not use it. A call cut off before its record was written is not counted. | The calls in the run's `delivery` record, the only persisted source: appended before a call is dispatched and again with its result. |
| Admission | Call and token limits; a cap on known metered spend, which does not stop plan calls; a fallback's own cap per role. | A call limit; a dollar cap that refuses metered calls of unknown cost; a quote before each paid call, held to 110% of the cap. |

Tool calls are counted apart from model calls, by `internal/model` alone.
A `delivery` record holds no token counts or providers, so a develop call's are
unknown. A call that was started and has no result counts against the call
limit, and its unknown cost keeps a capped run from being resumed.

## Configuration

One JSON file, decoded strictly: unknown keys, trailing data and a second JSON
value are errors. It declares `agents`, `skills`, `tools` and `workflows`, plus
optional `llm`, `roles`, `limits` (calls, tokens, cost and tool calls per run), `authority`, `team`, `context`,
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

A tool is declared under `tools` in the configuration and granted to agents by
ID in their `tools` list. A declaration with only an `id` and `description` is
listed but cannot be called; the model runtime refuses to start if an agent
names one. A declaration with a `command` can be offered to a model.

The engine hands a runtime a `CallTool` function, the only way to run a tool.
It refuses (wrapping `workflow.ErrToolRefused`) every call in dry-run mode,
every tool the agent did not declare, and every tool with no registered
implementation. `agency run --runtime model` registers the command tools;
dry-run and `serve` without `--execute` register none, so no tool ever executes
there, and no executable has to exist.

### The model loop

`internal/model` offers an agent only the tools it declares. It calls the
model, and while the response asks for tools it runs each call through
`CallTool`, returns the results, and calls again. The final response is
validated as an artifact exactly as before.

- Every model call, including each of the loop, counts toward the run's call,
  token and cost limits. A retried attempt counts too, and so does the usage of
  a response that was refused.
- Every requested tool call counts toward `limits.max_tool_calls_per_run`
  (default 20, negative is rejected), refused ones included, so a model cannot
  loop on refusals. A response that asks for more calls than remain runs none
  of them and fails the run.
- A refused, invalid or failed call is journaled and returned to the model as
  an error result so it can adapt. A journal write failure, cancellation, or an
  exceeded limit ends the run.
- Retries re-send a model request only. A tool is never re-executed by a retry.
- Tool output reaches the model labeled as untrusted evidence, and the
  instructions say so.
- The provider adapters keep each assistant turn as an opaque `State` and
  replay it unchanged with the results (Claude: the content blocks, thinking
  blocks included; OpenAI: the output items, reasoning items included). A
  response that stops for any reason other than a complete answer or a
  complete request for tools is an error.

### Command tools

```json
{
  "id": "read-note",
  "description": "Print one of the note files.",
  "command": {
    "read_only": true,
    "executable": "cat",
    "args": ["--"],
    "workdir": "data",
    "timeout_seconds": 5,
    "max_output_bytes": 8192,
    "env": ["LANG"],
    "params": [
      {"name": "file", "type": "string", "description": "The note file to print.",
       "required": true, "enum": ["release-notes.txt", "known-issues.txt"]}
    ]
  }
}
```

| Field              | Meaning                                                                                                                                                                                                                                                                                     |
|--------------------|---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| `read_only`        | Required, must be `true`. The engine cannot prove that a command changes nothing; this is the operator's statement, and the operator who declares a command is responsible for it. Configurations without it do not load.                                                                   |
| `executable`       | An absolute path, a path relative to the configuration file, or a bare name. A bare name is looked up on the operator's `PATH` once, when the model runtime starts; a result relative to the working directory is refused. Relative paths are never resolved against the working directory. |
| `args`             | Fixed leading arguments.                                                                                                                                                                                                                                                                    |
| `params`           | What the model may supply, in argv order after `args`.                                                                                                                                                                                                                                      |
| `timeout_seconds`  | Default 30, at most 600.                                                                                                                                                                                                                                                                    |
| `max_output_bytes` | Per stream (stdout, stderr), default 65536, at most 1 MiB.                                                                                                                                                                                                                                  |
| `env`              | Names of environment variables to pass through.                                                                                                                                                                                                                                             |
| `workdir`          | Relative to the configuration file; defaults to the configuration file's directory.                                                                                                                                                                                                         |
| `in_repo`          | Run in the target repository given with `--repo` instead (exclusive with `workdir`); fixed `args` may use `{base}`, `{head}` and `{pr}`. See [sdlc.md](sdlc.md). Without it a tool never sees `--repo`.                                                                                     |

A param has `name` (lowercase), `type` (`string`, `integer` or `boolean`),
`description`, `required`, and for strings `enum`, an anchored `pattern`
(`^...$`, RE2, matched against the whole value) and `max_length` (bytes,
default 256, at most 4096). With `flag` (for example `--mode`) a value becomes
the single argv element `--mode=value`, and a boolean becomes `--flag` when
true. Without `flag` a string or integer is a positional argument; positional
params must be required, so later ones never shift. Declarations are
validated when the configuration loads, and the schema offered to the model is
generated from them.

Security properties:

- The command is started from an argument list with `os/exec`, never a shell.
  The model chooses no executable and no flag name.
- Arguments are validated against the declaration: unknown or missing
  parameters, wrong types (`1.5` or `"1"` for an integer), invalid UTF-8, NUL
  and other control characters, empty strings, over-long values, enum or
  pattern mismatches, and, for positional params, values starting with `-`.
- Only `LC_ALL=C` plus the variables named in `env` (as set when the runtime
  started) reach the command. Provider API keys are not passed unless a
  declaration lists them, which it should not.
- Stdin is empty. Stdout and stderr are each kept up to the limit in memory;
  the rest is counted and dropped, and the result says so
  (`stdout_truncated`, `stderr_truncated`, `stdout_bytes`, `stderr_bytes`).
- On timeout or cancellation the whole process group is killed (Unix; on other
  platforms only the command itself). When the command ends, for whatever
  reason, anything left in its process group is killed too; output pipes a
  descendant still holds are waited for at most two seconds, so it cannot hang
  a run. A program that deliberately starts its own session escapes this.
- The result is a JSON object with `exit_code` (-1 if the command did not exit
  normally), `timed_out`, `stdout` and `stderr`. A nonzero exit or a timeout is
  an error result: the model sees both the output and the error.
- `validate` and `plan` check declarations only. They do not look for the
  executable, because dry-run must not need it. `run --runtime model` resolves
  every executable used by an agent, and checks `workdir`, before the first
  model call.
- The HTTP catalog lists a tool's `id` and `description` only, not its command.

Known limits: the working directory and executable are trusted, so a command
that can read secrets, or is not really read-only, is the operator's
responsibility. Process-group handling is not available on Windows.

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
- Provider calls never follow redirects: a 3xx response is an error, so an API
  key is never sent anywhere but the configured endpoint.
  Credentials come from environment variables (`ANTHROPIC_API_KEY`,
  `OPENAI_API_KEY`, `OPENROUTER_API_KEY`, or the variable named by
  `api_key_env`), never from the configuration. Each provider sends only its
  own key to its own host; configuration naming another provider's default
  variable is rejected. A missing key fails before any model call.
- Plan providers (`codex`, `claude-code`) run a role through an official CLI on
  a subscription plan, with read-only tools, no API credentials in the CLI's
  environment, and no access to agency's tools (a role with tools cannot use
  them). Before each such call the runtime reads the plan's quota and, at the
  role's `quota_switch_percent` (default 90) or on a reported limit, serves the
  call from the role's `fallback` API provider instead; unknown quota proceeds
  on the plan. Plan calls cost no dollars and are journaled with `billing:
  "plan"`; the fallback's calls count against the dollar cap. See the README.
- It refuses to run without a journal (`journal_dir` or `--journal`).

The runtime's second entry point, `Answer`, carries out one step of a workflow
([ADR 0008](adr/0008-external-workflows.md)). It routes, limits, retries, runs
tools and journals as `Execute` does, in the same per-run ledger, adding `step`
and `state` to the records. Unlike `Execute`, it takes the agent's own
instructions, the workflow's input and earlier steps' outputs (as untrusted
evidence), and accepts one JSON object with `outcome` (one of those the step
declares), `reason` and `output` (the content produced). No outcome is special:
`blocked` does not stop anything, and an error means the step has no outcome.
The caller records the answer and releases the ledger when the run ends. Nothing
calls `Answer` yet.

## HTTP API

`agency serve` listens on `127.0.0.1:8090` by default. Without `--execute` it
uses the dry-run runtime. It then has no authentication, so keep it on a
loopback address.

| Request                                                              | Response                                                                                        |
|----------------------------------------------------------------------|-------------------------------------------------------------------------------------------------|
| `GET /api/health`                                                    | `{"ok":true,"mode":"dry-run"}`                                                                  |
| `GET /api/manager/{agents,skills,tools,workflows}`                   | The configured catalog.                                                                         |
| `POST /api/manager/runs` with `{"workflow":"...","objective":"..."}` | The run, synchronously (one minute limit). Unknown workflow: 404. Failed run: 500 with the run. |

Without `--execute`, runs are not retained by the server, and `serve` opens no
journal.

### Executing workflows

```
agency serve --execute --journal DIR [--catalog FILE] [--listen ADDR] [--max-agents N]
```

This serves the `Host` of `internal/flowrun`, so that a program in any language
can register workflows, start runs and look at them. **Its runs call real
models, which can cost money.** It is refused unless the operator's file sets a
[daily cap](catalog.md#daily-cap). It listens on loopback only: any other
address is refused, also one without a host such as `:8090`. `--config` is not
used. A journal has one such server at a time. On a signal the server stops, then
the host closes, and the next start carries on with the unfinished runs.

[`openapi.json`](openapi.json) describes these requests and answers in OpenAPI
3.1, and a test keeps it in step with the code; the server does not serve it.
[`examples/python-worker/`](../examples/python-worker/README.md) uses the API
from Python, without anything from Go.

**Tokens.** There are two, in `agency/serve` under `$XDG_STATE_HOME` or
`~/.local/state`, and the log names the files:

| File | For | Good for |
| --- | --- | --- |
| `token` | clients and workers | Every request but those of the operator, which give 403. |
| `operator-token` | the operator, and [`agency runs`](#the-operators-commands) | Every request. |

Each is made, with mode 0600, if there is none, and kept over restarts. To change
one, delete its file and start `serve` again. A file that is a symlink, is not
yours, is open to your group or others, or does not hold one token of at least 26
letters or digits is refused, and so are two equal tokens. Give a worker only
`token`. A process of your own user can read both files: the two tokens keep
apart what a program is given, not what it can reach. There is no token for each
worker: any of them can claim any offered step.

**Every request** needs a `Host` header naming `localhost` or a loopback address,
and must have no `Origin` header (else 403): no web page uses this API, and there
are no CORS headers. All but `GET /api/health` need
`Authorization: Bearer TOKEN` (else 401).

| Request | Answer |
| --- | --- |
| `GET /api/health` | `{"ok":true,"mode":"execute"}` |
| `GET /api/v1/workflows` | `{"workflows":[...]}`: those of the catalog and the registered ones. |
| `POST /api/v1/workflows` with a [bundle](catalog.md#registered-workflows) of at most 1 MiB | 201 if new, 200 if it was there: `{"id","version","created"}` |
| `GET /api/v1/runs` | `{"runs":[...]}` |
| `POST /api/v1/runs` | 201 if new, with `Location`; 200 if repeated: the run. |
| `GET /api/v1/runs/{id}` | The run with `input`, `outputs`, and `approval` and `work` if it has them. |
| `GET /api/v1/usage` | What was used today against the daily cap. |

A start is one JSON object:

```json
{"request_id": "article-42", "workflow": {"id": "article", "version": "1"}, "input": {}}
```

`request_id` is required: 1 to 63 letters, digits, `.`, `_` or `-`, the first a
letter or digit. A client that got no answer sends the same request again and
gets the same run, also after a restart. The same ID with another workflow,
version or input (white space aside) is refused; a request that was refused
leaves no trace, and its ID can be used again. The version is always named.
`input` is optional and at most 10 MiB. A run that began and failed at once is a
run: 201, with its status.

`outputs`, of a run and of a claim, maps the name of a state to its result,
`{"outcome": "...", "reason": "...", "output": ...}`, without `output` if there
is none. It is not the bare output.

`approval` and `work` have `name`, `state`, `step` and `outcomes`. `work` adds
`attempts`, `lost` and, while it is claimed, `worker` and `expires`. Neither
holds a claim token.

#### Worker steps

A worker is a process, in any language, that carries out the
[worker steps](catalog.md#worker-steps) of runs: it looks for an offer, claims
it, does the work and reports. `STEP` is the number of the step, so that a late
request does not act on a later one.

| Request | Body | Answer |
| --- | --- | --- |
| `GET /api/v1/offers`, with `?worker=NAME` or without | | `{"offers":[...]}`, each with `run_id`, `workflow`, `worker`, `state`, `step` and `attempt` |
| `POST /api/v1/runs/{id}/steps/STEP/claim` | `worker`, `seconds` | The offer, `workflow_version`, `claim`, `expires`, `outcomes`, `input`, `outputs` |
| `POST /api/v1/runs/{id}/steps/STEP/renew` | `claim`, `seconds` | `{"expires"}` |
| `POST /api/v1/runs/{id}/steps/STEP/report` | `claim`, `outcome`, `reason`, `output` | `{"ok":true}` |
| `GET /api/v1/events` | | [A stream of events](#events) |

Only with the operator's token:

| Request | Body | Answer |
| --- | --- | --- |
| `POST /api/v1/runs/{id}/steps/STEP/decide` | `outcome`, `reason` | `{"ok":true}`: decides an approval. |
| `POST /api/v1/runs/{id}/steps/STEP/offer` | `by`, `reason` | `{"ok":true}`: offers a lost step again. |
| `POST /api/v1/runs/{id}/steps/STEP/settle` | `by`, `reason`, `outcome`, `output` | `{"ok":true}`: finishes a lost step. |
| `POST /api/v1/runs/{id}/resume` | none | `{"ok":true}`: takes up a failed run again. |

- `worker` in a claim names the process, and `by` the operator: 1 to 200
  characters, not blank, without control characters. The `worker` of an offer is
  the name the workflow gives.
- `seconds`, for how long the claim holds, is optional: a whole number from 1 to
  3600, by default 300.
- `output` is optional and any JSON value, of at most 10 MiB. `reason` of
  `report` and `decide` is optional. `reason` of `offer` and `settle` must not be
  blank, and that of `settle` is also the reason of the result.
- A body is one JSON object with no other field and no key twice, of at most
  64 KiB, and for `report` and `settle` as much as a start.
- Apart from those two limits, a result is stored as one
  [value](catalog.md#large-content) of outcome, reason and output, which is at most
  10 MiB too: an output that nearly fills its limit is refused with 413.
- `claim` is the secret of the claim. Only the answer to `claim` holds it.

The same report, decision or settlement again is a 200, so a worker that got no
answer sends it again. A **409 to `renew` or `report` tells the worker to stop**:
the step is no longer its own.

A claim whose answer was lost cannot be asked for again. Nobody holds its
secret, so it expires, and counts as one of the step's attempts. A step whose
last allowed claim expired is `lost` and waits for the operator.

From offer to report, with `curl` and `jq`:

```sh
TOKEN=$(cat "${XDG_STATE_HOME:-$HOME/.local/state}/agency/serve/token")
API=http://127.0.0.1:8090/api/v1
auth="Authorization: Bearer $TOKEN"

offer=$(curl -sS "$API/offers?worker=build" -H "$auth" | jq -c '.offers[0] // empty')
[ -n "$offer" ] || exit 0
step=$API/runs/$(jq -r .run_id <<<"$offer")/steps/$(jq -r .step <<<"$offer")

work=$(curl -sS --fail "$step/claim" -H "$auth" -d '{"worker":"builder-1","seconds":600}') || exit 1
claim=$(jq -r .claim <<<"$work")
jq .input <<<"$work"   # Do the work; renew with "$step/renew" if it takes long.

curl -sS "$step/report" -H "$auth" \
  -d "$(jq -n --arg c "$claim" '{claim:$c, outcome:"built", reason:"tests pass", output:{commit:"abc123"}}')"
```

#### Events

`GET /api/v1/events` is a stream of server-sent events, so that a client need not
ask over and over:

```
event: ready
data: {}

event: runs
data: {"run_ids":["..."]}
```

`ready` comes once the server watches: a client that reads the state after it
misses nothing. `runs` names runs that changed, which covers a step that waits
for a worker. It is a hint: changes can be told together, and there are no event
IDs and no replay. A client that lost the stream connects again and reads the
state. Every 20 seconds without a change a comment line is sent. Each write has
10 seconds. There are at most 64 streams at once (else 429), and a signal ends
them at once.

#### Errors

Errors are `{"error":"..."}`:

| Code | When |
| --- | --- |
| 400 | A body or field is not as expected. |
| 401 | The token is missing or wrong. |
| 403 | The `Host` header is not local, there is an `Origin` header, or a request of the operator was made with the client and worker token. |
| 404 | No such workflow, version, run or path; a step that is not a plain number. |
| 405 | Wrong method. |
| 409 | The ID is the catalog's, the version is registered with other content, or the request ID was used for another request. Or the present state does not allow it: the step is not offered or not a waiting approval, the run is not carried out or not failed, the step is claimed, paused, lost or not lost, the claim ended, or it was decided or finished otherwise. |
| 413 | The body, input or output is too large. |
| 422 | Refused by the rules, or an outcome that the step does not declare. |
| 429 | Too many streams of events. |
| 500 | Anything else. The cause is in the log. |
| 503 | The host is closing. |

#### The operator's commands

`agency runs` is for a server on this computer, `127.0.0.1:8090` unless
`--server` says otherwise:

```
agency runs list|show [RUN] [--json]
agency runs decide RUN [--step N --outcome X] [--reason TEXT]
agency runs settle RUN --outcome X --reason TEXT [--output-file FILE] [--step N]
agency runs offer  RUN --reason TEXT [--step N]
agency runs resume RUN
```

- It reads the operator's token from the state directory, makes none, and sends
  it only to a loopback address, through no proxy and after no redirect. It sends
  it to whatever listens there: on a computer with other users, check that the
  port is your server's.
- `decide` in a terminal shows the outputs and asks, and refuses `--outcome`.
  Otherwise `--step` and `--outcome` are both required, so that nothing is
  decided that was not looked at.
- `--step` is a plain decimal number: `010` is refused.
- `settle` and `offer` act on the lost step, and fail if there is none or
  `--step` is another one. `--output-file` holds one JSON value. **`offer` may
  repeat what the lost worker did.**
- **`resume` calls real models and can cost money.**

#### A start by hand

```sh
TOKEN=$(cat "${XDG_STATE_HOME:-$HOME/.local/state}/agency/serve/token")
curl -sS http://127.0.0.1:8090/api/v1/runs \
  -H "Authorization: Bearer $TOKEN" \
  -d '{"request_id":"article-42","workflow":{"id":"article","version":"1"},"input":"Rust and Go"}'
```

Adding an MCP transport should expose the same service operations rather than
a parallel workflow engine.
