# agency

Tools for putting teams of AI agents to work: a general workflow engine, and
ready-made skill files for software development, content and web graphics.

- **Workflow engine:** the `agency` command, written in Go, runs an ordered team
  of agents described in a JSON file. You choose the roles, instructions (skills),
  models and read-only tools, so it suits any subject: document review, research
  or software development. It limits model calls and tokens for each run,
  and cost if you set a cap, and can journal every step.
- **Development runs:** [`agency develop`](docs/develop.md) takes a plan you
  approved for a GitHub issue to a reviewed draft pull request. To start:
  [docs/setup.md](docs/setup.md).
- **Skills:** Markdown skill files for software development, content and web
  graphics. These are separate from the engine and do not run on it.

Workflows can live in other repositories: pass their file with `--config`.

## Layout

| Path | Contents |
| --- | --- |
| `cmd/agency/` | The `agency` command: `validate`, `plan`, `run`, `serve`, `metrics`, `resolve`, `develop`, `runs`, `version`. |
| `engine/` | Public Go package: state machines with a runtime that delivers events, executes actions and runs timers, in memory. |
| `examples/state-machine/` | A separate Go module that drives `engine` through a document review. |
| [`examples/gardener/`](examples/gardener/README.md) | A separate Go module that simulates a watering check with `engine`'s runtime, a timer and a fake executor. |
| [`examples/python-worker/`](examples/python-worker/README.md) | A Python program that uses the HTTP API of `serve --execute` to start a run and carry out its worker step. |
| `internal/workflow/` | Configuration, skill loading and the workflow engine. |
| `internal/{model,llm,proc,tool,service,transport,journal,version}/` | LLM runtime, provider adapters, command tools, service, HTTP transport, journal and version. |
| `internal/target/` | The operator's repository map and the issue or pull request a command is pointed at. |
| `internal/planner/` | Has a model write the development plan of an issue, for `agency plan`; it posts nothing. |
| `internal/develop/` | Takes an approved plan to a reviewed commit on a new branch: coder, commit, checks and review in a git worktree. Its progress is journaled, so an unfinished run can be resumed or abandoned. It never pushes or merges, and deletes only a merged run's worktrees and branches, on request. [`agency develop`](docs/develop.md) runs it. |
| `internal/delivery/` | The use cases of `agency develop`; it returns data and typed errors, and the command does the asking and printing. |
| `internal/publish/` | What publishing an approved run puts on GitHub: the evidence it needs, the scan, title, body and digest. It sends nothing itself; `agency develop publish` does, once approved, through `internal/repo`. |
| `internal/strictjson/` | The duplicate-key check for JSON that must not be read two ways. |
| `examples/document-review/`, `examples/tool-use/` | Example workflows with their own skills; the second calls a read-only command. |
| `workflows/sdlc/` | Shared read-only `plan` (issue) and `review` (PR) workflows for any repository: [docs/sdlc.md](docs/sdlc.md). |
| `docs/` | [Architecture](docs/architecture.md), [skill files](docs/skill-files.md), [journal format](docs/journal.md), [plan and review](docs/sdlc.md), [setup](docs/setup.md), [develop](docs/develop.md) and the proposed [workflow state machine](docs/workflow-state-machine.md). |
| `skills/` | Markdown skill files for software development, content and web graphics. Not part of the Go module. |

## Build and run

Go 1.25.1 or later. No network, credentials or other checkout are needed to
build or test.

```sh
make build                    # writes build/agency
build/agency validate         # uses examples/document-review/workflow.json
build/agency plan --workflow review
build/agency run --workflow review --objective "Review the release notes" --journal /tmp/agency-journal
build/agency serve --listen 127.0.0.1:8090
build/agency resolve example 72   # needs a repository map, see below
build/agency plan example 72      # have a model write the issue's plan: preview, then asks before posting it
build/agency plan example 72 --from plan.md   # post a plan you wrote, after a preview and a yes
build/agency develop start example 72 --check-image IMAGE   # plan from an issue comment: preview, then asks in a terminal; see docs/develop.md
build/agency develop merge example 72     # merge a published run after a yes; read its pull request first
build/agency develop cleanup example 72   # remove a merged run's worktrees and branches after a yes
build/agency version
```

`--config FILE` selects another configuration. `run` is a dry run by default:
it exercises the orchestration and makes no model calls. `run --runtime model`
calls the LLMs named in the configuration, which costs money. It needs a
journal (`journal_dir` in the configuration or `--journal`) and
`ANTHROPIC_API_KEY`, `OPENAI_API_KEY` or `OPENROUTER_API_KEY` for the API providers (the `codex` and `claude-code` plan providers use the CLIs' own logins). Without `--execute`,
`serve` uses the dry-run runtime and has no authentication, so keep it on a loopback address.
`serve --execute --journal DIR` instead runs the workflows of the catalog over an
authenticated, loopback-only [HTTP API](docs/architecture.md#executing-workflows);
it calls real models, which costs money. Worker processes in any language carry
out [worker steps](docs/catalog.md#worker-steps) over it. The operator decides
approvals, deals with lost steps and resumes failed runs with
[`agency runs`](docs/architecture.md#the-operators-commands):

```sh
build/agency runs list                    # of the server on this computer
build/agency runs show RUN
build/agency runs decide RUN              # shows the outputs, then asks
build/agency runs offer RUN --reason "the worker crashed"   # may repeat what it did
build/agency runs settle RUN --outcome built --reason "done by hand"
build/agency runs resume RUN              # calls real models, which costs money
```

`resolve` confirms one issue or pull request and prints it as JSON. It takes a
shortcut from the operator's [repository map](docs/setup.md#2-repository-map)
(`example 72`, `example pr 72`) or an exact GitHub URL. It is read-only. The
checkout's only `origin` must be an HTTPS or SSH URL of that repository, and its
path in the map must not contain `..`.

`develop` takes a plan you approved for an issue to a reviewed commit on a new
local branch: `start`, `resume`, `abandon`, `show`, `list`, `publish`, `merge`
and `cleanup`. It calls models and writes to your checkout's repository (a branch
and a worktree). Only `publish`, which pushes the run's new branch and opens a
draft pull request, and `merge`, which merges it, write to GitHub, and only once
you say yes in a terminal or give `--approve`. It uses the `claude` and `codex` subscription plans; a
[paid fallback](docs/develop.md#paid-fallback) to OpenRouter, under a dollar cap,
is off unless a command turns it on. See [docs/develop.md](docs/develop.md).

### OpenRouter

`"provider": "openrouter"` runs a role through
[OpenRouter](https://openrouter.ai/docs/api/api-reference/anthropic-messages/create-a-message)'s
Anthropic-compatible Messages endpoint (`https://openrouter.ai/api/v1/messages`),
authenticated with `Authorization: Bearer` and the key in `OPENROUTER_API_KEY`
(or the variable named by `api_key_env`; a variable that belongs to another
provider is refused). `model` is an OpenRouter slug:

```json
"llm": {
  "provider": "openrouter",
  "model": "anthropic/claude-sonnet-5.5",
  "max_tokens": 4096,
  "input_usd_per_mtok": 2,
  "output_usd_per_mtok": 10
}
```

The prices are examples; use the ones OpenRouter lists for the model. A cost
limit (`limits.max_cost_usd_per_run`) still needs positive prices, because the
estimate is used whenever OpenRouter states no usable cost. The limit stays a
best-effort cap checked before each call. OpenRouter reports cost in credits,
which agency treats as US dollars (OpenRouter's base currency; not yet
confirmed against a real call). No `HTTP-Referer` or `X-Title` header is sent,
so nothing identifies you or your app to OpenRouter beyond the key. The journal
records the model and provider that answered and the reported cost; see
[docs/journal.md](docs/journal.md).

### Plan providers: Codex and Claude Code

`"provider": "codex"` and `"provider": "claude-code"` run a role through the
official CLIs (`codex`, `claude`), which must be on `PATH` and signed in with a
subscription plan. They are billed to the plan's included usage, not per token:
no API key, no prices and no `max_tokens` are accepted for them, and their calls
never count against, and are never stopped by, `limits.max_cost_usd_per_run` (only the fallback's metered calls are); call and token limits apply to all. Tokens still count against
`max_tokens_per_run`.

```json
"roles": {
  "Reviewer": {
    "provider": "codex",
    "model": "<model name>",
    "timeout_seconds": 300,
    "quota_switch_percent": 90,
    "fallback": {
      "provider": "openrouter",
      "model": "anthropic/claude-sonnet-5.5",
      "input_usd_per_mtok": 2,
      "output_usd_per_mtok": 10
    }
  }
}
```

`claude-code` has the same shape. `fallback` is optional, must be an API provider
(`claude`, `openai` or `openrouter`) with its own positive `input_usd_per_mtok` and
`output_usd_per_mtok` (validation refuses a fallback without both), and its calls are
metered and count against the run's dollar cap. `quota_switch_percent` defaults to 90.

**How each CLI runs.** No shell, an explicit argument list, the prompt on standard
input (never on the command line), a timeout (default 300 s), bounded output, a process
group that is killed with the call, and a minimal environment: `PATH`, `HOME`, `USER`,
`LOGNAME`, locale and temp-dir variables, `XDG_*`, the CLI's own config directory
(`CODEX_HOME`, `CLAUDE_CONFIG_DIR`), TLS (`SSL_CERT_*`) and proxy variables, and nothing
else. API credentials (`OPENAI_API_KEY`, `CODEX_API_KEY`, `ANTHROPIC_API_KEY`,
`ANTHROPIC_AUTH_TOKEN`, `CLAUDE_CODE_OAUTH_TOKEN`, endpoint overrides and the like) are
never passed on, so a CLI can only use the plan login it holds itself. An empty
allowlist result is an empty environment, never the parent's. The working directory is
an empty temporary directory, or with `--repo` a clean snapshot of the pinned commit (the
pull request head, else the base commit) written into a temporary directory outside the
checkout straight from the commit's blobs (`git ls-tree` and `git cat-file --batch`, not
`git archive` or a checkout, so repository-controlled `.gitattributes` such as
`export-ignore`, `export-subst`, eol or filters cannot hide or alter files). It holds
regular files and their executable bit; symbolic links, submodules and `.git` are left
out. The snapshot is removed after the run. agency
never reads a credential file. Error text from a CLI or the app server is passed through a
redactor (sk- keys, bearer tokens, JWTs, GitHub tokens, `*KEY/TOKEN/SECRET=value`) before it
reaches the journal; this is a safety net over free text.

- **codex:** `codex exec -m MODEL -s read-only -c web_search="disabled" -c
  sandbox_workspace_write.network_access=false --ephemeral --skip-git-repo-check
  --ignore-user-config --ignore-rules --json -`. The read-only sandbox stops shell
  commands from writing, web search is disabled and sandbox network access is switched
  off explicitly (keys from Codex's configuration reference), even though the user
  configuration is ignored. Before every call agency runs `codex login status`
  (no model call) and requires the line `Logged in using ChatGPT`; an API-key login,
  a failed command or any other output refuses the run. The real output was checked
  on a ChatGPT login only; the API-key wording was not observed, and any text other than
  the ChatGPT line is refused.
- **claude-code:** `claude -p --output-format stream-json --verbose --restricted
  --tools=Read,Grep,Glob --allowedTools=Read,Grep,Glob --permission-mode dontAsk
  --no-session-persistence --disable-slash-commands --strict-mcp-config`: read and
  search tools only, no Bash, edits, web or MCP, and user settings ignored. A run whose
  init message lists any other tool is refused.

**What the CLIs can reach.** The snapshot is a working directory, not a sandbox
boundary. Claude Code is confined to its working directories by `--restricted`, which is
the CLI's own control; Codex's read-only sandbox forbids writes but can still read files
outside the snapshot that the operator's account can read. Neither is a promise that the
CLI read only the pinned commit.

**Tools and guarantees.** These CLIs run their own tools, not agency's. agency's
guarantees about its own tools (pinned reads, failed-read evidence, the review verdict
guard) cover only calls made through agency's tools. For a plan provider that means only
the evidence agency pre-reads for it (below); what the CLI reads from its snapshot with its
own tools is not recorded or guarded, so a verdict rests on the pre-read evidence plus
whatever else the CLI looked at. A plan role may still
list `tools`: they are never given to the CLI (and its instructions do not mention them),
but its API fallback receives them, so a review served by the fallback inspects the pinned
repository through agency's read-only tools with the usual guards. Configuration
validation requires a `fallback` on a plan role that lists tools. A tool conversation that
begins on the fallback stays on it.

**Reviews on a plan provider.** The CLI cannot call agency's tools, so before a plan call
agency reads the evidence itself, through the role's own tools and the same wrapper the
verdict guard watches: the reads the agent declares under `evidence` (a tool and its
arguments, which may use `{pr}`, `{issue}`, `{base}` and `{head}`; the shipped Planner
reads `issue-view` with `{issue}`, the shipped Reviewer `pr-view`, `pr-checks` and
`pr-diff`), or, with no `evidence`, every tool of the agent that takes no parameters.
After the pull request's own text is read, up to three
issues named there by `closes`, `fixes`, `resolves` or `refs #N` are read too (tool
`issue-view`). The output goes into the CLI's prompt under a "Pinned evidence"
heading that says it is agency's record, with `[TRUNCATED]` or `[FAILED]` marks. The reads
are journaled as `tool_call` records (`model_call: 0`) and count toward the tool-call cap,
so a diff read in full, a failed read or a truncation affects the verdict exactly as it
does for an API provider: `NO BLOCKERS` is still reachable, and a failed or cut-off read
downgrades it. A ready plan is likewise reported `INCOMPLETE` when its issue was never
read, or a read failed or was cut off. The CLI's own reading of the snapshot is extra context and is not part of
that record. When the fallback serves the call from the start, no pre-read happens; it
reads through the tools itself, and the guard counts only those reads. When the plan
hits its limit after the pre-reads, the fallback is sent the same "Pinned evidence", so
the reads the guard counts are always reads that the call producing the verdict received.

**Per-fallback dollar cap.** A fallback may set `max_cost_usd`, its own per-run cap
summed over every agent of the role that names it (it needs prices). It is enforced
before each fallback call alongside `limits.max_cost_usd_per_run`; when it is spent the
call fails with a journaled `max_cost_usd` reason, and other roles' fallbacks are
unaffected.

**Plan billing is checked, not assumed.** Before every Claude Code call agency
asks `claude auth status --json` (no model call; it keeps only `loggedIn`,
`authMethod` and `apiProvider`; a nonzero exit or a timeout refuses the run) and refuses
anything but a logged-in first-party claude.ai subscription login (auth method `claude.ai`).
When a `claude setup-token` token is used instead (`TokenEnv` in the Go API), only the auth
method `oauth_token` is accepted; that alone does not prove a subscription, since a pay-per-use
Console account can also be signed in with an OAuth token
([authentication docs](https://code.claude.com/docs/en/authentication)). In both cases it
requires affirmative evidence in the run itself:

- the init message's `apiKeySource` must be exactly `none` (no API key; the session uses
  the login that `auth status` confirmed). A real call on a Pro subscription
  (Claude Code 2.1.353, 2026-12-20) reported `none`, not `oauth`. Any other value (an API
  key, a helper, `oauth`), or a missing or malformed init message, refuses the result;
- a `rate_limit_event` must say `isUsingOverage: false`. A call that used extra usage
  (billed beyond the plan), or that reported no such event, is refused, even when the
  same output reports a limit, and never moves to the fallback. That refusal comes after
  the call: any extra usage it used is already spent, and only its result is discarded.
  What keeps calls off extra usage beforehand is the switch threshold on the previous
  call's windows (below), and turning extra usage off for the account; `overageStatus`
  is journaled with each snapshot;
- with a setup token only, a `rate_limit_event` must also report a plan usage window: a
  `unifiedWindows` entry named `five_hour` or `seven_day` with a `utilization` of zero or more
  and a `resetsAt` above zero. Without one the result is refused. A reported limit is still a
  quota error, so the fallback may serve it, but without a window it is not counted as a plan
  call. This assumes, from what has been observed, that these windows are plan limits: no
  documentation was found that says a Console OAuth login never reports them. It is also
  checked after the call, so it refuses the result but cannot undo a charge.

A non-empty line on the CLI's standard output that is not a JSON object (a plain-text warning, say) refuses
the call by design, including read-only `--runtime model` calls.

A refused call is not journaled as a plan call. `total_cost_usd` is a client-side
estimate, recorded as `notional_cost_usd` and never counted as a charge. Not yet seen on
a real call: the value an API-key login reports, and an event with
`isUsingOverage: true` (both are refused either way).

**Quota and fallback.** Before each call on a plan provider agency reads the quota
(no model call) and then:

| Quota | Result |
| --- | --- |
| any window at or above `quota_switch_percent`, or the plan says its limit is reached | the fallback serves the call; without a fallback, a reached limit fails the call and a high percentage still uses the plan |
| below the threshold | the plan serves the call |
| cannot be read | unknown is not "available" and not "exhausted": the plan serves the call, the journal records why there is no snapshot, and a limit error still switches |

If the plan reports its limit during a call (a limit error, or for Claude Code a
rejected rate-limit event), the call is served once by the fallback, never retried on
the plan, and fails with the error when there is no fallback. The switch and its reason
are journaled on the fallback call. A refusal on billing or tool policy (an API-billing indication, a
login that cannot be confirmed as the plan, tools outside the read-only set) is terminal
and checked first: it never switches to the fallback, even when the same output also
reports a limit.

- **codex:** the app server (`codex app-server`, experimental) answers
  `account/rateLimits/read` with the plan's primary and secondary windows; only that
  method and `initialize` are called. If that fails, the newest `rate_limits` object in
  `$CODEX_HOME/sessions` (default `~/.codex/sessions`), by its event timestamp across
  the recent session files (not by file modification time), is used when its windows
  have not reset; agency's own runs are `--ephemeral` and write no log, so this reflects the
  operator's interactive use. The percentage rule uses the CLI's default `codex` bucket.
- **claude-code:** Claude Code has no way to read plan usage ahead of a call, but each
  call's `rate_limit_event` reports its `unifiedWindows` (`five_hour`, `seven_day`), each
  with a `utilization` fraction of 1 and a reset time. agency keeps the last plan call's
  windows and uses those that have not reset as the next call's quota, as percentages,
  so `quota_switch_percent` applies from the second call of a process on; the first call
  has unknown quota. A rejected status, overall or of a window, skips the plan until the
  reported reset time.

Quota and error recognition for the CLIs' limit messages is a phrase match over
documented and observed wording ("usage limit", "hit your ... limit", ...); a different
wording is a plain failure, not a switch.

Agents can call tools under `--runtime model`: a tool with a `command` is a
read-only executable the operator declares, run without a shell, with a
timeout, bounded output and an explicit environment. Dry runs and `serve`
without `--execute` never execute tools. See [Tools](docs/architecture.md#tools), and
`examples/tool-use/` for a workflow that reads a file with `cat`.

`make help` lists the make targets. `make install` builds `agency` and copies it
to `~/go/bin`, creating the directory if needed; set `INSTALL_DIR` to use
another one (`make install INSTALL_DIR=/usr/local/bin`). That directory must be
on your `PATH`. The default `--config` is a path relative to the working
directory, so outside this repository pass `--config` explicitly.

Running the example with its configured journal writes into
`examples/document-review/journal/`, which is gitignored.

## Checks

```sh
make check
```

runs `gofmt` (`fmt-check`), `go vet` (`vet`) and `go test -race` (`test`).

CI ([`check.yml`](.github/workflows/check.yml)) runs `go mod tidy -diff` and
`make check` on every pull request and every push to `main`, with a read-only token
and no secrets. CodeQL also runs on pull requests. Some tests run only locally: the
real-Podman tests (`AGENCY_PODMAN_TESTS=1`) and the live model tests
(`AGENCY_LIVE_CLAUDE=1`, which need a login).
