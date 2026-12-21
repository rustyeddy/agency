# Journal format

The journal is an append-only record of what a run did. It lives in
`internal/journal` behind a narrow `Journal` interface, and the only
implementation today is a directory of immutable JSON files. The engine reports
progress to a `workflow.Observer`, and `journal.Observer` writes it. A failed
journal write fails the run closed and no further agents run.

Set the directory with `journal_dir` in the configuration file (relative to the
file) or `agency run --journal DIR`, which wins. `agency run` records only when
a directory is set. `--runtime model` refuses to start without one.
`agency serve`, `plan` and `validate` never open a journal.

## Records

A record is one immutable revision of a logical object:

| Field | Meaning |
| --- | --- |
| `id` | Stable logical ID. |
| `kind` | `run`, `step`, `model_call`, `tool_call` or `repo_check`: lowercase letters, digits and underscores. |
| `revision` | Counts up from 1. |
| `revision_id` | Globally unique name of this exact revision, `<id>@<revision>`. |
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
  `results`, and `error` or `stop_reason` when present.
- `step`, ID `<run id>/<agent id>`: one per agent step, including failures and
  stops. The payload has `run_id`, `agent_id`, `role`, `status` (`succeeded`,
  `stopped`, `failed` or `canceled`), `output`, `error`, the start and finish
  times, and `skills`: each skill's `id` and the `sha256` of the instructions
  the agent was given.
- `repo_check`, ID `<run id>/repo-check`: written by `agency run --repo` after
  the run: the repository (`host/owner/repo`), base branch and commit, pinned
  and current head, `stale`, the review `verdict`, why it is incomplete, and the
  number of truncated reads. See [sdlc.md](sdlc.md).
- `model_call`, ID `<run id>/<agent id>/call-<n>`: one per provider attempt,
  written by the model runtime. The payload has the provider, model, call and
  attempt numbers, `status` (`ok` or `error`), `error`, `usage_reported`, and
  `input_tokens`, `output_tokens` and `cost_usd` when known.

  `usage_reported` is `true` when the provider reported token usage for the
  attempt, including a response `agency` refused (cut off, refusal, pause,
  invalid tool calls, no text): that usage is billed, counts against the run's
  limits, and is recorded with `status: error`. It is `false` for a connection
  failure, timeout, HTTP error or response with no usage; the token counts and
  `cost_usd` are then omitted, meaning unknown, not zero. `cost_usd` is also
  omitted when the role's `input_usd_per_mtok` and `output_usd_per_mtok` do not
  cover the tokens used. A successful response with no usage still fails
  (`status: error`, `usage_reported: false`). Usage counts
  as reported when there is at least one token; if the provider gave only one of
  the two counts, the other reads as 0.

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
  (unknown), and a reported 0 is recorded as 0.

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
  `started_at`, `finished_at` and `duration_ms`. Environment values are never
  recorded. A refused call has no output. A call is recorded after it
  finishes, so a process that dies mid-call leaves no record of it.

  A read agency makes itself, before a plan provider's call, as evidence for the
  CLI has `evidence: true` and `model_call: 0`, plus `billing`, `provider`, `model`
  and `role` of the plan call it served, so `agency metrics` attributes it to that
  call and not to metered API use.

Records of other kinds are unchanged, and journals written before `tool_call`
existed remain readable.

## Files

```text
<dir>/journal.json                        {"journal_schema_version":1}
<dir>/records/<kind>/<id>/<revision>.json one file per revision (id is path-escaped)
<dir>/revisions/<revision_id>.json        hard link to the same file
<dir>/.tmp/                               scratch space for writes
```

A revision is written to a synced temporary file and hard-linked into place,
which fails rather than overwriting. The `revisions/` link makes revision IDs
globally unique. Files are indented JSON, safe to read and diff but not to edit.
`Open` refuses a `journal.json` whose version it does not understand.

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
`--by run|workflow|agent|role|model|served|billing`; filter with `--run ID`, `--since`
and `--until` (UTC dates, inclusive, by the run's start); `--json` (or
`--format json`) prints JSON.

It reads the latest revision of each record, so revisions and `revisions/` links
never count twice. Every attempt counts, failed, retried and refused ones
included: `ATTEMPTS` are provider attempts, `CALLS` are logical calls (first
attempts) and `RETRIES` are the rest. A figure is shown with its coverage, as in
`162 (5/8)`: the sum covers the 5 of 8 attempts that recorded it, and unknown
values are left out, never added as 0. In records without `usage_reported`, a
zero count or cost is read as unknown. The estimate (`cost_usd`, from the prices
configured at the time) and the provider-reported cost (with its unit) stay in
separate columns and are never mixed or repriced. `--by billing` separates `plan`
attempts (tokens and time, no cost) from `api` ones and from `unknown` ones (plan-provider
attempts whose plan billing was not confirmed), and the `PLAN` and `FALLBACK`
columns count attempts billed to a plan and attempts that replaced a used-up plan. Model and tool time are sums
of recorded call timestamps and can overlap; wall time is a finished run's start
to finish, and an unfinished run is counted as such with no duration. Prompts,
outputs, tool arguments and errors are never printed.
