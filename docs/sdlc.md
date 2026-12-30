# Plan and review workflows

Two shared workflows, in `workflows/sdlc/workflow.json`, work on any local git
checkout with a GitHub `origin`: **plan** turns an issue into a scope,
acceptance checks, risks and steps; **review** reviews a pull request at one
pinned head commit and returns findings and a verdict. They are read-only. They
write no file, post nothing to GitHub and run none of the repository's code;
the result goes to the terminal and the journal, and a person decides what to do
with it.

```sh
agency validate --config workflows/sdlc/workflow.json
agency plan --repo ~/src/project --workflow review --config workflows/sdlc/workflow.json   # no model, no GitHub
agency run --runtime model --journal ~/agency-journal --config workflows/sdlc/workflow.json \
  --workflow plan --repo ~/src/project --issue 12
agency run --runtime model --journal ~/agency-journal --config workflows/sdlc/workflow.json \
  --workflow review --repo ~/src/project --pr 34 --objective "Focus on error handling"
```

`--runtime model` needs `ANTHROPIC_API_KEY` and a `gh` login (`gh auth login`).
Without `--runtime model` the run is a dry run: it reads the settings and
instructions and prints the pinned task, and calls no model and no GitHub.

- `--repo PATH` must be the top of an existing git checkout with an `origin`
  remote. `--pr N` (review) or `--issue N` (plan) is required for model runs.
  `--base BRANCH` picks the branch to read settings from for a plan (default:
  what `origin/HEAD` names, else `main`). The target is never defaulted.
- The journal must be outside the checkout (`--journal` is refused inside it).
- The program never fetches. The base branch must exist as `origin/<branch>` and
  a pull request's head must be in the checkout, for example
  `git fetch origin pull/34/head`; otherwise the run stops with that message.
- A partial clone (`extensions.partialClone`, or a remote with `promisor`
  set) is refused: git would fetch a missing object on demand, writing to the
  checkout. Use a full clone. Every git process also gets `GIT_NO_LAZY_FETCH=1`,
  which git 2.44 and later honour.

## Settings: `.agency.json`

A file at the repository root, read from the **base commit** with
`git show`-style object reads, never from the working tree. For a review the
base is the tip of `origin/<the pull request's base branch>`, so the pull request
cannot change the rules it is reviewed under.

```json
{
  "version": 1,
  "default_branch": "main",
  "instructions": ["AGENTS.md", "docs/contributing.md"],
  "checks": ["make test"]
}
```

| Field | Meaning |
| --- | --- |
| `version` | Required, `1`. |
| `default_branch` | Required. A plan stops if it differs from `origin/HEAD` unless `--base` says so. |
| `instructions` | Up to 16 repository-relative regular files (at most 64 KiB each), given to the agents as trusted rules. A missing file, a symlink or an oversized file is an error. |
| `checks` | Up to 16 commands the repository runs, each at most 256 bytes. Recorded in the task for context; this step never runs them. |
| `format` | Up to 16 formatting commands, each at most 256 bytes, run by [`agency develop`](develop.md) before each commit. `agency run` does not use it. |

Unknown fields, repeated fields (also in another case), names not spelled exactly
as above, `null` in place of a list, text that is not UTF-8, trailing data and
any other version are errors. With **no**
file at the base commit the defaults apply: `default_branch` is the branch read,
no instruction files and no checks, and the task says so.

## Tools

Tools declare `"in_repo": true` and run with the checkout as working directory
(exclusive with `workdir`). Only they use `--repo`; other tools, and
configurations without `in_repo`, behave as before. A configuration that opts
in cannot run without `--repo`, and `--repo` is refused when nothing opts in,
both before any model call. Their fixed `args` may use `{base}`, `{head}` and
`{pr}`: values the run pins, which the model cannot change. A tool whose
placeholder has no value (the diff tool in a plan) refuses every call.

| Tool | Runs | The model supplies |
| --- | --- | --- |
| `pr-diff` | `git diff --no-ext-diff --no-textconv {base}...{head}` | nothing |
| `repo-file` | `git cat-file blob` | `<full SHA>:<path>` |
| `repo-tree` | `git ls-tree -l [-r]` | `<full SHA>[:<dir>]`, `recursive` |
| `pr-view`, `pr-checks` | `gh pr view` / `gh pr checks {pr}` | nothing |
| `issue-view` | `gh issue view` | an issue number |

Why they stay read-only and inside the repository:

- Object reads at full commit SHAs (a pattern rejects `HEAD`, ranges, `..`,
  absolute paths and anything else) do not touch the working tree or index,
  so uncommitted edits are never read and the checkout is unchanged (tests
  compare `git status --porcelain`). A symlink is a blob holding its target
  text; it is printed, never followed, so it cannot reach outside the
  repository. Settings and instruction files that are symlinks are refused.
- Git runs without a shell, with `GIT_CONFIG_NOSYSTEM=1`,
  `GIT_CONFIG_GLOBAL=/dev/null`, `core.fsmonitor=false`, `core.pager=cat`,
  `GIT_OPTIONAL_LOCKS=0` and no terminal prompts, and the diff uses
  `--no-ext-diff --no-textconv`, so a repository's `diff.external`, textconv
  or pager programs never run (tests plant them and check that they do not).
  No tool runs make, tests, scripts or hooks.
- `gh` is pinned to the target with `GH_REPO` (so it reads no repository
  configuration to choose one) and runs the same fixed environment.

## Clean negative answers

Two command failures are answers about the target, not missing evidence, and
the session turns them into successful reads so they never count as failed
ones:

- A `repo-file` or `repo-tree` read of a path that does not exist at the
  commit, including one the checkout still has on disk, such as a file the pull
  request deletes. Git exits 128 for that, but its message is identical when the
  *commit* does not exist or a tree above the path cannot be read, so the
  session believes "the path is absent" only after walking the commit's trees
  itself and finding, in one it could read, that the next name is missing or is
  not a directory. The model then sees
  `path '<path>' does not exist at commit <sha>` as the read's output. A bad
  object name, a bad commit, a missing or damaged tree, a path with empty, `.`
  or `..` components, a timeout or any other git error still counts as a failed
  read.
- `pr-checks` on a pull request with no CI checks. `gh pr checks` exits 1 and
  says `no checks reported on the '<branch>' branch` (nothing on stdout); that
  exact outcome — exit 1, empty stdout, those words — becomes a successful
  read carrying the same message. Any other gh failure (authentication,
  network, an unknown pull request, the same words with a different exit
  code) still counts as a failed read.

So a review that reads the whole diff, probes a path that is absent and finds
no CI can still be `NO BLOCKERS`; reads that truly failed keep the
conservative `INCOMPLETE` rule.

## What reaches `gh`

Only the operator's existing `gh` login is used. Every `gh` process (the tools,
and the program's own reads of pull requests and `agency resolve` targets) gets exactly: `LC_ALL=C`; the fixed
git and gh settings above (`GH_REPO`, `GH_PROMPT_DISABLED`,
`GH_NO_UPDATE_NOTIFIER`, `GH_PAGER`, `NO_COLOR`); and `PATH`, `HOME`,
`GH_CONFIG_DIR` and `XDG_CONFIG_HOME` from the operator's environment, so `gh`
finds its login file. `GITHUB_TOKEN`, `GH_TOKEN`, provider API keys and every
other variable are not passed; a login that exists only in `GITHUB_TOKEN` will
not work (use `gh auth login`). The model never sees credentials, and the
journal records tool arguments and an output digest, not environments. The
remote URL is recorded as `host/owner/repo`, with any user, password or port
removed.

## Result, verdict and staleness

The run prints `{"run": ..., "repo": ...}`. The artifact is the usual
`status`, `reason` and `findings`; the review maps its verdict onto it:

| Verdict | Artifact status |
| --- | --- |
| `BLOCKED` | `blocked` |
| `INCOMPLETE` | `rejected` |
| `NO BLOCKERS` | `ready` |

A plan returns `ready`, `rejected` (evidence missing) or `blocked` (a decision
is needed first). After the run the program judges it again, and records the
`repo` report in the journal as a `repo_check` record (`<run id>/repo-check`):

- It pins the head at the start (`head_commit`). It reads the pull request once
  more at the end; if the head differs the report has `"stale": true` and
  `current_head`. The verdict then describes the pinned commit only.
- A `ready` review is downgraded to `INCOMPLETE` (reasons in
  `incomplete_because`) if any read was truncated (the tool results say
  `stdout_truncated`, and the skill tells the model a truncated diff or file is
  incomplete), if a read ran and failed and was not later repeated successfully
  with the same arguments, if the diff was never read, or if the head could not
  be checked again. A call refused for invalid arguments asked for nothing and
  does not count. The clean negative answers above are successful reads, not
  failed ones. Missing evidence is never `NO BLOCKERS`.
- The journal's run record holds the task: repository, base branch and commit,
  pinned head, settings and instructions.

## Limits and models

The shipped limits are $2 per run (with the prices in the file, which you
should check against your provider), 30 model calls, 600,000 tokens and 40 tool
calls. Both roles use the default `llm`. A reviewer on a different model than
the author of the change is recommended, not required: override it with
`roles` (`{"roles": {"Reviewer": {...}}}`). Every role in a configuration needs
its credential, even one you do not run.

## Embedded durable review

A Go program can also embed a read-only review of an open pull request that
survives a restart. It is separate from the JSON workflows above and from
`agency develop`, and no command runs it.

The package `github.com/rustyeddy/agency/workflows/sdlc` provides the workflow,
and `github.com/rustyeddy/agency/github` reads the pull request through a JSON
GET function that the host injects. The function has the signature of
`ReadGitHub` in this module's `internal/repo`; a host in another module writes
its own. The host also supplies the reviewer, a durable store, and one instance
ID per pull request.

```go
reader, err := github.NewReader(get)
w, err := sdlc.Open(sdlc.Config{
	Store: store, Instance: "docs-34", Reader: reader, Reviewer: reviewer,
	PR: github.PullRequestID{Repo: "owner/docs", Number: 34},
})
defer w.Close()
err = w.RequestReview(ctx, "request-1")
for progressed := true; progressed && err == nil; {
	progressed, err = w.Step(ctx)
}
status := w.Status()
```

- The states are `awaiting_review`, `reviewing` and `reviewed`. `Refresh` only
  observes the pull request. Only `RequestReview` schedules a review, and it
  reads fresh evidence each time, so the same head can be reviewed again.
  Submitting a request ID again schedules nothing.
- The evidence, head SHA and request ID are pinned. The head is read again just
  before and just after the reviewer. A moved head or a closed pull request
  clears the verdict and needs a new request. A newer request supersedes an
  unfinished one.
- A failed read, a reviewer error or an unusable verdict gives no verdict;
  `Status.Failure` says why, and a new request may follow.
- A verdict (`APPROVE` or `BLOCKED`) is evidence about one commit. It does not
  authorize publishing or merging.
- `Status` shows what was last observed, not GitHub as it is now. Call
  `Refresh` and `Step` before relying on it.

Limits:

- If a review was started and its outcome is unknown (the process died or the
  step was cancelled), the instance pauses instead of calling the reviewer
  again. There is no way to resume it; use a new instance ID.
- Only the first 100 reviews, check runs and commit statuses can be read. A pull
  request with 100 or more reviews, or more than 100 check runs (earlier runs
  included) or statuses, is an error. So is a state or conclusion that GitHub
  does not document.
- An instance saved by another definition version cannot be opened.
- This review writes nothing to GitHub. It has no model provider, coding step,
  merge authorization or remote execution.

## Embedded durable revision

The same package also revises an existing pull request. It is what
[`agency develop revise`](develop.md#revise-a-published-run) and the publishing
of a revision run on; that document has the operator's rules.

The workflow holds no git, GitHub or model code. The host gives it a
`RevisionRequest` (the approval's digest, the original plan's digest and
approval, the pull request, the parent commit, the branch and worktree, the
selected comments, the approved amendments and the required checks) and a
`RevisionHost` that runs the coder, checks and review, reads the remote and
pushes. `agency develop` runs the [durable rounds](#embedded-durable-rounds),
with its existing independent reviewer, as that host.

Each commit those rounds have reviewed goes through a durable review of its own:
`Open` with a `Reader` for the pull request, then `RequestCandidateReview(ctx, id,
parent, candidate, payload)` and `Step`. The parent, the candidate and the
reviewer's input are saved before the reviewer is called. The pull request must
be open at the parent just before and after it, and the verdict must be of the
candidate. The revision's verdict is the one that review saved, which
`PeekReview` reads.

```go
w, err := sdlc.OpenRevision(sdlc.RevisionConfig{Store: store, Instance: id, Request: request, Host: host})
defer w.Close()
err = w.Run(ctx) // to ready or rejected
// Only after a separate approval:
err = w.Publish(ctx, sdlc.Publication{Digest: update.Digest(), Update: update})
```

- The states are `approved`, `revising`, `ready`, `rejected`, `publishing` and
  `published`. The request is saved when the instance is made, before any
  effect.
- The **parent** (the pull request's head on the remote) and the **candidate**
  (the unpublished local commit) are pinned apart. A revision is `ready` only if
  the outcome is approved, the candidate is a new commit shown to descend from
  the parent, every required check passed on exactly that commit, the verdict
  approves exactly that commit, and the pull request is still at the parent.
- `update` is a `RevisionUpdate`: what is published. Its digest must be the
  publication's, and it must name this revision, its approval, its pull request
  and branch, and go from the parent to the candidate. So neither the revision's
  approval nor an earlier publication's publishes it. The workflow pushes only
  from the parent and reads back; only both at the parent after a failed push
  count as not applied, and anything else unexpected pauses.
- Opening an instance runs nothing. A step that was saved and not started runs at
  the next `Run` (the revision) or `Publish` (the publish); neither carries out
  the other's. `Publish` checks its publication first, and takes up a saved
  publish only with the same digest. A started revision is taken only from what
  the host recorded, and else pauses; it is never run again. A started publish
  is only reconciled from the remote.
- `PeekRevision` reads a saved revision without opening it. Keeping revisions of
  one target apart is the host's task.

The review of a published head (`Open` and `RequestReview`) is unchanged.

## Embedded durable branch publication

The first push of an approved run's branch, which
[`agency develop publish`](develop.md#the-branch-checkpoint) uses, is also in
this package. The host gives `OpenTopic` a `TopicRequest` (the approved
proposal's digest, the run, the repository, the base branch and commit, and the
branch and commit to push) and a `TopicHost` that reads the remote branch, checks
the local branch and the base, and pushes. Opening saves the request and calls no
host; another request for the same instance is refused.

```go
w, err := sdlc.OpenTopic(sdlc.TopicConfig{Store: store, Instance: id, Request: request, Host: host})
defer w.Close()
out, err := w.Publish(ctx) // only after approval
```

- The states are `approved`, `pushing` and `published`. An error from `Publish`
  means the outcome is not verified. Without one, `out.State` is `published`, or
  `approved` with `out.Refused` saying why nothing was written.
- A branch already at the commit completes without a push. One at another commit,
  or a failed read or check before the push, refuses it. After the one push the
  remote is read, and only the branch at the commit completes it.
- A saved push that did not begin is carried out by the next `Publish`, with the
  same checks. A started one is only reconciled from the remote; a missing,
  conflicting or unreadable branch pauses, and it is never pushed again.
- `out.Pushed` is true only if this call's own push succeeded and was verified.
  Overlapping calls of `Publish` run one at a time, so one push is credited once.
- The topic workflow opens no pull request; that is `OpenPull`, below.

## Embedded durable pull request

The draft pull request of that branch is a separate definition. The host gives
`OpenPull` the `PullPins` (the approved proposal's digest, the run, the
repository, the base branch and commit, the branch and commit, the title, the
body and the issue) and a `PullHost`. Opening saves the pins and calls no host;
other pins for the same instance are refused.

```go
w, err := sdlc.OpenPull(sdlc.PullConfig{Store: store, Instance: id, Pins: pins, Host: host})
defer w.Close()
out, err := w.Publish(ctx) // only after approval, once the branch is published
```

The host's `Preflight` and `Find` only read, `Create` sends one request, and
`Register` reads the pull request of a number back, checks and records it, and
must be idempotent.

- The states are `approved`, `creating`, `verifying`, `recorded` and `existing`.
  An error from `Publish` means the outcome is not verified. Without one,
  `out.State` is `recorded`, `existing`, or `approved` with `out.Refused` saying
  why nothing was sent.
- A failed `Preflight`, or a failed `Find` before `Create`, returns to
  `approved`, and a later call may try again. A pull request that this `Find`
  shows ends in `existing`; nothing is sent. A failed `Find` after `Create` or
  in reconciliation does not return to `approved`: the create stays started and
  the publication pauses, as below.
- Otherwise `Create` is called once. Its number is saved (`verifying`) before
  `Register` runs. A failed `Register` is retried from that number by a later
  `Publish` of a reopened workflow.
- If `Create` fails or its reply is unusable, one found by `Find` ends in
  `existing`, never `recorded`. With none, `Publish` returns an error.
- A started create is only reconciled with `Find`. It pauses until a pull request
  is there, and is never sent again, even if nothing is found.
- `out.Opened` is true if this call recorded the workflow's own pull request,
  and `out.Found` if this call found one after the request may have been sent.
  `recorded` and `existing` are final.

## Embedded durable merge

[`agency develop merge`](develop.md#merge) merges on GitHub through a definition
of its own. The host selects the commit, which after a
[revision](develop.md#revise-a-published-run) is the last published one, and has
the operator approve it. It gives `OpenMerge` a store, one instance ID per run
and a `MergeHost`; `Request` then takes the `MergePins` (the approved digest, the
run, repository, pull request number, head, base branch and commit, method and
cleanup digest) and whether the pull request is a draft.

```go
w, err := sdlc.OpenMerge(sdlc.MergeConfig{Store: store, Instance: id, Host: host})
defer w.Close()
status, err := w.Request(ctx, pins, draft) // only after approval
// After a restart, with the same approval:
status, err = w.Run(ctx, pins.Digest)
```

The host's `Check` and `Read` only read; `Read` takes the pinned number, never
the branch, and `Check` returns the pull request as it judged it. `MarkReady` and
`Merge` send one request each, and `Merge` pins the head.

- The states are `approved`, `readying`, `merging`, `merged` and `diverged`. The
  pins are saved before either write. `PeekMerge` reads a saved merge without
  opening it. An error from `Request` or `Run` means the outcome is not verified.
- `Active` says that a saved request has not come to an end, which may be so
  while the state is still `approved`. Then only the same approval takes it up:
  `Run` with its digest, or `Request` with its pins.
- `Check` runs before readiness, again before the merge is scheduled, and again
  before it is sent; the last two refuse a draft. A failure returns to `approved`
  with `Refused` saying why, and a new `Request` may follow, with other pins.
- Only the same pull request read as merged, into the approved base branch and
  with the approved head, ends in `merged`, with `Evidence`. Merged otherwise it
  is `diverged`.
- A started step is only reconciled by reading. A pull request seen ready
  advances to the merge; one seen merged ends the merge. Anything else, an open
  pull request after a merge request included, pauses, and nothing is sent again.
- The workflow does nothing locally. What the host does after `merged` is the
  [local work](#embedded-durable-local-work).

## Embedded durable local work

The update of the checkout and the removals of [`merge` and
`cleanup`](develop.md#the-saved-local-work) run through a definition of their
own, `sdlc-local/1`, which never writes to GitHub. The host has the operator
approve the plan, gives `OpenLocal` a store, one instance ID for each run and
approval and a `LocalHost`, and passes `Request` the `LocalPins`: the approval's
digest, the run, repository, canonical checkout, merged pull request, head and
default branch, the items to remove, each worktree with what tells it from a
replacement (its filesystem identity and the ownership marker left in git's
directory of it when it was made, before any approval; the digest covers both),
and their digest, and, for an update, what the checkout was on, the commit the
default branch was at and GitHub's after the merge.

```go
w, err := sdlc.OpenLocal(sdlc.LocalConfig{Store: store, Instance: id, Host: host})
defer w.Close()
status, err := w.Request(ctx, pins) // only after approval
// After a restart, or to try again, with the same approval:
status, err = w.Run(ctx, pins.Digest)
```

The host checks that the approval still holds, the merge evidence included,
before it takes up saved work.

- The plan is saved before any step. The update and each worktree and branch are
  one action each. `PeekLocal` reads saved work without opening it.
- `Do` checks and carries out one step. A check that fails before the action, or
  an action that is seen to have changed nothing, is a known failure and is the
  step's result. An error means that the action was started and its outcome is
  uncertain, which leaves the step started. An update is `done` if the branch is
  seen to have moved as expected, `unchanged` if there was nothing to move and
  `skipped` on another branch. A failed update does not keep the removals back, a
  failed removal stops them.
- A started step is first reconciled by `Look`, which only reads: it is
  finished, or untouched and safe to do, or else the instance pauses.
- `Run` first finishes a step that is under way, then tries the steps that failed
  or were not tried again, unless a step failed in that same call. Before the
  update is tried again, `Refs` reads and `Run` saves what the checkout is on and
  the two commits anew. A step that is `done`, `gone`, `skipped` or `unchanged` is
  never done again.
- An error from `Request` or `Run` can come before any action, such as from
  invalid pins or a failed save or `Refs`, or leave a started step whose outcome
  is uncertain. The steps in the returned status say what is settled.

## Embedded durable admission

[`develop start`](develop.md#runs) creates a run's worktree through a definition
of its own, `sdlc-admission/1`, which never writes to GitHub. The states are
`approved`, `creating`, `created` and `failed`. The host gives `OpenAdmission` a
store, one instance ID for each run and an `AdmissionHost`, and passes `Request`
the `AdmissionPins`: the run ID, repository, issue, plan digest, approver, exact
base commit, canonical checkout, branch, worktree path and ownership token.

```go
w, err := sdlc.OpenAdmission(sdlc.AdmissionConfig{Store: store, Instance: id, Host: host})
defer w.Close()
status, err := w.Request(ctx, pins) // only after approval
```

- The pins are saved before the one action, and are never replaced: a `Request`
  with any other pins is refused. `PeekAdmission` reads them without opening.
- `Create` checks the pins again before it writes. A result with `Refused` means
  that nothing was written, and `failed` is final. An error means that the
  outcome is unknown.
- A started creation is first reconciled by `Look`, which only reads: it is
  fully created and owned, or nothing of it exists and it is safe to do, or else
  the instance pauses.

## Embedded durable candidate validation

[`develop start` and `resume`](develop.md#runs) check and review each committed
candidate through `sdlc-validate/1`, one instance for each validation. The
states are `committed`, `checking`, `reviewing` and the final `checks_failed`,
`blocked` and `approved`. The workflow runs no command, calls no model and uses
no Git: the host gives `OpenValidation` a store, an instance ID and a
`ValidationHost`, and passes `Request` the `ValidationPins`.

```go
w, err := sdlc.OpenValidation(sdlc.ValidationConfig{Store: store, Instance: id, Host: host})
defer w.Close()
status, err := w.Request(ctx, pins) // only for a committed candidate
```

- **Pins:** the run ID, attempt ID, round number, repository, plan digest, base
  and candidate SHAs, branch, worktree path, session token, the ordered checks
  (argv and timeout) and the host's opaque review context (the previous findings
  and rerun evidence, without check output). They are saved before anything is
  dispatched and are never replaced. `PeekValidation` reads them, and the
  results, without opening.
- **Actions:** `sdlc.check-candidate`, then `sdlc.review-candidate`.
- **Guards:** the review is scheduled only if there is one result for each pinned
  check, in order, with its argv, on the candidate and without error.
  `checks_failed` needs such results up to a failed last one. `approved` needs a
  review and a verdict that both name the candidate, `APPROVE` and no blocking
  finding; `blocked` the same with `BLOCKED` and a blocking finding. A result
  that satisfies no guard changes nothing, so it can never approve.
- **Reconcile:** there is no external evidence of an unfinished check or model
  call, so a started action is always ambiguous and the instance pauses; it is
  never run again. A saved completion is handled from the record.

## Embedded durable rounds

[`develop start`, `resume`](develop.md#runs) and
[`revise`](develop.md#revise-a-published-run) run their loop through
`sdlc-round/1`, one instance for each run, kept across its sessions, and one for
each revision, under the revision's ID. The states are `idle`,
`coding`, `committing`, `validating`, `approved`, `blocked` and `halted`. The
workflow runs no command, calls no model and uses no Git: the host gives
`OpenRounds` a store, an instance ID and a host of the three steps, and calls
`Settle` or `Run`.

```go
w, err := sdlc.OpenRounds(sdlc.RoundsConfig{Store: store, Instance: id, Host: host})
defer w.Close()
pos, err := w.Run(ctx, pins, session, calls) // only after approval
```

The types of the host are in the module's `internal/rounds`, so it is for hosts
in this module only.

- **Pins:** the run ID, repository, plan digest, approver, exact base, check
  commands and the fix limit (2). The base is the first round's parent: the
  plan's base for a run and the published head for a revision, whose ID is also
  the run ID here. Each step also carries its round, the round's
  parent, and the session it is bound to: worktree path, branch and ownership
  token.
- **Saved:** the current round, candidate, feedback, previous findings, the
  intended commit, and whether the one rerun was used.
- **Actions:** `sdlc.code-round`, `sdlc.commit-round`, `sdlc.validate-round`.
  The last goes through [candidate validation](#embedded-durable-candidate-validation).
- **Guards:** a failed check or blocking finding starts the next round, with that
  check or those findings as feedback, until the fix limit, then `blocked`.
  `approved` needs every pinned check to have passed on the candidate and an
  approving verdict on the same commit, each check with exit code 0. A coder that
  changed nothing after a failed check has the previous candidate validated
  again, once in a run. Any other failure is `halted`, which the next session
  takes up. `approved` and `blocked` take up no session.
- **Before any step:** `Settle` and `Run` compare the pins with the saved ones,
  and dispatch nothing if they differ. The host of `develop` verifies the run,
  approval and checkout before it calls `Settle`.
- **Sessions:** a code or validate step of an earlier session that was not
  dispatched by it does nothing. A commit of an earlier session that was not
  dispatched is made by `Settle`, in that session's worktree, which must be of a
  recorded session and of the verified repository, and hold exactly what was
  staged. A commit step that comes to no commit stays unfinished.
- **Reconcile:** see the [table of `resume`](develop.md#runs). It writes nothing.
  `Settle` reconciles and finishes what was saved.

A revision is not resumed: its instance is not opened again. Publication, merge
and cleanup do not use this workflow.

## Not in this step

Replacing a plan, starting work because a comment appeared, automatic merge,
rollbacks and a daemon.
