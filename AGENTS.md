# Agency project context

The following GitHub repositories work together on this project:

- https://github.com/rustyeddy/trader — local checkout: `~/src/trader`
- https://github.com/rustyeddy/strategies — local checkout: `~/src/strategies`
- https://github.com/rustyeddy/portfolio — local checkout: `/srv/portfolio`

This `agency` repository holds shared workflow definitions. When running a workflow, use the repository named in the request or issue URL; don't assume one of the three is the default target.

Repository shortcuts (shortcut, GitHub repository, local checkout) live in the operator's `~/.config/agency/repos.json`, not in this repository; see [docs/setup.md](docs/setup.md#2-repository-map).

## Development workflow

The main agent coordinates code changes and delegates the coding and the review:

1. **Brief:** the coordinator reads the issue and code, settles open design choices with the operator, and writes a precise brief. Subagents start with no context, so the brief must stand alone. A plan for `agency develop start` goes into a comment on the issue that starts with a `## Plan` line; the format is in [docs/develop.md, "The plan comment"](docs/develop.md#the-plan-comment). [`skills/sdlc-planner/SKILL.md`](skills/sdlc-planner/SKILL.md) is the procedure for writing and posting it.
2. **Code:** a Claude Sonnet subagent writes the code and tests. It does not commit, push, open pull requests or touch credentials.
3. **Verify:** the coordinator reads the diff and runs the checks below before asking for a review.
4. **Review:** a GPT Sol subagent, always a new one and never the coder, reviews the diff against the requirements. It is read-only and ends with `APPROVE` or `BLOCKED`, marking each finding as blocking or non-blocking.
5. **Fix:** if the review is blocked, the coordinator confirms each blocking finding, Sonnet fixes the valid ones, the checks run again, and Sol reviews again. One round is the default: the second review checks the fixes, not the whole change again. If it still finds blockers, or a fix grows well past the issue, stop and ask the operator.

**Keep fixes in proportion.** A finding blocks only if it is likely in normal use, gives wrong results, fails a requirement, or could lose money, data or credentials. Before building for a rare case, find out how often it happens and whether it matters; otherwise note it in the pull request as a known limit. Do not open an issue for it.

Use the newest Sonnet and Sol models available, on the routes under "Model routing" below. Never substitute another model or use paid billing without the operator's approval. Always show the operator the review result, and ask before pushing, opening a pull request or merging.

## Go module

`github.com/rustyeddy/agency` (Go 1.25.1) is the workflow engine and the `agency` command. See [README.md](README.md) and [docs/](docs/).

- Layout: `cmd/agency` holds the commands: flags, questions and output; `internal/service` builds a configured workflow; `internal/workflow` is the engine and holds no dependency on the other packages; `internal/{model,llm,tool,service,transport,journal,version}` build on it; `internal/target` resolves operator targets; `internal/develop` runs the coder and checks in git worktrees; `internal/delivery` holds the use cases of `agency develop`, returning data and typed errors while the command does the asking and printing. Build output goes to `build/` (gitignored).
- Boundaries: the module must not import the other repositories listed above, and tests must pass with no network, credentials or sibling checkout. Do not change `skills/` while working on Go code. The repository is harness-neutral: nothing in it may depend on or assume a particular agent harness. Claude Code and Codex do not count as harnesses here: they are model routes, used behind adapters.
- This repository is public. Keep domain-specific or private content out of code, tests, fixtures, examples and docs. Examples and fixtures use neutral subjects such as `examples/document-review/`. Never commit credentials; the configuration names an environment variable, not a key.
- Behavior to preserve: the model runtime requires a journal and an `authority`; configuration decoding is strict; tools cannot run in dry-run mode; `serve` is by default dry-run, unauthenticated and on loopback; `serve --execute` runs real workflows, needs a token and a daily cap, and listens on loopback only; a change to its requests or answers also changes `docs/openapi.json`. Command tools are read-only by the operator's declaration (`read_only: true` is required), run without a shell, and receive only the environment variables they list; tool output is untrusted evidence. Retries never re-execute a tool.
- Model routing: work that needs a Claude model (for example Sonnet for coding) runs through the Claude Code subscription first and falls back to the same model on the OpenRouter API. Work that needs an OpenAI model (for example a GPT model for code review) runs through Codex first and falls back to the OpenRouter API. Claude Code and Codex are not fallbacks for each other.
- Checks: `make check` (gofmt, `go vet`, `go test -race`). Run `go mod tidy` and confirm it changes nothing when dependencies change. `internal/journal/testdata/old-engine` is a frozen fixture: never regenerate it, because it proves old journals stay readable. `.agency.json` names the checks and the format command that `agency develop` uses here.
