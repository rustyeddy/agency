# SDLC launcher

The runtime-agnostic SDLC pipeline: pinned preflights, a read-only PR review,
bounded local development, gated publication, merge help and post-merge cleanup.
No agent runtime is required — model access is a single direct API call to
Anthropic, OpenAI or OpenRouter, and the only local dependencies are `git`,
`gh`, Python 3 and (for development only) the Claude Code CLI.

## Configuration

| Variable | Meaning | Default |
| --- | --- | --- |
| `SDLC_PROVIDER` | `anthropic`, `openai` or `openrouter` | `anthropic` |
| `SDLC_MODEL` | The pinned model for preflight/review calls | required |
| `ANTHROPIC_API_KEY` / `OPENAI_API_KEY` / `OPENROUTER_API_KEY` | API key for the chosen provider | required |
| `SDLC_HOME` | State root for worktrees, scratch and intake | `~/.sdlc` |

For `sdlc_develop.py`, the developer worker is Claude Code; it either uses the
pinned `claude.ai` Pro OAuth login or `ANTHROPIC_API_KEY` from the environment.

## Scripts

| Script | Role |
| --- | --- |
| `sdlc_launch.py` | Resolve a target (`strategies 72`, exact URL) and run a pinned, tool-free dry run or read-only PR review. No writes. |
| `sdlc_develop.py` | Implement one small Go issue locally: bounded package scoping, red regression, worktree, module builds, offline Podman gate. Never publishes. |
| `sdlc_publish.py` | Preview a verified candidate; with `--apply SHA256` commit the tested diff and open a draft PR. |
| `gh-pr-merge.py` | SHA-pinned merge helper. |
| `sdlc_cleanup.py` | Record PR-owned worktrees; preview/apply post-merge cleanup. |
| `sdlc_finalize.py` | End-of-run verification and closing. |

The Hermes Desktop panel (`runtimes/hermes/plugins/sdlc-launcher/`) is a UI over
these scripts; the skills in `skills/sdlc-*` are the operating procedures.

## Checks

```sh
make test-python   # runs these scripts' unittest suite from the repo root
```
