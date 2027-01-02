# `agency develop`

Takes a plan you approved for an open issue to a reviewed commit on a new
branch: a model writes the code in a new git worktree, the repository's checks
run, and another model reviews the commit, with at most two fix rounds unless
you [give a run more](#more-rounds-for-a-blocked-run).
`start` and `resume` push nothing. Only three commands, which you run yourself,
write to GitHub, each only after your [yes or `--approve`](#asking-and-naming-a-run):
[`agency plan`](#writing-and-posting-a-plan) posts a plan as a comment on the issue,
[`publish`](#publish) pushes the run's new branch and opens a draft pull request,
and [`merge`](#merge) marks that pull request ready and merges it. **Nothing is
merged except by `merge`, and nothing is deleted** except by it and
[`cleanup`](#clean-up), again only after your yes or `--approve`. The one
exception is a file of the run itself that its coder [asks to have
deleted](#deleting-a-file). A model's
`APPROVE` is advice about one commit, not permission to merge it: read the pull
request first.

Each round is one coder call, a commit, the checks and, if they all passed, a
review. A failed check or a blocking finding goes to the coder in the next round,
and a coder that changes nothing ends the run, with one exception, **once in a
whole run**. After a failed check, which may have had nothing to do with the
change (a flaky test, say), a coder that leaves the worktree exactly at the
commit gets the checks run once more on that commit. If they pass, the review
follows, and both the reviewer, which decides for itself whether the change can
cause that failure, and the pull request are told. If a check fails again, it is
given back to the coder, and a coder that changes nothing then ends the run. The
second run of the checks makes no model call and takes no fix round; the coder
call that changed nothing counts toward `--max-calls`.

The first review of a run is asked to report every problem it finds then, going
through the plan and every changed file. A later review is given the findings of
the one before: it checks that the blocking ones are fixed and that fixing them
broke nothing. Another problem it finds is reported, but blocks only if it gives
wrong results in normal use, could lose data or money, or weakens security.

### Deleting a file

The coder has no tool that deletes files. It can ask for one to be deleted with
a line of its final report that begins with `DELETE FILE:`; the rest of the line
is the path, relative to the worktree, taken literally (no patterns). `agency`
deletes the file after the coder call, before the format commands and the
commit, only if all of this holds:

- it is a plain relative path, not in `.git`, with no symlink, file or nested
  repository above it;
- it is a regular file, not a symlink or a directory;
- the plan's base does not have it;
- it was not there untracked, ignored or not, before that coder call;
- it was committed by an earlier round of this run, also one before a `resume`,
  or was made in that coder call.

Everything else is refused, and left as it is; a file of the base cannot be
deleted this way. At most 20 files are looked at for one report. Emptied
directories stay, and git does not see them. `show` and `status` say `Deleted:`
or `Not deleted:` with the reason for each request, and the next round's coder
is told. A deletion that fails, for lack of permission say, ends the run as
`stopped`.

## Asking, and naming a run

**In a terminal**, `agency plan --from`, `start`, `revise`, `publish`, `merge`
and `cleanup` without `--approve` show their preview and then ask for a yes. `y` or `yes` goes on; Enter or
anything else does nothing. After a yes, everything is read and checked again
against the digest of the preview you saw, so a plan, base or pull request that
changed meanwhile is refused. Without a terminal (standard input or output
redirected, as in a script), nothing is asked: the preview prints the digest,
and you give the same command again with `--approve DIGEST`.

**A run is named** by its ID or by its issue: `resume`, `abandon`, `status`, `show`,
`revise`, `publish`, `merge` and `cleanup` take `RUN_ID` or `SHORTCUT NUMBER`, such as
`example 72`. If the issue has one run in the journal, its ID is printed on
stderr and used. If it has several, a terminal lists them and asks which;
otherwise the command fails and lists their IDs. The newest is never picked by
itself. The examples here use the short form.

## What it needs

[setup.md](setup.md) goes through this step by step.

- The repository in your [repository map](setup.md#2-repository-map),
  with a full clone whose only `origin` is that repository.
- `git`, `gh` (signed in), `claude` and `codex` on `PATH`, both CLIs signed in on
  a subscription plan.
- Rootless Podman with local images for the coder and, unless checks run on the
  host, for the checks. Images are never pulled.

## Start

Put the plan in a [comment on the issue](#the-plan-comment), then look at what
you would approve:

```sh
agency develop start example 72 --check-image localhost/checks
```

The plan can also come from a file, `--plan FILE`, which wins over any comment:

```sh
agency develop start example 72 --plan plan.md --check-image localhost/checks
```

This prints the issue, the base commit, for a plan from a comment its author,
time and URL, the checks and where they run, the limits, the plan and a digest.
Until you approve, it writes nothing. In a terminal it then asks
`Start this run? [y/N]`. Without one, to approve and run it, give the same
command with the digest. If you previewed a file, give the same `--plan FILE`
when approving; without it the plan is taken from the issue.

```sh
agency develop start example 72 --check-image localhost/checks --approve DIGEST
```

The digest covers the repository, the issue number, the base commit and the
plan. If the plan or the base changed since you read it, the run is refused:
review it again. The digest does **not** cover the checks' image, `--host-checks`,
the limits, the [paid fallback](#paid-fallback), the issue's title and text or
who wrote the plan comment; check those in the preview and on the command you
run.
`--approver` names who approves (default: your user name).

The target is written as for `agency resolve`. It must be an open issue.

**Base.** The tip of the repository's default branch on GitHub. Your
`origin/<branch>` must be at that commit; run `git fetch origin` yourself.

**Plan.** At most 64 KiB of UTF-8. Control characters other than newline and
tab (a carriage return too) and Unicode format characters, such as bidirectional
overrides and zero-width spaces, are refused, so that nothing you approve is
hidden from you. This holds for a file, and for a comment's plan after it was
[normalized](#the-plan-comment), so CRLF line endings are accepted in a comment.

**Checks** come from the base commit, never your working tree: `checks` in
`.agency.json`, or, if it names none, `make check` when the Makefile has a
`check` target. They run without a shell and are split on spaces, so a check
with quotes, variables, pipes, globs or a leading `NAME=value` is refused: put it
in a script or a make target.

**Format** is optional: `format` in `.agency.json` at the base commit lists
formatting commands, written as checks are, for example
`"format": ["gofmt -w cmd internal"]`. There is no Makefile fallback. They run
after each coder call that changed something, before that round's commit, where
the checks run, so the commit, the checks and the review see formatted code, and
a formatting slip costs no model call and no fix round. They may change only
files the run has already changed (their content or executable bit), so the base
must already be formatted: any other change, addition or deletion, or a new
ignored file, ends the run as `failed`. A formatter that keeps a cache in the
repository must have it turned off. One that fails, times out or cannot be run
does not end the run: later commands are skipped, its result is in the report,
and the commit and checks go on.

**Where checks run** is `--check-image`, or else the map's `container`, in
Podman. `--host-checks` runs them on your machine instead, and needs
`"trust_host_checks": true` for the repository in the map. Trust alone does not
select the host.

### The plan comment

Without `--plan`, the plan is taken from a comment on the issue:

- **Heading.** The first line of the comment, without trailing white space, is
  exactly `## Plan`. The plan is everything after that line.
- **Whose.** Only comments of an owner, member or collaborator of the repository
  count, as GitHub says. All others are passed over silently.
- **Which.** The newest of those counts, also if its plan cannot be used (blank,
  say, or with a hidden character): an older one is never taken instead.
- **Normalized.** CRLF becomes LF, leading blank lines are dropped, and trailing
  white space becomes one line break. So a plan file that starts and ends without
  blank lines and its comment give the same plan, and the same digest.
- **Read again** on approval: if the comment was edited so that the plan changed,
  or a newer comment holds another plan, the run is refused.

For example:

```markdown
## Plan

# Add a summary command

Issue #72. What to build and why, for a reader with no other context.

## Changes
The files, names and behavior.

## Tests
What must be covered.
```

### Writing and posting a plan

`agency plan` can have a model write the plan, on the Claude Code subscription
only:

```sh
agency plan example 72                  # write, preview, then ask
agency plan example 72 --file plan.md   # write to a new file; nothing is posted
```

Without `--file` it needs a terminal. It shows the comment and asks
`Post this plan?`; a yes posts exactly what was shown, without writing it again.
Any other answer, or end of input, saves the plan to a new private file in the
journal directory and prints its path, so you can edit it and post it with
`--from`. `--file` never overwrites a file. A generated plan that appears to
hold a secret is not posted. `--journal` names the journal directory (default
`agency/plan-journal` in the state directory).

To post a file as the plan comment, with no model:

```sh
agency plan example 72 --from plan.md
```

The file must not contain the `## Plan` line: the command adds it. The file is
checked as that of `start --plan`, and normalized as above. The preview shows the
issue, whether the repository is **public**, the whole comment and a digest.
**Without `--approve` or your yes it sends nothing.** In a terminal it then asks
`Post this plan?`. Without one, give the digest the preview printed:

```sh
agency plan example 72 --from plan.md --approve DIGEST
```

If the repository, the issue number or the plan no longer has that digest,
nothing is posted. **Every run that posts makes a new comment**, also if the same
plan is already there; no comment is ever edited or deleted. A failed post is not
retried: the comment may be on the issue all the same, so look there before you
run the command again. After posting, the comment is read back, and its link and
the `start` command are printed. If GitHub does not say that you are an owner,
member or collaborator of the repository, the command fails and says that `start`
will pass the comment over. With `--from`, no model is called, and nothing is
written locally.

`gh` alone does the same, without the checks and the preview:

```sh
{ printf '## Plan\n\n'; cat plan.md; } | gh issue comment 72 -R acme/example --body-file -
```

Only the `## Plan` line is required. The `# ` line after it becomes the
[pull request's title](#the-preview), so leave out of it what must not be there.
The coder sees the plan and the repository but not the issue, and has no shell,
so the plan must stand alone. A plan on a public repository is public: it must
hold nothing private.

The skill [`skills/sdlc-planner`](../skills/sdlc-planner/SKILL.md) describes how
an agent writes and posts such a plan.

## What is and is not isolated

| Part | Runs | Can reach |
| --- | --- | --- |
| Coder (Claude Code) | In Podman | The network, and your Claude login or the token named by `--claude-token-env`. It has file tools only, no shell. |
| Checks | In Podman, no network | The worktree and the repository's git directory (read-only). |
| Checks with `--host-checks` | On the host, **no isolation** | Everything you can: files, network, stored credentials. They run code no one has reviewed. |
| Reviewer (Codex) | On the host, tools off | The plan and the diff are sent to OpenAI. |
| [Paid fallback](#paid-fallback) | Coder in Podman, reviewer an HTTPS request | OpenRouter gets the plan, the code and the diff. |

The details and limits of each are in the Go documentation of
[`internal/develop`](../internal/develop) (`go doc ./internal/develop
ClaudeCoder`, `RunChecks`, `CodexReviewer`).

Prefer `--claude-token-env NAME`, where the variable holds a token made by
`claude setup-token`; without it the container is given your stored login file,
writable. `--coder-image` names another image for the coder.

## Limits

`--max-calls` (default 6, coder and reviewer together), `--max-rounds` (default
3: the first round and two fix rounds; at most 10) and `--timeout` (default
2h) are of the whole run, resumed sessions included. A plan that reaches its
quota ends the run as `limit`, unless you turned the paid fallback on. The
preview of `start` shows the rounds if they are not 3. A
[revision](#revise-a-published-run) always has two fix rounds.

## Paid fallback

Off unless you ask, each time:

```sh
export OPENROUTER_API_KEY=...
agency develop start example 72 --plan plan.md --approve DIGEST --paid-fallback --max-usd 3
agency develop resume example 72 --paid-fallback --max-usd 5
```

`--paid-fallback` turns it on for this command only: the run does not remember
it, so give it again on every `resume`, or that session makes no paid call. It
needs a dollar cap: `--max-usd`, or on `resume` the cap already recorded.
`--openrouter-key-env NAME` names the variable that holds your OpenRouter key
(default `OPENROUTER_API_KEY`); it must be set. `--max-usd` and
`--openrouter-key-env` without `--paid-fallback` are errors.

**What it does.** The plans are used first. When a plan call fails because the
plan's usage limit is reached, the same step is done once by the same model on
OpenRouter, billed to your key: `anthropic/claude-sonnet-5.6` for the coder,
`openai/gpt-6.2-sol` for the reviewer. That role stays on OpenRouter for the rest
of the session; the other keeps its plan. Each call, the plan's and the paid one,
counts toward `--max-calls`. Nothing else moves a role: a call refused over
billing or tool policy, or any other error, never does. A paid call that fails is
not retried and does not go back to the plan. A coder that hit its quota may
have left partial edits: the worktree is checked as after any coder call, and the
paid coder is told to continue on them.

**Your plan and code go to OpenRouter** and to the providers it routes to. The
paid coder runs in the same kind of container as the plan coder, with no Claude
login and no setup token. The key is in its environment, so the model can
possibly read it.

**What it may cost.** The cap covers the metered calls of the whole run. A call
is started only if its expected cost fits under what is left of the cap, and its
hard maximum fits under 110% of the cap less what was spent. A call that fits may
cost more than expected, but the total stays within 110% of the cap. A refused
call ends the run as `limit` and is not recorded. Once what was spent reaches
the cap no paid call starts, but plan calls go on, so paid code can still be
reviewed on your plan. For more paid calls, `resume --paid-fallback --max-usd`
with a higher cap.

- **Coder.** The CLI's `--max-budget-usd` is checked only *after* each request,
  so a call can pass it by one whole request (seen: a $0.02 budget ended at
  $0.0278). The worst request is taken to be 200,000 input tokens and 8,000
  output tokens at the highest listed rates, and the budget given is the smaller
  of what is left of the cap and what is left under the ceiling less that worst
  request. Below $0.10 the coder is not started. With current prices a cap below
  about $0.90 never starts a paid coder, and a $5 cap gives it a first budget of
  about $4.60.
- **Reviewer.** One request. Its hard maximum counts every byte of the request as
  an input token, and 16,000 output tokens; it is expected to cost a third of
  those input tokens and 4,000 output tokens.

The 110% rests on two things `agency` does not enforce. One is the CLI's behavior
as measured with Claude Code 2.1.358: its budget check, its output and context
limits, and its `total_cost_usd` matching OpenRouter's charge. A request that
breaks off midway and is sent again may be charged without the CLI counting it.
The other is that the listed prices are what is charged. For a limit that does
not depend on either, set a credit limit on the OpenRouter key itself. Prices are read from
`https://openrouter.ai/api/v1/models` (public; no key is sent) when a paid call
is about to be made, using the highest rate that applies, cache writes and
long-prompt overrides included. A missing or unusable price refuses paid use.

**Unknown costs.** If a paid call is cut off (Ctrl-C and `--timeout` included) or
does not report its cost, the cap can no longer be kept: the run ends, and it
cannot be resumed. A request that OpenRouter refused, for lack of credit say,
cost nothing, and the run can be resumed. So does a
plan call that hit its quota without confirming that the plan paid: no paid call
follows it.

## Runs

```sh
agency develop list
agency develop status example 72
agency develop show example 72
agency develop resume example 72 [--max-calls N] [--max-rounds N] [--timeout D] [--paid-fallback --max-usd N]
agency develop abandon example 72
```

These commands, and `start`, print short readable text:

- `start` and `resume`, once the run has a name and whether or not it succeeded:
  the outcome, issue and commit, the run ID, the checks and review of the last
  round that has a commit, and why the run was not approved.
- `status`: where a run left off and why. The outcome, issue and commit, the
  recorded reason, the checks and blocking findings of the last round that has a
  commit, whether a later round made none, and the run ID. It reports only what
  is recorded, not whether an unfinished run is still going.
- `show`: the full history. The same first line, the run ID, the worktree, the
  reason, and the checks and review of every round. Only blocking findings are
  listed.
- `list`: one line per run, with its ID, outcome and issue, or why its record
  cannot be read.
- `abandon`: a confirmation.

Scripts should add `--json`, which gives the JSON these commands printed before.
Previews and prompts stay text even with it, so a script should pass
`--approve DIGEST` to `start` to get only JSON on stdout. `start` and `resume`
exit with an error unless the run was approved.

In the `--json` report, a `cost_usd` or `metered_usd` of `null` means unknown,
not zero. For a call with `"billing": "plan"`, `cost_usd` is only the CLI's
estimate; nothing was charged. `"billing": "metered"` is a finished paid call.
`max_usd` is the run's cap, 0 for none.

| Outcome | Meaning | Can be resumed or abandoned |
| --- | --- | --- |
| `approved` | The checks passed and the review approved, or you [overrode](#override-a-blocked-review) the review, which is shown as such. | No |
| `blocked` | A check or a blocking finding remains after the fix rounds. | A run, not a revision, with fewer than ten rounds: resumed only with [more rounds](#more-rounds-for-a-blocked-run). Never abandoned |
| `failed` | The result or its billing cannot be trusted, or trying again must end the same way. | No |
| `abandoned` | You gave the run up. | No |
| `stopped` | Any other error, which may be temporary. | Yes |
| `interrupted` | You stopped it (Ctrl-C included). | Yes |
| `limit` | Time, model calls, dollars or a plan's quota ran out. | Yes, with a higher limit if one of yours ran out |
| none | The process died, or the journal could not be written. | Yes |

`failed` is, for example: the coder or a check moved `HEAD` or the branch or
changed files it must not; the coder made a nested repository or new ignored
files; a format command changed a file the run had not; the diff is binary, too large or not text; or a model CLI was refused
because of an API key, extra usage, tools outside its set, or because it
finished normally without showing that the plan paid. `stopped` is, for example: Podman or an image is missing, a check
could not be run, a model CLI crashed, the login was not confirmed before the
call, the review answer could not be read, or the coder changed nothing. When
there is doubt, a run is `stopped`. A refused login still counts as a model call.

A coder that changes nothing after a failed check does not end the run the first
time in a whole run: the checks get one more run on the same commit, and the
reviewer and the pull request are told. A check that fails twice is given back to
the coder. A resumed run may use that one rerun if the run has not. After a
blocked review, or when the coder undid the whole change, a coder that changes
nothing ends the run.

A run with a dollar cap and a call of unknown cost cannot be resumed, whatever its
outcome (see [Paid fallback](#paid-fallback)).

While a run is going, `start` and `resume` print its progress on stderr: a line
as each coder call, format command, check and review starts, for each commit and
verdict, and, about once a minute during a long stage, one that it is still
running. Stdout is unchanged and holds the report alone. Lines may be dropped if
stderr is not being read, and they are not a stable interface for scripts.

After a run you can resume, `start` and `resume` print the command on stderr.
`resume` uses the recorded plan, checks, format commands and check image in a **new**
worktree, on the run's branch with `-r2`, `-r3` and so on added; edits that were
not committed stay in the old one. The issue must still be open, and a run with
host checks still trusted. Limits may be raised, never lowered. A run without a
dollar cap can be given one if every recorded call was billed to a plan.
`--coder-image`, `--claude-token-env` and the paid fallback are not recorded:
give them again. `abandon` marks a run
given up, for good. [Journal](journal.md#delivery-runs) has the rules.

The same plan on the same base has the same branch name, so it cannot be started
twice in one checkout. While that branch exists and the journal has a readable
run of that plan, `start` names the run and what to do next, before any preview.
A changed plan is a new run.

**An interrupted creation.** Before `start` creates the worktree, it saves what
the run is pinned to in `journal/sdlc-admit/`: the plan's digest, the
repository, the exact base commit, the run ID, the branch and the worktree path.
If the process dies or is interrupted before the first model call, run `start`
again with the same plan and approve it (with `--approve`, or a yes at the
preview). The preview says that it continues the unfinished run, and its ID,
branch and path. No new run, branch or directory is made: a worktree that was
never begun is created, and one that was fully created and has the run's
ownership marker is used as it is. The run's recorded checks, check image and
limits apply. Limits may be raised as for `resume`; a different `--worktree`,
`--check-image` or `--host-checks` is refused. If the base or the plan changed,
the old approval is refused and the unfinished run is left alone.

**An uncertain state.** If there is something of the branch or worktree but it
cannot be shown to be fully created and the run's (no or another marker, only
the branch or only the directory, an incomplete checkout, changed files, a moved
branch), `start` stops without a model call. The error names the branch and the
path. Nothing is adopted, reset or removed: look at both and decide. A worktree
that was created and later removed is not made again.

`resume` is unchanged: it always makes a new worktree, on the `-r2` branch.

**Validations.** Before the checks and review of a committed candidate, `start`
and `resume` save its SHA and the check commands in `journal/sdlc-validate/`. A
resumed round that is validated again runs fresh checks and review under a new
instance, without calling the coder again for that commit; for a run with the
round workflow, only where the table below allows it. An unfinished action is
left as it is and never replayed. The delivery journal remains the only record of calls and cost.

**Rounds.** Every run and revision is driven by the durable round workflow, kept
in `journal/sdlc-round/`: coding, committing, validating the candidate and the
fix rounds. Each step is saved before the coder is called or Git is changed, and
the workflow is recorded before its first effect. A run recorded before the
workflow cannot be resumed: `resume` refuses it before it makes a worktree or
calls a model. `list` and `show` still read it, `abandon` gives it up, and an
approved one can be published, revised, merged and cleaned up as any other.

A coding step or a validation that ended with an
error (Ctrl-C, a limit or a quota included) has a saved result, and `resume` does
it again as described above. A commit that ended with an error before it was made
stays unfinished, as does any step whose process died or whose result could not
be saved. `resume` first verifies the run, the approval, the checkout and the
recorded commits, and then looks at what became of an unfinished step:

| Unfinished step | What `resume` does |
| --- | --- |
| Coding, no model call recorded | Does it, in the new worktree. |
| Coding, a model call recorded | Refuses: the call is not made again. |
| Commit, and it is the intended one | Takes it up, without coding or committing again. |
| Commit, the branch never about to be moved, the old worktree and index exactly as staged | Makes it, in the old worktree, then goes on. |
| Commit, anything else (the branch moved, or was moved back; the files or index changed) | Refuses. |
| Checks or review, a failure, blocking finding or approval recorded | Takes the recorded result. |
| Checks or review, neither checks nor a model call started | Validates the commit. |
| Checks or review, anything else | Refuses: neither is run again. |

The intended commit is known by its only parent, tree, message and author, saved
before it was made, and its SHA is recorded before the branch is moved to it. A
branch that merely advanced is not enough. Looking changes nothing, the index
included. A refused `resume` names the step, the worktree and the branch: look at
them, and `abandon` the run to give it up. An approval that was recorded stands:
a `resume` that finds one makes no model call and runs no check. `resume` is also
refused while another process is working on the run's rounds.

### More rounds for a blocked run

```sh
agency develop resume example 72 --max-rounds 4 --max-calls 12
```

A run that is `blocked` because its last round ended with a failed check or a
blocking review can be given another round, unless it has had ten. A revision of
a published run cannot: it always has two fix rounds. `--max-rounds` is the number of
rounds of the whole run, the first included; it must be above the number the run
has had, is at most 10 and, as the other limits, is never lowered. The run goes
on as any resumed one, in a new worktree at its last commit, with the same plan,
checks and approval. The failed check or the findings of the last round go to
the coder; the checks and the review of that commit are not made again.

Each extra round costs up to two calls, and `--max-calls` must leave two of them,
or `resume` refuses and names the lowest number that will do. After a run is
blocked, `start` and `resume` print the command on stderr if the run can have
another round, and the `override` command if
[that](#override-a-blocked-review) would take the run.

You decide whether it is worth it: a review that still blocks after two fixes
can also mean that the plan is wrong. A run that was overridden is approved and
gets no more rounds.

## Override a blocked review

```sh
agency develop override example 72 --reason "the finding is a known limit"
agency develop override example 72 --reason "the finding is a known limit" --approve DIGEST
```

For a run that is `blocked` although every required check passed on its last
commit, you can waive **all** the blocking findings of that commit's review, so
that the run can be published. It is your decision, not an approval by a model:
the review's verdict and findings stay in the journal as they were.

Without `--approve`, it only reads. It shows the run ID, the full commit SHA, the
passed checks, every blocking finding, the reason, your name and a digest, and in
a terminal it then asks. The digest covers the journal revision and everything
that would be recorded, so anything that changed since the preview, the reason
included, is refused. The operator is your user name on this machine.

It is refused unless the run is `blocked`, its last round is committed and was
blocked by its review, and each of the run's recorded checks ran on that commit,
in order, and exited 0. A failed or missing check cannot be waived, and neither
can findings one by one. A blank reason is refused.

The override adds a revision to the run's record with the outcome `approved` and
an `override` (see [Journal](journal.md#delivery-runs)). `status`, `show` and
`list` say `OPERATOR OVERRIDE`, and `--json` reports `operator_override`. Nothing
is published or merged by it. [`publish`](#publish) makes all its other checks,
and the pull request's body says that the model review blocked the commit and an
operator waived that, without your name, reason or the findings.
[`merge`](#merge) says so too in its preview.

Its limits: such a run cannot be [revised](#revise-a-published-run), and the
override gives no more fix rounds: for those, [resume the blocked
run](#more-rounds-for-a-blocked-run) instead. An older build of `agency`
refuses to read a record with an override.

## Revise a published run

After [`publish`](#publish), you can have selected feedback on the pull request
addressed. A comment alone never starts anything: you name the comments, and
there are **two approvals**, one to make the revision locally and a separate one
to publish it.

```sh
agency develop revise example 72 --review-comment 123 --pr-comment 456
agency develop revise example 72 --review-comment 123 --pr-comment 456 --approve DIGEST   # without a terminal
agency develop publish example 72                                        # its own preview and approval
```

A revision is of the pull request that the run was first published as, which
`publish` records in the journal when its own request opens it. A run without
that record cannot be revised: one published by an earlier version, or one
whose publish reused a pull request or found it after the request to open it
failed. Publishing again does not add the record, as a replacement pull request
can carry the same branch, commit, title and body as the original.

### Selecting feedback

Give at least one, and at most 20, of these flags; both repeat:

- `--review-comment ID`: an inline review comment of a **submitted** review (the
  number after `#discussion_r` in its link).
- `--pr-comment ID`: a top-level comment of the pull request (the number after
  `#issuecomment-`).

The two kinds have separate IDs. An inline comment and the review it belongs to
must both be on the current head, and its line still in the change; a reply is
taken only if the comment it replies to passes the same checks and is on the
same file and line. A top-level comment names no commit, so its
exact body is bound to the head seen in the preview. A comment that is missing,
a draft, outdated, of another pull request, over 16 KiB or unverifiable is
refused. The comments of anyone can be selected: you are responsible for what
you select.

The comments are **data** for the coder. They approve nothing and do not widen
the scope. The scope is the original approved plan plus the approved
amendments. `--amendment-file FILE` adds a clarification of your own, written
like a plan file; it is recorded apart from the plan, which does not change, and
every later revision of the run keeps it. An amendment cannot replace the plan.
If the feedback needs a material change of the plan, or rejects it, the coder is
told to change nothing and say so; the revision is then rejected and left to
you.

### The preview and the approval

The preview only reads. It shows the pull request, its head, the run's worktree
and branch, the original plan's digest, base and approver, the selected comments
with their bodies, the amendments and a digest. The digest covers all of these,
so a comment, amendment or head that changed since the preview refuses
`--approve`. `--coder-image` and `--claude-token-env` are as for `start`, and are
not covered by the digest.

It is refused unless the run is approved by its review (not by an
[override](#override-a-blocked-review)), and:

- the pull request is open, not merged, not from a fork, and on the run's
  branch;
- the branch and the pull request's head on GitHub are what was last published;
- the run's own worktree (its last session's) is still there, registered with
  git, on its branch at that commit, and clean;
- the journal records which pull request the run was published as. `publish`
  records it only when its own request opens the pull request. One it reused, or
  found after that request failed, may only look like the original, so such a
  run cannot be revised;
- no run, revision or publish of the same issue is active in this checkout, from
  any journal, home or state directory (one lock per repository and issue, in
  the checkout's git directory, shared by runs and exclusive for revisions);
- the journal holds no other unfinished run of the issue or the worktree, and no
  record of such a run that cannot be read;
- no earlier revision is unfinished or waiting to be published, and, for a run
  with host checks, the map still trusts them.

A selected comment or amendment is shown line by line, quoted; an empty last line
`| ""` is a final newline.

No new worktree or pull request is made, and nothing is reset. After your yes,
or with `--approve`, the coder works in that worktree with the run's recorded
checks, format commands, author and limits (each revision has them anew), with
the same inspection, commits and at most two fix rounds as a run, and the same
reviewer. It goes through the same [durable rounds](#runs) as a run, saved under
the revision's own ID: the first round is made on the published head and each fix
round on the candidate before it, while the review is of the whole change from
the plan's base. Each commit is reviewed as a [durable review](sdlc.md#embedded-durable-revision)
whose input is saved before the model is called. No paid fallback is used. It
succeeds only with a new commit that descends from the published head, on which
every check passed and which the review approved, while the pull request stayed
open at that head.
**Nothing is pushed.** The original plan, approval and run record are not
changed.

### When it fails

A revision that fails a check or the review, stops, or reports a needed plan
change is **rejected** and can never be published. Its worktree and branch are
left as they are, possibly with commits or uncommitted edits. Look at them. To
try again, restore the branch to the published head yourself, for example
`git -C WORKTREE reset --hard PUBLISHED_SHA`, after saving what you want to
keep, then preview again.

A revision is recorded before anything is touched. If the process stops:

- before the revision was started, approving the same digest again runs it;
- after it was started, approving the same digest again only reads what was
  recorded. A recorded end is taken. Otherwise what it did is unknown: the
  command says so and names the retained worktree, and nothing is run again. Its
  saved rounds are not resumed, no commit is adopted and the worktree is not
  reset.

An unfinished revision is never replaced by a new one. To give it up, run
`agency develop abandon RUN_ID`; it can then never be published. Nothing is
deleted: inspect the worktree, restore it as above, and preview a new revision.

### Publishing a revision

For a run with a revision, `publish` shows the existing pull request, its
branch, the **expected old commit** and the **approved new commit**, the new
commits and files, and a digest of its own. The revision's digest does not
publish. The evidence and the [secret scan](#the-preview) of the new commits are
as for a first publication, and the new commit must descend from the old one.

The branch and the pull request's head must agree, or the preview and
`--approve` are refused: GitHub can show a push on the branch before the pull
request, so preview again later.

After your yes, or with `--approve`, the pull request and the remote branch are
read once more, and the branch is fast-forwarded only if it is still at the
expected old commit, which the remote enforces in the push itself. It is never
forced to a non-descendant and never created, and no pull request is opened.
The result is read back. If GitHub already has the new commit, nothing is pushed
and success is recorded; the command says `pushed` only if its own push moved
the branch. If the push failed and both the branch and the pull request are
still at the old commit, nothing is published and you may preview again. If
what GitHub has cannot be read, or is anything else (another commit, or the
branch and the pull request disagreeing), the outcome is unknown and the command
stops.

A publish that was saved and did not finish is taken up only by approving the
same digest. One that had not started is then carried out. One that had started
only reads GitHub: the new commit there is success, and the old one means it was
not applied, which needs your approval again; anything else stays stopped.

The next revision starts from the newly published head. [`merge`](#merge) then
merges the last **published** revision, and [`cleanup`](#clean-up) is unchanged.

## Publish

```sh
agency develop publish example 72
```

This section is about the first publication of a run; see
[Publishing a revision](#publishing-a-revision) for later ones.

Shows what would be published as a draft pull request for an approved run.
**Without `--approve` or your yes it sends nothing** and writes nothing. Give
`--journal` if the run is in another one.

In a terminal it then asks `Publish this?`. Without one, to publish exactly
that, give the digest the preview printed:

```sh
agency develop publish example 72 --approve DIGEST
```

Everything the preview checks is checked again, and if the proposal no longer has
that digest, nothing is written: look at the preview again. Then it:

1. pushes the run's commit to the run's own branch, `agency/...`, which must not
   exist yet (or already be at that commit). No ref is updated, forced or
   deleted, and the default branch is never touched. It goes on only once GitHub
   shows the branch at that commit (see [the branch
   checkpoint](#the-branch-checkpoint));
2. reads the default branch's name again, looks for a pull request of the branch, and
   only if there is none opens one **draft** pull request against the default
   branch, with the title and body of the preview;
3. reads the pull request back and prints what it did.

Step 2 is durable: the request to open the pull request is sent **at most once**
for a run. Its state is saved in `journal/sdlc-publish/`, beside the [branch
checkpoint](#the-branch-checkpoint).

Nothing is approved, merged, marked ready, commented on or edited, and nothing is
written to the issue. The body starts with `Closes #N`, so **merging the pull
request closes the issue**; GitHub links the two by itself. Work in several parts
should have a sub-issue for each part, and each run is of its own sub-issue.

**Login.** The push goes over HTTPS to `https://github.com/OWNER/NAME.git` with
`gh`'s login, not your SSH key, so that login must be allowed to push. It is made
from a temporary repository that borrows your checkout's objects, so your
checkout's hooks, remotes, URL rewrites and credential helpers do not apply.

**Running it again is safe.** A branch already at the commit is not pushed again,
and an open pull request of it with the same base, head and commit, both in this
repository, whose body starts with `Closes #N`, is reused, whether or not it is
still a draft. Any other pull request for the branch, a closed one too, is
refused with its URL, as is one with another number than the run's.
If the request to open the pull request fails and one is then there, the output
says that it was found after that failure, not that this command opened it; it
must then be a draft with the previewed title.

**Reused or recorded.** The journal records which pull request the run was
published as only if GitHub's reply to this run's own request gave its number,
and the pull request, read back, is a draft with the previewed title and passes
the checks above. Only a recorded run can be [revised](#revise-a-published-run).
A pull request that was already there, or was found after a failed or unclear
request, is reused and **not recorded**: it may only look like the original.

**If it stops halfway**, GitHub may have the branch, and perhaps a pull request.
Nothing is removed. Run the same command again: it goes on from what is there
(but see below about a push that could not be verified). If the default branch
was renamed or the issue was closed meanwhile it is refused, and what is left on
GitHub is yours to remove.

- If GitHub's reply to the request was saved, the next run reads that pull
  request back again, and keeps failing until it passes the checks. It opens no
  other.
- If the request may have been sent and no reply was saved, it is **never sent
  again**, even if GitHub plainly refused it, for example for lack of
  permission. This includes a command that crashed after it saved that it was
  starting the request, though nothing may have been sent. The next run only
  looks for the pull request. If there is none,
  the command says so. You may then open the draft pull request by hand, from
  the run's branch, with the previewed base, title and body, and run the command
  again: it is reused, but not recorded, so the run cannot be revised. No
  command or flag resets this.
- The next run tries again only if the request was saved and never started, or
  was refused before it was sent, for example because a read before it failed,
  and that refusal was saved.

### The branch checkpoint

The push of the new branch is saved in `journal/sdlc-publish/`, for each run.
Before the push it holds the approved digest, the run and repository, the base
branch and commit, and the branch and commit to push. A later publish of the run
with any of these different is refused. The preview writes no record, and you
approve with the same `--approve DIGEST` as before.

Just before pushing, GitHub's branch, your local branch and the default branch's
name are read again. A branch already at the commit needs no push, and the output
says `was already there`. Anything else that does not fit is refused with
nothing written, and you may try again. The push is made once, and GitHub is
then read, whatever git answered.

- A saved push that never began is checked and made by the next approved run of
  the command.
- A push that may have begun is **never made again**. The next run only reads
  GitHub: if the branch is at the commit it goes on to the pull request. If the
  branch is missing, the command says that the branch is not verified and opens
  no pull request. This is so even if the push plainly failed, for example for
  lack of permission. To go on, push that commit to that branch yourself and run
  the command again, or develop the issue again.
- A branch that was verified and later deleted is not pushed again either: the
  command says that it is not verified.
- The command's first read of GitHub, which the preview makes too, refuses a
  branch at another commit, one that cannot be read, and a pull request without
  its branch, with that refusal's own message. Nothing is written then. The last
  read before the pull request reports a branch that is missing, at another
  commit or unreadable as not verified.

The pull request has a checkpoint of its own there, saved before anything is
sent. It holds the same as the branch's and the title, body and issue number,
and a later publish with any of them different is refused. Just before the
request to open the pull request, the branch and the default branch's name are
read once more; a default branch renamed since the push refuses it, with nothing
sent. A publication begun by an earlier version has no such checkpoint, and
first looks for an existing pull request as any other does.

### The preview

It prints the repository, the issue, the base branch and commit, the run's
branch, its commits and changed files, whether GitHub already has the branch or
a pull request for it, the title, the body and a digest of the proposal.

If the approving review left non-blocking findings, they are printed after the
body, each with its path, line and problem. They are shown to you only: they are
not in the title, the body or the digest.

The title is the plan's heading: its first line that is not blank, if that starts
with `# `, with each run of white space made one space and without a leading
`Issue #N:` of the run's own issue. If there is no such line, or what is left is
empty or longer than 120 characters, the title is
`Reviewed change for issue #N`. The heading is the only text of the plan that is
published.

The body holds no text from the issue, the plan or a model, apart from the
models' names; commit subjects and paths are shown to you only. The body says
which checks passed and where they ran, that a model reviewed the commit, which
models wrote and reviewed the change, that the commits were scanned, and that no
person has reviewed it. Under "Not checked" it always says: "The checks and the
review were of this commit on the base above, not of what was merged into the
default branch since." It shows each check command as the base commit has it,
including any path in it: GitHub already has those files. The body holds no other
file names.

**Models.** `Written by:` names each different model of the run's coder calls
once, in the order of the calls, and `Reviewed by:` the model of the last review,
whose verdict it is. A name is marked `(reported by the provider)` when the
provider said which model answered, and `(as requested; the provider did not
say)` when it did not: then it is only the model that was asked for. A name is
listed once: if the provider reported it for any of those calls, it is marked as
reported. A call with
no recorded model, one that was cut off or one of a run made before models were
recorded, is named `not recorded`.

**Scan.** A push sends every commit of the run, those of rounds that failed
their checks or review too, so each commit is searched against its own parent:
a secret that a later round removed is still found. The preview is refused, with
the number of problems and at most the first ten (commit, path, line and kind,
never the matched text), if a commit cannot be read or holds:

- in an added line, a path or a commit message, a secret of a well-known format:
  a PEM or PGP private key header, a token of GitHub, GitLab, npm or Slack, an
  AWS access key ID, or a key of Anthropic, OpenRouter, OpenAI, Google or Stripe,
  each at its real length;
- a symlink, a submodule, a binary file or a file over 1 MiB;
- any change under `.github/workflows/` or `.github/actions/`, deletions
  included, as GitHub may run a pushed workflow before anyone has read it;
- a file, unless the commit deletes it, whose name usually holds credentials:
  `.env` and `.env.*` (but `.env.example`, `.env.sample` and `.env.template` are
  allowed); `*.pem`, `*.key`, `*.p12`, `*.pfx`, `*.jks`, `*.keystore`, `*.kdbx`;
  `id_rsa`, `id_dsa`, `id_ecdsa`, `id_ed25519`; `.netrc`, `_netrc`, `.npmrc`,
  `.pypirc`, `.git-credentials`, `.htpasswd`; `credentials`, `credentials.json`,
  `.credentials.json`. Paths are compared ignoring case;
- more than 200 changed paths.

Not looked for: passwords in URLs, assignments to names such as `password`,
random-looking (high-entropy) strings, or secrets in any other format or encoded.
Lines that were already there are not searched, nor is a file over 1 MiB (which
is refused anyway). Passing the scan does not prove there is no secret. There is
**no way to ignore a problem**, by a flag, a setting or a comment in the code:
publish such a run by hand, or develop it again.

It refuses:

- a run that is not approved, or whose issue is no longer open;
- a default branch that has another name than when `.agency.json` at the base
  was written;
- a last round that did not pass exactly the checks the base names, or lacks an
  approving review of the commit, or an [operator
  override](#override-a-blocked-review) of that review;
- a local branch that is not at the approved commit, or commits from the base
  that are not one line of at most 10, or that change no file;
- commits in which the scan above finds a problem;
- on GitHub, the branch at another commit, more than one pull request for it, or
  any answer that cannot be read.

After your yes, or with `--approve`, it also refuses, before writing anything,
another digest, a pull request that cannot be reused (see above) or one whose
branch is gone, and a default branch renamed while it was reading.

A default branch that has **moved** from the run's base is not refused, as a
draft pull request merges nothing. The preview then names the new tip and says
that [`recheck`](#when-the-default-branch-has-moved) is needed before the merge.

The worktree need not exist, and your `origin/<branch>` need not be at GitHub's
tip of the default branch.

## When the default branch has moved

```sh
git fetch origin                   # in the checkout; agency never fetches
agency develop recheck example 72
agency develop merge example 72
```

An approved run was checked and reviewed on its base. Once something else is
merged into the default branch, [`merge`](#merge) refuses it. `recheck` checks
the approved commit together with the branch as it is now, so that the run need
not be developed again. It is for an approved run, published or not, and takes
the commit that `merge` would: that of the last published revision, or the run's
own. An unfinished or unpublished revision is refused. The commit never changes,
so its review, digest, pull request and cleanup stay as they are.

It:

1. reads GitHub's tip of the default branch, which you must have fetched, and
   refuses if it is the run's base or does not descend from it;
2. says so, and runs nothing, if this commit already has a recorded recheck with
   this tip. It refuses instead if that record does not show that the checks the
   tip names passed: a record is written once, so develop the issue again;
3. merges the two locally, without touching a ref, and runs the checks that the
   **tip** names on the result, in a worktree of its own that is removed again.
   They run where the run's own did: in its image, or on the host if the
   repository map still says `trust_host_checks`;
4. if all pass, records it, and prints the new commits of the default branch (at
   most 20, first parents) and the checks.

**The two together are checked, not reviewed.** No model is called, nothing is
pushed, and there is no `--approve`, as nothing leaves your computer.

Conflicts are named by file. A failed check prints the ends of its output. A
check also fails if it moves `HEAD`, or leaves a file or a submodule pointer
changed, or a file untracked (what is inside a submodule is not looked at). After
a conflict or a failed check nothing is recorded: develop the issue again on the
new base. Neither is sent back to the coder. A git configuration that names a
merge driver (`merge.*.driver`) is refused: a driver is a command, and GitHub
does not run it.

`merge` then accepts the recorded recheck of exactly this commit, branch and tip,
whose checks are those that the tip names. Its preview says when the two were
checked, and its digest covers the tip: if the default branch moves again,
neither the recheck nor the digest is of any more use, so fetch and recheck
again. A moment remains between `merge`'s last read of the tip and GitHub's
merge.

## Merge

```sh
agency develop merge example 72                    # in a terminal: preview, then "Merge this and clean up?"
agency develop merge example 72 --wait             # the same, once the checks are finished
agency develop merge example 72 --approve DIGEST   # without a terminal
```

**Read the pull request first.** Then this merges it, updates your checkout and
cleans up the run. The preview only reads, and shows the pull request,
whether it is a draft, the commit, the base, the merge method, the checks, what
the cleanup would remove and a digest. Give `--journal` if the run is in another
one.

**Both forms refuse, changing nothing, unless:**

- the run is approved, and your checkout's only `origin` is its repository;
- your `origin/<branch>` is at GitHub's tip of the default branch, and that tip
  is the run's base or has a [recorded
  recheck](#when-the-default-branch-has-moved) of the commit to merge, whose
  checks passed and are those that the tip names;
- no revision of the run is unfinished, or ready and not yet published;
- GitHub has one open pull request for it, at the commit to merge, as
  [`publish`](#publish) would reuse it (see below);
- GitHub says that it is mergeable (if it is still working that out, try again
  shortly);
- every check run of the commit is completed as `success`, `neutral` or
  `skipped`, and its commit statuses, if it has any, are `success`. More than 100
  check runs are refused. No checks at all are allowed, and shown as
  `none reported`;
- the repository allows a merge commit or, failing that, a squash;
- the run could be [cleaned up](#clean-up), with one exception: if the only fault
  is that a worktree has no [ownership marker](#clean-up), the merge is offered
  without any cleanup. The preview and the result say so, and the approval covers
  no removal.

**Which commit and pull request.** The commit to merge is that of the last
published [revision](#revise-a-published-run), or the run's own if none was
published. A published revision must still have its recorded approving review and
passed checks. A rejected revision is passed over, but the cleanup refuses any
work it left behind. If the journal records which pull request the run was
published as, only that number is taken, and GitHub's branch must be at the
commit too. A run with a revision must have that record. A run with neither is
matched by its branch, as before.

**`--wait`** delays the preview while a check is not finished, or GitHub is still
working out whether the pull request is mergeable. It looks every 15 seconds, for
at most 30 minutes, and says on stderr what it waits for. A failed check, or any
other reason to refuse, ends it at once. Just after `publish` there may be no
checks yet: if none are reported for a minute, the preview shows `none reported`,
so a repository without checks takes that minute. Ctrl-C stops the wait and
changes nothing. It is only for the preview, so it cannot be given with
`--approve`; after your yes everything is read again, without waiting. A check
that GitHub adds only after all others have finished may be missed, as without
`--wait`: look at the number of checks in the preview.

**After your yes, or with `--approve`**, if nothing that the digest covers has
changed, it:

1. saves the approved request in `journal/sdlc-merge/`, before anything is
   written to GitHub;
2. marks the pull request ready, if it is a draft, and reads it back;
3. reads the pull request, its head, the base and the checks again, and asks
   GitHub once to merge it, only if its head is still the approved commit. It is
   not retried: the pull request is then read, and only one that is merged, into
   the default branch, with that head, counts. If it is not, it may still have
   been marked ready;
4. saves the approved [local work](#the-saved-local-work) in
   `journal/sdlc-local/`, before any of it is done;
5. if your checkout is on the default branch and clean (no uncommitted change and
   no untracked file), runs `git pull --ff-only origin BRANCH` there as you
   would, with your environment, login, git settings and hooks. On another
   branch, the checkout is not touched. A dirty or divergent checkout is left as
   it is: nothing is stashed, reset or rebased;
6. removes the run's worktrees and branches, as [`cleanup`](#clean-up) does,
   ignored files included, unless the preview said that it removes nothing.

A GitHub read that gets no answer within 10 seconds is tried once more; a write
never is. After a refusal that says no merge request was sent, you can run the
same command again.

The checkout is reported as updated only if its branch is seen to have moved
forward to what was merged, or past it along GitHub's branch. A pull that
succeeds and has nothing to move, because the branch is up to date or ahead, is
reported as such.

An update of the checkout that is known to have failed, leaving the branch where
it was, does not stop the cleanup. One whose outcome is not known, for example
because it was interrupted or ran out of time, or because the pull succeeded but
its result cannot be verified, pauses the local work: nothing is
removed until the update has been [looked at](#the-saved-local-work). Any error after
the merge says that the pull request **is merged**, and names the command that
finishes the work. A new preview is refused then. If GitHub confirms the merge but gives another head
than the approved commit, the command stops, and pulls and removes nothing.
Look at the pull request, then finish with the commands that the error names:
`git pull --ff-only origin BRANCH` in the checkout, and
[`cleanup`](#clean-up). It does not turn on auto-merge, rebase or change branch
protection.

**If it stops halfway**, or GitHub's answer is lost, run
`merge ... --approve` with the **same digest**. It takes up the saved request,
even though the default branch has moved or the pull request is merged by now.
While that request is not finished, no other digest does anything:

- A request or a step that was saved and never started is carried out, after the
  same checks as before. If they no longer give the approved digest, nothing is
  sent.
- A request to mark the pull request ready that may have been sent is never sent
  again. If the pull request is seen ready and the checks still pass, the merge
  goes on; else it stops.
- A merge request that may have been sent is **never sent again**, even if GitHub
  plainly refused it, for example by branch protection, and no other preview of
  this run can send one either. If the pull request is seen merged as approved,
  the command finishes. Else it stops.
- After the merge, the pull request is read again. If the local work was not
  saved yet, the checkout is pulled and the work removed only if what there is to
  remove is what was approved, or nothing is left. If it was saved, only [what is
  left of it](#the-saved-local-work) is done. Else, and also if the checkout or
  the journal cannot be read, the command says that the pull request is merged,
  leaves your local work, and names the commands to run; `cleanup` shows its own
  preview.

**If it stops**, look at the pull request before you do anything by hand:

- If GitHub could not be read, the outcome is unknown. Approve the same digest
  again once it can be.
- If its head or base is no longer the approved one, do not mark it ready or
  merge it: that work was not approved.
- A merge request may still take effect after the pull request was read as open.
  Approve the same digest again to look again.
- Only after you have verified on GitHub that the same pull request is still open,
  with the approved commit as its head, into the approved branch and base, mark it
  ready or merge it yourself. Then approve the same digest, or, once it is merged,
  use [`cleanup`](#clean-up).

## Clean up

```sh
agency develop cleanup example 72                    # in a terminal: preview, then "Remove these?"
agency develop cleanup example 72 --approve DIGEST   # without a terminal
```

Removes the local worktrees and branches of a run whose pull request is merged.
The preview shows what would be removed and changes nothing. After your yes, or
with the digest the preview printed, it removes exactly that; if anything
differs, look at the preview again.

**It needs** the run's record in the journal (give `--journal` if it is in
another one), an outcome (a run with none may still be running; see `abandon`),
and a **merged** pull request of the branch of the run's last session, into the
default branch, with its head and base in this repository. If the journal
records which pull request the run was published as, it must be that one, at the
head that was last published. A run without that record, merged outside
`agency`, is cleaned up as well. A run that ended `blocked` or `stopped` and that
you finished by hand counts too. Merge commit, squash and rebase are all the
same here. The issue may be closed.

**It shows** the repository, the run, the pull request and its head commit, each
worktree and branch to be removed with its commit, what is gone already, and a
digest.

**Ignored files are deleted** with their worktree, as `git worktree remove`
does. The preview lists them (the first 50 of each worktree, then how many
more); the digest covers them all, including every file in a directory that git
names as a whole. git does not report named pipes, sockets and the like, so one
in a worktree is deleted without being listed.

**Ownership.** When `agency` makes a session's worktree, it writes the session's
token, which the journal records, to the file `agency-owner` in git's directory
of that worktree. A worktree is removed only if that marker is there and matches.
git deletes it with the worktree, so one made anew at the same path does not have
it. The marker is never added later. A worktree without it, from an older
`agency` or made anew, is not removed: look at it, and if it is yours to delete,
run `git worktree remove` on it yourself. `cleanup` can then delete its branch.
The digest covers the marker and which worktree is at each path, told by its
`.git` file, that file's time and inode and the directory's inode.

**It removes**, for each session, the worktree (`git worktree remove`, never
with `--force`) and then the branch, only if it is still at the same commit.
Parent directories and the journal's record stay.

**It refuses, removing nothing,** if any session has:

- a worktree without its ownership marker, or with another session's;
- a branch with a commit that is not in the pull request, or a head commit your
  checkout lacks (run `git fetch origin`);
- changed, staged or untracked files, files marked assume-unchanged or
  skip-worktree, or something in the directory of a submodule;
- a worktree that is locked, prunable, detached, on another branch, a symbolic
  link, the checkout itself, or one that holds the current directory or another
  worktree;
- something at its path that git does not list, or a listed worktree that is
  not there;
- a worktree whose branch is gone, as git would not remove it without force
  (look at it and remove it by hand);
- its branch checked out in another worktree;
- a worktree that holds the journal directory in use.

If it stops halfway, it says what was removed, what was not, and which removal
has an outcome that is not known: that one may be done, partly done or not done,
so look at its path or branch. Approve the same
digest again to take up [what is left](#the-saved-local-work), or preview again:
the new preview shows only what still exists, under a new digest.

**It leaves your own branch and GitHub alone.** It writes nothing to GitHub and
fetches nothing. Run `git pull --ff-only` yourself. GitHub can delete merged
branches by a setting of the repository. Runs that were never merged are not
covered.

### The saved local work

After your yes, `merge` and `cleanup` save in `journal/sdlc-local/` the checkout,
the pull request, its head, the default branch and what is to be removed. The
update of the checkout, each worktree and each branch is then a step of its own,
saved before and after it. Both commands take the issue's lock, so they fail
while a run or a revision of the issue is active.

Approving the **same digest** again takes up only what is left of that plan:

- The pull request must still be read as merged with the same head into the same
  default branch, and the checkout must be the same. A saved merge's local work
  must be that of the verified merge, and a saved cleanup must still agree with
  the publication the journal records.
- A step that is finished is never done again. If what was removed is there
  again, it is left for you.
- A step that failed, or was not tried, is tried again after the same checks as
  before: a new file, another list of ignored files, a changed or checked-out
  branch, another worktree of the branch, or a worktree made anew at the same
  path, which does not have the saved [ownership marker](#clean-up), stops it.
- A removal that was started and not saved as finished, or that failed after git
  may have changed something, counts as done only if git no longer lists the
  worktree **and** nothing is at its path, or the branch is gone. It is done again
  only if it is exactly as approved. Otherwise, for example if a worktree is
  partly removed, the command stops and changes nothing: look at it, and remove
  it by hand.
- Each try of the update first saves what the checkout is on, and where the
  default branch is there and on GitHub, and pulls only if the checkout's is still
  there. A try that was started counts as done only if the checkout was and is on
  the default branch, and that moved forward from where it was to the saved GitHub
  tip, or past it along GitHub's branch. If the checkout is still on what it was
  on and the default branch did not move, it is tried again (on another branch it
  is then skipped). Anything else, such as another branch checked out, even if the
  default branch did not move or does not exist, or a commit short of the saved
  tip, stops the command, and nothing is overwritten.
- An error found before an action, such as a dirty checkout or a changed
  worktree, is a known failure: nothing was done by that step. An action that was
  started and whose result cannot be read or verified is uncertain, and is only
  looked at, as above, before anything else is done.

A new preview of `cleanup` shows what still exists, and is approved by its own
digest. It does not pull.

## Where things are kept

Under `$XDG_STATE_HOME/agency` (a relative `XDG_STATE_HOME` is ignored), else
`~/.local/state/agency`:

- `journal/`: the record of every run and revision; `journal/sdlc/` holds each
  revision's approval and state, `journal/sdlc-publish/` the [branch and
  pull request checkpoints](#the-branch-checkpoint) of each first publication,
  `journal/sdlc-merge/` each run's approved [merge](#merge) and what was
  verified of it, and `journal/sdlc-local/` the [local
  work](#the-saved-local-work) of each merge and cleanup.
- `worktrees/<shortcut>-<issue>-<random>`: one for each session.
  [`merge`](#merge), or [`cleanup`](#clean-up) after a merge, removes them; otherwise remove them with
  `git worktree remove` when you are done.

The locks of runs and revisions are not here: they are empty files, one per
issue, in `agency-locks/` of the checkout's git directory.

`--journal` and `--worktree` name other places; give `--journal` to every command
that should see those runs. The journal must be outside the checkout.

**Keep the journal private.** It holds the plan text, what the models wrote and
the end of the checks' output, whatever they printed. The default one is under
a directory made so that only you can read it; one you name with `--journal` is
made with ordinary permissions.
