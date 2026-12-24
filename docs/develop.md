# `agency develop`

Takes a plan you approved for an open issue to a reviewed commit on a new
branch: a model writes the code in a new git worktree, the repository's checks
run, and another model reviews the commit, with at most two fix rounds.
**Nothing is pushed, merged or deleted.** An approval is a model's advice about
one commit, not permission to merge it.

## What it needs

- The repository in your [repository map](../launcher/README.md#repository-map),
  with a full clone whose only `origin` is that repository.
- `git`, `gh` (signed in), `claude` and `codex` on `PATH`, both CLIs signed in on
  a subscription plan.
- Rootless Podman with local images for the coder and, unless checks run on the
  host, for the checks. Images are never pulled.

## Start

Write the plan to a file, then look at what you would approve:

```sh
agency develop start example 72 --plan plan.md --check-image localhost/checks
```

This prints the issue, the base commit, the checks and where they run, the
limits, the plan and a digest. It writes nothing. To approve and run it, give
the same command with the digest:

```sh
agency develop start example 72 --plan plan.md --check-image localhost/checks --approve DIGEST
```

The digest covers the repository, the issue number, the base commit and the
plan. If the plan or the base changed since you read it, the run is refused:
review it again. The digest does **not** cover the checks' image, `--host-checks`,
the limits or the issue's title and text; check those on the command you run.
`--approver` names who approves (default: your user name).

The target is written as for `agency resolve`. It must be an open issue.

**Base.** The tip of the repository's default branch on GitHub. Your
`origin/<branch>` must be at that commit; run `git fetch origin` yourself.

**Plan.** At most 64 KiB of UTF-8. Control characters other than newline and
tab (a carriage return too) and Unicode format characters, such as bidirectional
overrides and zero-width spaces, are refused, so that nothing you approve is
hidden from you.

**Checks** come from the base commit, never your working tree: `checks` in
`.agency.json`, or, if it names none, `make check` when the Makefile has a
`check` target. They run without a shell and are split on spaces, so a check
with quotes, variables, pipes, globs or a leading `NAME=value` is refused: put it
in a script or a make target.

**Where checks run** is `--check-image`, or else the map's `container`, in
Podman. `--host-checks` runs them on your machine instead, and needs
`"trust_host_checks": true` for the repository in the map. Trust alone does not
select the host.

## What is and is not isolated

| Part | Runs | Can reach |
| --- | --- | --- |
| Coder (Claude Code) | In Podman | The network, and your Claude login or the token named by `--claude-token-env`. It has file tools only, no shell. |
| Checks | In Podman, no network | The worktree and the repository's git directory (read-only). |
| Checks with `--host-checks` | On the host, **no isolation** | Everything you can: files, network, stored credentials. They run code no one has reviewed. |
| Reviewer (Codex) | On the host, tools off | The plan and the diff are sent to OpenAI. |

The details and limits of each are in the Go documentation of
[`internal/develop`](../internal/develop) (`go doc ./internal/develop
ClaudeCoder`, `RunChecks`, `CodexReviewer`).

Prefer `--claude-token-env NAME`, where the variable holds a token made by
`claude setup-token`; without it the container is given your stored login file,
writable. `--coder-image` names another image for the coder.

## Limits

`--max-calls` (default 6, coder and reviewer together) and `--timeout` (default
2h) are of the whole run, resumed sessions included. There is no dollar cap and
no paid fallback yet: a plan that reaches its quota ends the run as `limit`.

## Runs

```sh
agency develop list
agency develop show RUN_ID
agency develop resume RUN_ID [--max-calls N] [--timeout D]
agency develop abandon RUN_ID
```

`start` and `resume` print the run's report as JSON once the run has a name,
whether or not it succeeded, and exit with an error unless it was approved. A
`cost_usd` or `metered_usd` of `null` means unknown, not zero. For a call with
`"billing": "plan"`, `cost_usd` is only the CLI's estimate; nothing was charged.

| Outcome | Meaning | Can be resumed or abandoned |
| --- | --- | --- |
| `approved` | The checks passed and the review approved. | No |
| `blocked` | A check or a blocking finding remains after the fix rounds. | No |
| `failed` | The result or its billing cannot be trusted, or trying again must end the same way. | No |
| `abandoned` | You gave the run up. | No |
| `stopped` | Any other error, which may be temporary. | Yes |
| `interrupted` | You stopped it (Ctrl-C included). | Yes |
| `limit` | Time, model calls or a plan's quota ran out. | Yes, with a higher limit if one of yours ran out |
| none | The process died, or the journal could not be written. | Yes |

`failed` is, for example: the coder or a check moved `HEAD` or the branch or
changed files it must not; the coder made a nested repository or new ignored
files; the diff is binary, too large or not text; or a model CLI was refused
because of an API key, extra usage, tools outside its set, or because it
finished normally without showing that the plan paid. `stopped` is, for example: Podman or an image is missing, a check
could not be run, a model CLI crashed, the login was not confirmed before the
call, the review answer could not be read, or the coder changed nothing. When
there is doubt, a run is `stopped`. A refused login still counts as a model call.

After a run you can resume, `start` and `resume` print the command on stderr.
`resume` uses the recorded plan, checks and check image in a **new**
worktree, on the run's branch with `-r2`, `-r3` and so on added; edits that were
not committed stay in the old one. The issue must still be open, and a run with
host checks still trusted. Limits may be raised, never lowered. `--coder-image`
and `--claude-token-env` are not recorded: give them again. `abandon` marks a run
given up, for good. [Journal](journal.md#delivery-runs) has the rules.

The same plan on the same base has the same branch name, so it cannot be started
twice in one checkout.

## Where things are kept

Under `$XDG_STATE_HOME/agency` (a relative `XDG_STATE_HOME` is ignored), else
`~/.local/state/agency`:

- `journal/`: the record of every run.
- `worktrees/<shortcut>-<issue>-<random>`: one for each session. Remove them with
  `git worktree remove` when you are done; `agency` never does.

`--journal` and `--worktree` name other places; give `--journal` to every command
that should see those runs. The journal must be outside the checkout.

**Keep the journal private.** It holds the plan text, what the models wrote and
the end of the checks' output, whatever they printed. The default one is under
a directory made so that only you can read it; one you name with `--journal` is
made with ordinary permissions.
