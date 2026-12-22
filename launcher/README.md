# SDLC launcher

The runtime-agnostic SDLC pipeline: pinned preflights, a read-only PR review,
local development checked by the repository's own checks, gated publication,
merge help and post-merge cleanup. No agent runtime is required. The only local
dependencies are `git`, `gh`, Python 3 and (for development only) the Claude
Code CLI, plus Podman for repositories whose checks run in a container.

## Configuration

| Variable | Meaning | Default |
| --- | --- | --- |
| `AGENCY_REPOS` | Path of the repository map (below) | `~/.config/agency/repos.json` |
| `SDLC_PROVIDER` | `anthropic`, `openai` or `openrouter` | `anthropic` |
| `SDLC_MODEL` | The pinned model for preflight, planning and review calls | required |
| `ANTHROPIC_API_KEY` / `OPENAI_API_KEY` / `OPENROUTER_API_KEY` | API key for the chosen provider | required |
| `SDLC_HOME` | State root for run records, scratch and intake | `~/.sdlc` |

### Repository map

Repository shortcuts are operator configuration, not part of this repository:
they name machine-specific paths. The launcher reads them from
`~/.config/agency/repos.json`, or from the file `AGENCY_REPOS` names.

```json
{
  "version": 1,
  "repos": [
    {"shortcut": "example", "github": "owner/example", "checkout": "~/src/example",
     "trust_host_checks": true},
    {"shortcut": "service", "github": "https://github.com/owner/service", "checkout": "/srv/service",
     "container": "docker.io/library/golang:1.25.1-bookworm"}
  ]
}
```

| Field | Meaning |
| --- | --- |
| `version` | Required, `1`. |
| `shortcut` | Required. Lower-case letters, digits, `-` and `_`; not `issue` or `pr`. |
| `github` | Required. `OWNER/NAME` or `https://github.com/OWNER/NAME`. |
| `checkout` | Required. The local clone; absolute or starting with `~`. Its `origin` must name the same repository. |
| `container` | Optional. A cached Podman image that `sdlc_develop.py` runs this repository's checks in (offline). |
| `trust_host_checks` | Optional, default `false`. `true` lets `sdlc_develop.py` run this repository's checks directly on your machine, with your access, when no container is named. |

Parsing is strict. Unknown or missing fields, a duplicate shortcut, repository
or checkout, and any other version are errors. If the file is missing or a
shortcut is unknown, the launcher stops and names the file. Targets are
`example 72`, `example issue 72`, `example pr 72`, or the exact
`https://github.com/owner/example/issues/72` / `.../pull/72` URL of any mapped
repository.

### Model routing

Work that needs a Claude model (for example Sonnet for coding) runs through the
Claude Code subscription first and falls back to the same model on the
OpenRouter API. Work that needs an OpenAI model (for example a GPT model for
code review) runs through Codex first and falls back to the OpenRouter API.
Claude Code and Codex are not fallbacks for each other.

The launcher does not follow this yet. Two gaps:

- `sdlc_develop.py` runs its developer through Claude Code, using either the
  `claude.ai` subscription login or `ANTHROPIC_API_KEY`. It has no automatic
  OpenRouter fallback.
- Preflight, planning and review in `sdlc_launch.py` and `sdlc_develop.py` make
  a single direct API call to the provider pinned by `SDLC_PROVIDER`. They do
  not go through Codex and have no fallback.

## Scripts

| Script | Role |
| --- | --- |
| `sdlc_launch.py` | Resolve a target (`example 72`, exact URL) and run a pinned, tool-free dry run or read-only PR review. No writes. |
| `sdlc_develop.py` | Implement one issue locally in any language: plan a file scope, create a sibling worktree, run the repository's checks before and after, independent review. Never publishes. |
| `sdlc_publish.py` | Preview a verified candidate; with `--apply SHA256` commit the tested diff and open a draft PR. |
| `gh-pr-merge.py` | SHA-pinned merge helper. |
| `sdlc_cleanup.py` | Record PR-owned worktrees; preview/apply post-merge cleanup. |
| `sdlc_finalize.py` | End-of-run verification and closing. |

The Hermes Desktop panel (`runtimes/hermes/plugins/sdlc-launcher/`) is a UI over
these scripts; the skills in `skills/sdlc-*` are the operating procedures.

## Development (`sdlc_develop.py`)

- **Worktree.** A sibling of the mapped checkout,
  `<parent of checkout>/<checkout name>-<issue>-<slug>` (for example
  `~/src/example-110-short-slug`). It sits on a new branch `sdlc/<run>`
  created from the verified `origin/main` commit. The operator's checkout is
  never switched or edited. Run records, check logs and the checkpoint stay
  under `$SDLC_HOME/worktrees/<run>/`.
- **Checks.** Read from the base commit, never the working tree. The launcher
  uses the `checks` list in `.agency.json` (the format in
  [docs/sdlc.md](../docs/sdlc.md#settings-agencyjson)). If that list is absent,
  it runs `make check` when the Makefile has a `check` target. If neither
  exists, it stops before creating a worktree and asks for `.agency.json`
  checks. Each check is split into words like a shell would and run without a
  shell; put pipelines in a Makefile target. The launcher, not the model, runs
  them on the base before any change and on the candidate. For each check it
  records the command, exit code, base commit, index tree and log. Checks get
  the operator environment minus variables that look like credentials. After
  each check, HEAD, the index tree and the working tree must be as they were: a
  check that changes or restages tracked files, commits, or leaves untracked
  files that are not ignored stops the run. Ignored build outputs are removed
  afterwards so the worktree stays clean for cleanup.
- **Where checks run.** Checks run candidate code before any independent review,
  so they need either a container or your permission. With `container` in the map
  or `--container IMAGE` they run in Podman. Otherwise they run on your machine,
  but only if the map sets `"trust_host_checks": true` for that repository; if
  not, develop stops before it starts anything. `--no-container` overrides the
  map's container and needs the same trust. Each stage prints which one is used,
  naming the container, and the check records keep it. A resumed run keeps its
  container.
- **On the host.** A worktree separates git state; it is **not a security
  boundary**. Checks run as you: it can use your network and read or change any file you can, including
  saved `gh`, SSH and cloud credentials (so it can have GitHub write access),
  your original checkout and the run records under `$SDLC_HOME`. Removing
  credential variables from the environment does not prevent this. Trust a
  repository only if you accept that for its issues too.
- **In a container.** The checks have no network, no access to your home
  directory apart from a read-only Go module cache, and can write only to the
  worktree. The worktree's `.git` is read-only, and a nested git repository a
  check leaves behind is removed and stops the run, because git on the host
  would obey its configuration. Git commands that need the repository don't work
  inside. The image must already be in Podman's local storage.
- **Scope.** A tool-free planner picks up to 64 files to read and up to 32
  paths the developer may write, all from the pinned file list. Agency rejects
  any write outside that scope, under `.git`, or through a symlink. The overall
  limit is the evidence size, not the language or package count.
- **Tests.** The developer is asked to add or update tests. This is advisory:
  there is no language-independent way to prove a test failed before the
  change, so no red gate is enforced. The changed test files are reported to
  the reviewer and in the result.
- Develop never commits, pushes or opens a PR. `sdlc_publish.py` does that
  after review, and only with an explicit digest. Publish and finalize require
  every check the base commit names to have passed, in order, on the exact tree
  being published or merged.
- **Older runs.** Checkpoints and results saved by the earlier Go-only launcher
  recorded no repository checks. They are not offered for resume, and resume,
  publish and finalize refuse them without changing their worktrees or records.
  Finish them with a checkout of that launcher (commit `c7385c8`).

## Checks

```sh
make test-python   # runs these scripts' unittest suite from the repo root
```
