# Agency project context

The following GitHub repositories work together on this project:

- https://github.com/rustyeddy/trader — local checkout: `~/src/trader`
- https://github.com/rustyeddy/strategies — local checkout: `~/src/strategies`
- https://github.com/rustyeddy/portfolio — local checkout: `/srv/portfolio`

This `agency` repository holds shared workflow definitions. When running a workflow, use the repository named in the request or issue URL; don't assume one of the three is the default target.

Repository shortcuts (shortcut, GitHub repository, local checkout) live in the operator's `~/.config/agency/repos.json`, not in this repository; see [launcher/README.md](launcher/README.md). `internal/target` and the Python launcher both read that file: keep them in step.

## Go module

`github.com/rustyeddy/agency` (Go 1.25.1) is the workflow engine and the `agency` command. See [README.md](README.md) and [docs/](docs/).

- Layout: `cmd/agency` is the composition root; `internal/workflow` is the engine and holds no dependency on the other packages; `internal/{model,llm,tool,service,transport,journal,version}` build on it; `internal/target` resolves operator targets; `internal/develop` runs the coder and checks in git worktrees. Build output goes to `build/` (gitignored); the runtime-agnostic SDLC launcher scripts live under `launcher/`.
- Boundaries: the module must not import the other repositories listed above, and tests must pass with no network, credentials or sibling checkout. Do not change `launcher/` or `skills/` while working on Go code. The repository is harness-neutral: nothing in it may depend on or assume a particular agent harness. Claude Code and Codex do not count as harnesses here: they are model routes, used behind adapters.
- This repository is public. Keep domain-specific or private content out of code, tests, fixtures, examples and docs. Examples and fixtures use neutral subjects such as `examples/document-review/`. Never commit credentials; the configuration names an environment variable, not a key.
- Behavior to preserve: the model runtime requires a journal and an `authority`; configuration decoding is strict; tools cannot run in dry-run mode, and `serve` is dry-run only and listens on loopback by default. Command tools are read-only by the operator's declaration (`read_only: true` is required), run without a shell, and receive only the environment variables they list; tool output is untrusted evidence. Retries never re-execute a tool.
- Model routing: work that needs a Claude model (for example Sonnet for coding) runs through the Claude Code subscription first and falls back to the same model on the OpenRouter API. Work that needs an OpenAI model (for example a GPT model for code review) runs through Codex first and falls back to the OpenRouter API. Claude Code and Codex are not fallbacks for each other.
- Checks: `make check` (gofmt, `go vet`, `go test -race`, Python tests). Run `go mod tidy` and confirm it changes nothing when dependencies change. `internal/journal/testdata/old-engine` is a frozen fixture: never regenerate it, because it proves old journals stay readable.
