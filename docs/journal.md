# Journal format

The journal is an append-only record of what a run did. It lives in
`internal/journal` behind a narrow `Journal` interface, and the only
implementation today is a directory of immutable JSON files. The engine reports
progress to a `workflow.Observer`, and `journal.Observer` writes it. A failed
journal write fails the run closed and no further agents run.

Set the directory with `journal_dir` in the configuration file (relative to the
file) or `agency run --journal DIR`, which wins. `agency run` records only when
a directory is set. `--runtime model` refuses to start without one.
`plan`, `validate` and `agency serve` without `--execute` never open a journal.
[`agency serve --execute --journal DIR`](architecture.md#executing-workflows)
opens one, and records hosted runs in it.

## Records

A record is one immutable revision of a logical object:

| Field | Meaning |
| --- | --- |
| `id` | Stable logical ID. |
| `kind` | `run`, `step`, `model_call`, `tool_call`, `repo_check`, `delivery` or `workflow`: lowercase letters, digits and underscores. |
| `revision` | Counts up from 1. |
| `revision_id` | Globally unique name of this exact revision, `<id>@<revision>` (`delivery` adds `.<writer>`). |
| `schema_version` | Record schema version, currently 1. |
| `created_at` | When the represented event began. UTC, nanosecond precision. |
| `recorded_at` | When the journal stored it. |
| `supersedes_revision_id` | Required for revisions after the first, forbidden on the first. |
| `payload` | The JSON body. |

Re-delivering an identical record is a no-op. A record that contradicts a stored
one (same identity with different content, a reused revision ID, or a
`supersedes_revision_id` that is not the stored predecessor) is a
`journal conflict` error, and a revision with no stored predecessor is an
error. A correction is a new
revision, and old revisions are never rewritten.

## Kinds

- `run`, ID `<run id>`: revision 1 `running` when the run starts, and revision 2
  with the final status. A run whose process died stays at revision 1, so
  interrupted runs remain visible. The payload is the engine's `Run`: `id`,
  `workflow`, `objective`, `mode`, `status`, `started_at`, `finished_at`,
  `elapsed_ns` (revision 2 only), `results`, and `error` or `stop_reason` when
  present.
- `step`, ID `<run id>/<agent id>`: one per agent step, including failures and
  stops. The payload has `run_id`, `agent_id`, `role`, `status` (`succeeded`,
  `stopped`, `failed` or `canceled`), `output`, `error`, the start and finish
  times, `elapsed_ns`, and `skills`: each skill's `id` and the `sha256` of the
  instructions the agent was given.
- `run` and `step` of [`agency catalog run`](catalog.md#run), which records the
  same kinds. Its `run` payload has `id`, `workflow`, `workflow_version`,
  `objective` (the input), `mode` `catalog`, `status` (`running`, then
  `finished`, `failed` or `canceled`), the times, `elapsed_ns`, an empty
  `results` and `error`. With `--repo` it has `repository`, `base_branch` and
  `base_commit`.

  Revision 1 also has what [a resumed run](catalog.md#resuming-a-run) needs:
  `bundle`, an object with the `description`, `workflow`, `agents` and `skills`
  of the bundle, and `input`, the JSON input, absent if there is none. Later
  revisions do not repeat them. Each session, the first run and every resume,
  appends a `running` revision (the first session's is revision 1) and a final
  one, which adds `final_state` and `steps` (agent and approval steps begun).
  Each supersedes the one before. The exception is a resume of a run whose saved
  state is already an end state: it takes no step and appends only the final
  revision. A session whose process died has no final revision. `started_at` stays that of revision 1. The final `elapsed_ns` is the
  sum over all sessions; it is absent if an earlier session has no final
  revision, as its time is unknown.

  Its step ID is `<run id>/step-<n>`, written when the step ends, failed ones
  included, before the workflow moves on. A step that is carried out again
  writes the next revision of the same ID. The payload has `run_id`, `step`,
  `state`, `kind` (`agent` or `approval`), `name`, `role` and `skills` for an
  agent, `status` (`succeeded`, `failed` or `canceled`), `outcome`, `reason`,
  `output` (a JSON object), `error`, the times and `elapsed_ns`.

  A [hosted run](architecture.md), whose `mode` is `hosted`, also has steps of
  `kind` `worker`. Such a record is written only when the step succeeded, from
  what the saved state holds, before the workflow moves on. Its `name` is the
  worker the workflow names, its `status` is `succeeded`, and `outcome`,
  `reason` and `output` are as for an agent; `output` has the member `output`
  only if one was given, which may be any JSON value. `started_at` is when the
  last claim was made, `finished_at` is when the result was accepted, and there
  is no `elapsed_ns`. Only this kind has `worker` (who claimed it last),
  `attempt` (the number of that claim) and, if the step was lost,
  `settlements`: the operator's decisions, oldest first, each with `by`,
  `reason`, `time` and `offered` (whether it was offered again rather than
  finished). A claim that expires and a step that is offered again write no
  record of their own.

  The state of these runs is not in these records. It is in the `catalog-runs`
  directory below the journal directory, a store of the durable runner with one
  instance per run, named by the run ID.

  A run of the workflow host (`internal/flowrun`) is recorded in the same way,
  with `mode` `hosted`, and its state is in the `hosted-runs` directory instead.
  Such a run may have several `running` revisions in a row, as closing the host
  writes no final one and the next host appends another. Every revision of a run
  of a [registered workflow](catalog.md#registered-workflows) has `registered`,
  `true`, which is otherwise absent. Revision 1 of a run that a
  [request with an ID](architecture.md#executing-workflows) began has `request`:
  `{"id", "sha256"}`, the digest of the workflow ID, version and input without
  white space. One write keeps the request and the run.

  The `input` of a `run` record and the `output` of a `step` record can be a
  [reference](#content) instead of the value. Revision 1 has `input_stored`,
  `true`, if its `input` is one; without it the `input` is the value, whatever it
  looks like. `objective` is empty for a stored input: it is the input as text
  only if the input is in the record.
- `workflow`, ID `<workflow id>@<version>`: a version registered with the
  workflow host. It has revision 1 only, `created_at` is when it was registered,
  and the payload has the `description`, `workflow`, `agents` and `skills` of
  the bundle.
- `repo_check`, ID `<run id>/repo-check`: written by `agency run --repo` after
  the run: the repository (`host/owner/repo`), base branch and commit, pinned
  and current head, `stale`, the review `verdict`, why it is incomplete, and the
  number of truncated reads. See [sdlc.md](sdlc.md).
- `model_call`, ID `<run id>/<agent id>/call-<n>`: one per provider attempt,
  written by the model runtime. `<n>` counts attempts across the run, so
  `call` is the run's Nth attempt and `attempt` the 1-based attempt within its
  logical call. The payload has the provider, model, call and attempt numbers,
  `attempt_kind`, `status` (`ok` or `error`), `error`, `usage_reported`,
  `usage_complete`, and `input_tokens`, `output_tokens` and `cost_usd` when
  known. A call made for a workflow step also has `step` (the number of the step
  in its run) and `state` (the state of the workflow); other calls have neither.

  **Usage presence.** Each token count is recorded exactly as the provider
  stated it: present (a reported `0` is recorded as `0`) or omitted (unknown).
  A missing count is never filled in as 0, and one count never stands in for
  the other. `usage_reported` is `true` when the provider reported at least one
  count; `usage_complete` is `true` when it reported both. This holds whether
  or not `agency` accepted the response: a refused response (cut off, refusal,
  pause, invalid tool calls, no text) keeps its counts, which are billed, count
  against the run's limits, and are recorded with `status: error`. A connection
  failure, timeout, HTTP error or response with no usage has
  `usage_reported: false` and no counts.

  Token limits can only be enforced on complete usage, so a response that is
  otherwise acceptable but lacks either count fails (`status: error`). Whatever
  was reported still counts: a partial count is added to the run's token total
  and recorded. An explicit `0` for both counts is complete usage: the call
  succeeds and counts 0 tokens (it still counts as a call). `cost_usd` needs
  both counts, and is omitted when either is unknown or when the role's
  `input_usd_per_mtok` and `output_usd_per_mtok` do not cover the tokens used.

  Records written before `usage_complete` existed could not tell a missing
  count from 0: a count was written only when the total was positive, and a
  count the provider left out was written as 0. Reports therefore read a 0
  count in such a record as unknown. `usage_complete` is always written in
  newer records, so its presence marks a record whose zeros are real.

  **Invalid counts.** A negative count is invalid. It is dropped before
  anything is counted and recorded as unknown (omitted), and
  `usage_invalid` names the dropped fields. It never lowers the run's token or
  dollar totals, and a call whose `input_tokens` or `output_tokens` was
  invalid lacks complete usage and fails. A stated charge and the valid counts
  of the same response are kept. Reports never count a negative count as
  known.

  **Served model.** `provider` and `model` are what was asked for. When the
  provider says what answered, the record also has `served_model`,
  `served_provider` (OpenRouter names the upstream provider that served the
  call; direct APIs do not) and `response_id`, so a charge can be traced. Each is
  omitted when not reported, and is never copied from the request. They are
  present on refused responses too.

  **Tokens.** `input_tokens` is every input token billed and `output_tokens`
  every output token billed, so the token limit counts all of them. Providers
  differ, and the adapters normalize: Claude's `input_tokens` excludes cache
  reads and writes, so its adapter adds `cache_read_input_tokens` and
  `cache_creation_input_tokens` to it; OpenAI's `input_tokens` already includes
  `cached_tokens` (and `cache_write_tokens`) and its `output_tokens` already
  includes `reasoning_tokens`. The optional `cache_read_tokens`,
  `cache_write_tokens` and `reasoning_tokens` are parts of those totals, shown
  for information and never added again. Each is omitted when not reported
  (unknown), and a reported 0 is recorded as 0. They are recorded even when
  neither total was reported. When a total is unknown, its reported parts are
  a lower bound on it, and the run's token limit counts that lower bound
  (cache reads and writes for input, reasoning for output); a known total
  already contains its parts, so they are not counted again.

  **Cost.** `cost_usd` is the *estimate*: tokens times the role's
  `input_usd_per_mtok` and `output_usd_per_mtok`, recorded as
  `estimate_input_usd_per_mtok` and `estimate_output_usd_per_mtok`. It uses one
  input price for all input, so it can be off: cached reads are usually billed
  below the input price (the estimate overstates), cache writes above it (it
  understates, for Claude by 25% on 5-minute writes), and reasoning tokens are
  billed as output, as estimated. `reported_cost` is the provider's own stated
  charge for the call, in `reported_cost_unit`, and is omitted unless stated:
  null or absent is unknown, not 0. It is recorded, and counts toward the cost
  limit, even when the provider gave no token counts (`usage_reported: false`);
  the call itself still fails then. Today it comes only from provider
  `openrouter`, from its `usage.cost`, in the unit `credits` (the direct Claude
  provider ignores the field, even from a compatible endpoint). OpenRouter says
  its base currency is US dollars, and the cost limit treats a credit as one
  dollar. `byok` records
  OpenRouter's `usage.is_byok`.

  **Cost limit.** For each call, the run's cost limit counts `reported_cost`
  when it is trustworthy, otherwise the estimate. It is not trustworthy when it
  is missing, negative, not a number, over $1000 for one call, in an unknown
  unit, or `byok` is true (OpenRouter does not say that `cost` then includes
  the upstream provider's charge, so the limit falls back to the estimate).
  A cost limit still requires positive configured prices.

  Records written before `usage_reported` existed have no such field and
  always carry `input_tokens`, `output_tokens` and `cost_usd`. Read their zeros
  as "zero or unknown": a failed call recorded 0 even when the provider had
  billed for it. The change is additive, so `schema_version` stays 1.

  **Attempts, retries and fallback.** `attempt_kind` is `first` for the first
  attempt of a logical call, `retry` for the same route again after a
  retryable error, and `fallback_switch` for the first attempt on the fallback
  after the plan hit its limit during the call. A switch is not a retry: the
  plan is never retried, and the retry count starts again on the fallback, so
  later retries there are `retry`. A call switched to the fallback before its
  first attempt (quota read at or over the threshold) is `first`, with
  `fallback_from`. Older records have no `attempt_kind`; reports infer it (a
  later attempt with `fallback_from` whose previous attempt, call `<n-1>` of the
  same agent, has none is a switch; any other later attempt is a retry).

  **Timing.** `started_at` and `finished_at` are UTC wall-clock times; the
  wall clock can be corrected while a call runs, so their difference can be
  wrong, even negative. `elapsed_ns` is the attempt's duration in nanoseconds,
  measured on a monotonic clock that such corrections do not affect; a measured
  0 is recorded as 0. The same holds for runs, steps and tool calls. Records
  written before `elapsed_ns` existed have only the timestamps.

  **Plan billing and fallback.** A call on a subscription plan (providers `codex`
  and `claude-code`) has `billing: "plan"` when the adapter confirmed it (a call by a plan provider that did not confirm it, for example for lack of
  subscription evidence or because the limit was hit before the login was shown, has
  `billing: "unknown"`; the field is absent only for metered API calls and older
  records); error text is
  redacted of likely secrets; the field is absent for metered API
  calls and in every older record. A plan call has no `cost_usd`, no
  `reported_cost` and counts nothing against the run's dollar cap; its tokens are
  recorded and count against the token limit. `notional_cost_usd` is Claude
  Code's client-side list-price estimate for the tokens: information, not a
  charge, and never summed with costs. `quota` is the plan's usage read before
  the call (`source`, `windows` with `used_percent`, `window_minutes` and
  `resets_at`, `limit_reached`, a provider `status` and `utilization` in its
  own unit, and `overage_status`, whether extra usage beyond the plan may be
  billed); `quota_error` says why there is none, because unknown quota is not
  "available"; `quota_reported` is what the provider said with the call. When a
  fallback served the call, `provider` and `model` are the fallback's and
  `fallback_from` (`provider/model` of the plan) and `fallback_reason` say why;
  the plan's own failed attempt, if there was one, is its own record before it.
  All of these are additive; `schema_version` stays 1.

- `tool_call`, ID `<run id>/<agent id>/tool-<n>`: one per tool call the model
  requested, written by the model runtime after the call, whether it ran or
  not. The payload has `run_id`, `agent_id`, `tool`, `model_call` (the model
  call that asked), `tool_call` (n), `call_id` (the provider's ID), the
  `arguments` as the model sent them, `status` (`ok`, `failed`, `refused` or
  `canceled`), `error`, `exit_code` (commands), `output_sha256` and
  `output_bytes` (of the result returned to the model), `truncated`,
  `started_at`, `finished_at`, `elapsed_ns` and `duration_ms` (`elapsed_ns` in
  whole milliseconds, `null` if unknown; in records without `elapsed_ns` it
  is the difference of the timestamps). Environment values are never
  recorded. A tool call made for a workflow step has `step` and `state`, as its
  `model_call` records do. A refused call has no output. A call is recorded after it
  finishes, so a process that dies mid-call leaves no record of it.

  A read agency makes itself, before a plan provider's call, as evidence for the
  CLI has `evidence: true` and `model_call: 0`, plus `billing`, `provider`, `model`
  and `role` of the plan call it served, so `agency metrics` attributes it to that
  call and not to metered API use.

- `delivery`, ID `develop-issue-<n>-<12 hex of the plan digest>-<16 random
  hex>`: the progress of one run of `develop.Deliver`, one record per run. Each
  change of state is a new revision holding the **whole** state, so the latest
  revision is all that `Resume`, `Abandon` and `Load` read. See below.
  [`agency develop`](develop.md) writes and reads it.

- `recheck`, ID `<run id>/<commit>/<tip>`: written once by [`agency develop
  recheck`](develop.md#when-the-default-branch-has-moved), only when every check
  passed on the commit merged with the default branch's tip. The payload has
  `run_id`, `repo`, `commit`, `branch` (the default branch), `tip`, `tree` (of
  the two merged), `checks` (as a delivery round's, including the output tails,
  so keep it as private), `host_checks`, `check_image` and `finished_at`.

Records of other kinds are unchanged, and journals written before `tool_call`
existed remain readable.

## Delivery runs

**Keep such a journal private.** It holds the plan text, the coder's summaries,
the reviewer's findings and the tails of the checks' output, which is whatever
the checks printed. Credentials and environment variables are not stored by
`agency`, and neither are the coder and the reviewer, which `Resume` is given
again. What a check prints or a model writes is stored as it is.

The payload is decoded strictly: an unknown `version`, an unknown or repeated
field, or a state this code could not have written is refused.

| Field | Meaning |
| --- | --- |
| `version` | Payload version, currently 1. |
| `writer` | Random token of the process that wrote this revision. |
| `plan`, `approval` | `repo`, `issue`, `base`, `body`; `plan_digest`, `approver`, `approved_at`. |
| `checks`, `check_options` | `argv` and `timeout_ns` of each; `image`, `timeout_ns`, `host`, `podman_path`, `go_cache`. |
| `format` | The format commands, as `checks`. Omitted if there are none. |
| `author` | `name` and `email` of the commits. |
| `limits` | `max_calls`, `max_usd` (0 is no cap), `timeout_ns`, and `max_rounds`, the rounds of the whole run, omitted if 3. |
| `sessions` | One per worktree: `path`, `branch`, `start` commit, random `token`. |
| `rounds` | `stage`, `summary`, `deletions`, `commit`, `checks` (`argv`, `exit_code`, `commit`, `stdout_tail`, `stderr_tail`, `error`) and `verdict`. |
| `calls` | `role`, `billing` (`plan`, `metered`, or empty or other for unconfirmed), `cost_usd`, `model`, `served`. |
| `step` | What was about to start: `worktree`, `coder`, `checks`, `review` or empty. |
| `active_ns` | Running time of all sessions up to this record. |
| `outcome`, `reason` | Empty until the run ends. |
| `override` | An [operator override](develop.md#override-a-blocked-review): `operator`, `reason`, `at`, `commit`, `round` and `findings`. With it, `outcome` is `approved`, the last round stays `blocked` with its verdict, and `findings` must be exactly that verdict's blocking ones. Omitted otherwise. |
| `round_workflow` | `sdlc-round/1` for a run driven by the [round workflow](sdlc.md#embedded-durable-rounds). Omitted otherwise. |
| `moving` | For such a run, the SHA of a commit recorded before the branch is moved to it, until its round records it. Omitted otherwise. |
| `check_starts` | For such a run, how often the checks were started. Omitted while zero. |

`round_workflow` is in the first record of a run, so it is there before any
effect and survives the recovery of an admission. A run without it was recorded
before the workflow: it is read and can be abandoned, and `resume` refuses it;
the payload version is still 1. An unknown value is refused, as is a record with
the field by a build that lacks it.

A revision's record, of kind `revision`, has the same payload, and the same field
before its first effect. Its ID also names its rounds, apart from those of the
run it revises.

A round's `stage` is empty (not committed), `committed` (no result yet),
`check_failed` or `blocked`.

A round's `format` holds what its format commands did, shaped as its `checks`;
the `commit` of each is the one the round started from. It and the top-level
`format` are omitted when empty, so a run without format commands is recorded as
before and the payload version is still 1. A build without these fields refuses
a record that has them.

A round's `deletions` are what became of its coder's [requests to delete
files](develop.md#deleting-a-file): `path` as the coder wrote it and, if it was
not deleted, `refused`, why. Those of a dropped round that changed nothing are
added to the round before it. It is omitted when empty, so other records are as
before and the payload version is still 1. A build without this field refuses a
record that has it.

A round's `rerun` is there if its checks were run again, after one failed and
the coder changed nothing: `checks`, the results of the first run, the failed one
last, and `reason`, that coder's summary. The round's own `checks` are of the
second run. At most one round of a run has it, and only a committed one. It is
omitted otherwise, so other records are as before and the payload version is
still 1. A build without this field refuses a record that has it.

A call's `model` is the model asked for, and `served` the one the provider says
answered; `served` is never taken from the request. Each is omitted when not
known, as for a call that was cut off. A recorded name is a letter or digit, then
at most 99 letters, digits, `.`, `_`, `:`, `/` or `-`; anything else is recorded
as empty, and a record holding one is refused. The payload version is still 1:
records without these fields stay readable, and a build without them refuses a
record that has them.

**Write-ahead.** A revision is appended before a worktree is made, before each
model call and before the checks, and after each of them. If an append fails,
the step does not start, the run ends and that process writes nothing more. An
approval is returned only after it was recorded. If the journal stored the
final record and still reported an error, the run is recorded as approved
though the caller was given no approval; `Load` shows it.

A call is recorded as made when it is started. One that was cut off stays with
an empty `billing` and a null `cost_usd`: unknown, never zero. A paid call of the
[paid fallback](develop.md#paid-fallback) starts that way too and has `billing:
"metered"` once it returned. That the fallback was asked for is not recorded.
`metered` is a new value of an old field, so the payload version is still 1.

**Fencing.** `writer` differs between processes, so two of them can never write
the same revision as one idempotent delivery: the second gets a journal
conflict, stops without an approval and writes nothing more. So resuming a run
whose first process is still alive is safe for the result, but may cost an extra
model call. `Abandon` stops a live process the same way, at its next record.

**Outcomes.** `approved`, `blocked`, `failed` and `abandoned` are final, except
that an operator override appends `approved` to a `blocked` run, and that
`Resume` takes up a `blocked` run that is given [more
rounds](develop.md#more-rounds-for-a-blocked-run); a revision is never taken up
and keeps two fix rounds. A run
with no outcome (its process died, or the journal failed), `interrupted`,
`limit` or `stopped` can be resumed or abandoned. `stopped` is an error that may
be temporary; `failed` is one that is evidence the result or its billing cannot
be trusted, or that must happen again ([develop.md](develop.md#runs)). Records
written before `stopped` existed keep `failed`, and stay final. A build that does
not know `stopped` refuses such a record.

**Resume** verifies the approval, the origin and that the recorded commits are
there and form one chain from the plan's base. It never uses, cleans or deletes
an old worktree or branch: it makes a new worktree on `<branch>-r2`, `-r3` and
so on, at the last committed round. There, every file that differs from the
plan's base is given its committed bytes, whatever checkout converted it to, so
that checks see what was committed; files unchanged from the base stay as
checked out. A symlink that differs from the base is not made by `agency`: if
checkout did not make it as committed (with `core.symlinks=false`, say), the run
stops before any check or review. A committed round without a result is
checked and reviewed again; a round that was not committed is done again.
Calls, cost and running time carry over. `MaxCalls`, `MaxRounds`, `MaxUSD` and
`Timeout` may be raised, never lowered (a run without a dollar cap may be given
one if every recorded call is `plan`); `MaxRounds` is at most 10, and a
revision always has two fix rounds. A record with more than 3 rounds is refused
by a build without `max_rounds`. Time while a run was
stopped does not count, and neither does the time between the last record and a
crash. The time it takes to check a run before going on counts; if it uses up
what is left, nothing is written. If the `agency` process is killed, a model
call it had started can go on by itself until it finishes or times out. It
still uses the plan, and a coder's edits go to the old worktree only.

**Admission.** `agency develop start` also saves, in the durable store
`<journal>/sdlc-admit/`, what a new run is pinned to before its worktree is
made, so that a later `start` can [recover an interrupted
creation](develop.md#runs). It is not part of the run's records, which are as
before; runs without one are never recovered that way.

**Validation.** `agency develop start` and `resume` save, in the durable store
`<journal>/sdlc-validate/`, each committed candidate's SHA and check commands
before its checks and review. A resumed round that is validated again runs fresh
checks and review under a new instance. An unfinished action is left as it is and never replayed. The
delivery journal remains the only record of calls and cost.

**Rounds.** A run or revision with `round_workflow` also has an instance in the durable store
`<journal>/sdlc-round/`: the current round, candidate, feedback, intended commit
and state. It includes check output tails and findings, so keep it as private as
the run's records. The order of writes is the delivery record first, then the
workflow's result, so an unfinished step is [reconciled](develop.md#runs) from
the record and Git. For that, each run of the checks is counted and each commit
named (`moving`) in the record before it takes effect, and no verdict is kept of
a review that failed afterwards with an error that may be temporary. `resume`
may append such a record for a commit that it makes during recovery, before the
new session is recorded. A record with `call`s but no saved rounds is refused by
`resume`.

**Abandon** appends the outcome `abandoned` and deletes nothing. Its report, and
`Load`'s, list each session's worktree and branch and whether the path still
exists. Those worktrees may hold uncommitted edits.

## Files

```text
<dir>/journal.json                        {"journal_schema_version":1}
<dir>/records/<kind>/<id>/<revision>.json one file per revision (id is path-escaped)
<dir>/revisions/<revision_id>.json        hard link to the same file
<dir>/.tmp/                               scratch space for writes
<dir>/host.lock                           locked by the workflow host
```

The [workflow host](architecture.md#executing-workflows) holds an exclusive
`flock` on `host.lock`, an empty file, from before it reads the journal until it
is closed, so that a journal has one host at a time.

A revision is written to a synced temporary file and hard-linked into place,
which fails rather than overwriting. The `revisions/` link makes revision IDs
globally unique. It is made first, so a process that died in between leaves a
file under `revisions/` without its record: a leftover, which means nothing.
Files are indented JSON, safe to read and diff but not to edit.
`Open` refuses a `journal.json` whose version it does not understand.

## Content

[`agency catalog run`](catalog.md#large-content) stores a JSON value larger than
4 KiB once, in `<dir>/content/<sha256>.json`, and puts a reference in its place,
in the records and in the saved state:

```json
{"$content": {"sha256": "64 lower-case hex digits", "size": 18023}}
```

`size` is in bytes, and the file holds exactly the bytes the digest is of. A
value that is an object with the top-level key `$content` is stored whatever its
size, so no text of a model or worker can pass for a reference. Records written
before this have their values in them, and stay as they are.

The directory is shared by all runs of the journal, and nothing removes a file
from it. It holds inputs and outputs: keep it as private as the records.

## Limitations

- One writer process per directory. Concurrent writers are only protected by
  the no-overwrite guarantee on each revision.
- The filesystem must support hard links.
- There is no backup, retention or export tooling.

## Compatibility

`internal/journal/testdata/old-engine` is a journal frozen from a dry run of the
engine before it was moved into this repository. `compat_test.go` opens a copy
and reads every run and step record, so a change that breaks reading existing
journals fails the tests.

## Reading a journal: `agency metrics`

`agency metrics --journal DIR` summarizes a journal without writing, locking or
creating anything (a missing directory is an error). Group with
`--by run|workflow|agent|role|model|served|billing|step`; filter with `--run ID`, `--since`
and `--until` (UTC dates, inclusive, by the run's start); `--json` (or
`--format json`) prints JSON. A group of `--by step` is
`<run id> / <step> / <state>`, from the `step` and `state` of the `model_call`
and `tool_call` records; calls without them are `(unknown)`. A tool call takes
those of its model call, or its own if it matches none.

It reads the latest revision of each record, so revisions and `revisions/` links
never count twice. Every attempt counts, failed, retried and refused ones
included: `ATTEMPTS` are provider attempts, `CALLS` are logical calls (first
attempts), `RETRIES` are same-route attempts after a retryable error and
`SWITCHES` are attempts that moved a call from its plan to the fallback when the
plan hit its limit during the call. Every attempt is exactly one of these, so
`ATTEMPTS = CALLS + RETRIES + SWITCHES` (`calls`, `retries` and
`fallback_switches` in JSON). `FALLBACK` (`fallback_attempts`) counts every
attempt a fallback served in place of a plan, whatever its kind, and overlaps
the other columns by design. A figure is shown with its coverage, as in
`162 (5/8)`: the sum covers the 5 of 8 attempts that recorded it, and unknown
values are left out, never added as 0. Input and output tokens each have their
own coverage (`input_token_coverage`, `output_token_coverage`), so a partial
report adds the count it has; `token_coverage` counts attempts that recorded
both. In records without `usage_reported`, a zero count or cost is read as
unknown, and in records without `usage_complete` a zero count is.
`INCOMPLETE USAGE` (`incomplete_usage_attempts`, `incomplete_usage_tokens`)
counts attempts recorded with `usage_complete: false`, which failed because an
input or output total was missing or invalid (no usage at all included), and
the tokens they still counted against the run's token limit: the same lower
bound the runtime charged, the known totals plus, for a missing total, its
known details (cache reads and writes for input, reasoning for output).
Complete attempts are never counted. Records without `usage_complete` cannot
say, so they are left out rather than guessed; `incomplete_usage_coverage`
(the table's `(known/of)`) counts the attempts that could be classified. The estimate (`cost_usd`, from the prices
configured at the time) and the provider-reported cost (with its unit) stay in
separate columns and are never mixed or repriced. `--by billing` separates `plan`
attempts (tokens and time, no cost) from `api` ones and from `unknown` ones (plan-provider
attempts whose plan billing was not confirmed), and the `PLAN` and `FALLBACK`
columns count attempts billed to a plan and attempts that replaced a used-up plan.

Durations come from each record's `elapsed_ns` (monotonic), and a recorded 0
is a known 0. Older records without it fall back to the difference of their
timestamps; those values can be distorted by a clock correction, and the
report counts them (`model_time_from_timestamps`, `tool_time_from_timestamps`,
`wall_time_from_timestamps`; the table adds "N from timestamps"). A record with
neither, or whose timestamps run backwards, is unknown. Model and tool time are
sums over attempts and tool calls: cumulative work, which can overlap and can
add up to more than the wall time. Wall time is each finished run's own
measured duration, never derived from its children; an unfinished run is
counted as such with no duration. Times are reported in milliseconds, summed in
nanoseconds and truncated once. Prompts, outputs, tool arguments and errors are
never printed.
