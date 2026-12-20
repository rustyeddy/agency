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
| `kind` | `run`, `step`, `model_call` or `tool_call`: lowercase letters, digits and underscores. |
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

  Records written before `usage_reported` existed have no such field and
  always carry `input_tokens`, `output_tokens` and `cost_usd`. Read their zeros
  as "zero or unknown": a failed call recorded 0 even when the provider had
  billed for it. The change is additive, so `schema_version` stays 1.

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
