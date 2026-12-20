# agency

Tools for putting teams of AI agents to work: a general workflow engine, and
ready-made agent profiles for software development, content and web design.

- **Workflow engine:** the `agency` command, written in Go, runs an ordered team
  of agents described in a JSON file. You choose the roles, instructions (skills),
  models and read-only tools, so it suits any subject: document review, research
  or software development. It limits model calls and tokens for each run,
  and cost if you set a cap, and can journal every step.
- **Agent profiles:** Hermes profiles and skills for software development,
  content and web graphics, with the SDLC launcher, which starts development,
  review and cleanup runs for GitHub issues and pull requests. These are separate
  from the engine and do not run on it.

Workflows can live in other repositories: pass their file with `--config`.

## Layout

| Path | Contents |
| --- | --- |
| `cmd/agency/` | The `agency` command: `validate`, `plan`, `run`, `serve`, `version`. |
| `internal/workflow/` | Configuration, skill loading and the workflow engine. |
| `internal/{model,llm,tool,service,transport,journal,version}/` | LLM runtime, provider adapters, command tools, service, HTTP transport, journal and version. |
| `examples/document-review/`, `examples/tool-use/` | Example workflows with their own skills; the second calls a read-only command. |
| `workflows/sdlc/` | Shared read-only `plan` (issue) and `review` (PR) workflows for any repository: [docs/sdlc.md](docs/sdlc.md). |
| `docs/` | [Architecture](docs/architecture.md), [skill files](docs/skill-files.md), [journal format](docs/journal.md) and [plan and review](docs/sdlc.md). |
| `agents/`, `skills/`, `plugins/`, `bin/` | Hermes profiles, their skills, the SDLC launcher plugin and its Python scripts. Not part of the Go module. |

## Build and run

Go 1.25.1 or later. No network, credentials or other checkout are needed to
build or test.

```sh
make build                    # writes build/agency
build/agency validate         # uses examples/document-review/workflow.json
build/agency plan --workflow review
build/agency run --workflow review --objective "Review the release notes" --journal /tmp/agency-journal
build/agency serve --listen 127.0.0.1:8090
build/agency version
```

`--config FILE` selects another configuration. `run` is a dry run by default:
it exercises the orchestration and makes no model calls. `run --runtime model`
calls the LLMs named in the configuration, which costs money. It needs a
journal (`journal_dir` in the configuration or `--journal`) and
`ANTHROPIC_API_KEY`, `OPENAI_API_KEY` or `OPENROUTER_API_KEY`. `serve` always uses the dry-run
runtime and has no authentication, so keep it on a loopback address.

### OpenRouter

`"provider": "openrouter"` runs a role through
[OpenRouter](https://openrouter.ai/docs/api/api-reference/anthropic-messages/create-a-message)'s
Anthropic-compatible Messages endpoint (`https://openrouter.ai/api/v1/messages`),
authenticated with `Authorization: Bearer` and the key in `OPENROUTER_API_KEY`
(or the variable named by `api_key_env`; a variable that belongs to another
provider is refused). `model` is an OpenRouter slug:

```json
"llm": {
  "provider": "openrouter",
  "model": "anthropic/claude-sonnet-5.5",
  "max_tokens": 4096,
  "input_usd_per_mtok": 2,
  "output_usd_per_mtok": 10
}
```

The prices are examples; use the ones OpenRouter lists for the model. A cost
limit (`limits.max_cost_usd_per_run`) still needs positive prices, because the
estimate is used whenever OpenRouter states no usable cost. The limit stays a
best-effort cap checked before each call. OpenRouter reports cost in credits,
which agency treats as US dollars (OpenRouter's base currency; not yet
confirmed against a real call). No `HTTP-Referer` or `X-Title` header is sent,
so nothing identifies you or your app to OpenRouter beyond the key. The journal
records the model and provider that answered and the reported cost; see
[docs/journal.md](docs/journal.md).

Agents can call tools under `--runtime model`: a tool with a `command` is a
read-only executable the operator declares, run without a shell, with a
timeout, bounded output and an explicit environment. Dry runs and `serve`
never execute tools. See [Tools](docs/architecture.md#tools), and
`examples/tool-use/` for a workflow that reads a file with `cat`.

`make help` lists the make targets. `make install` builds `agency` and copies it
to `~/go/bin`, creating the directory if needed; set `INSTALL_DIR` to use
another one (`make install INSTALL_DIR=/usr/local/bin`). That directory must be
on your `PATH`. The default `--config` is a path relative to the working
directory, so outside this repository pass `--config` explicitly.

Running the example with its configured journal writes into
`examples/document-review/journal/`, which is gitignored.

## Checks

```sh
make check
```

runs `gofmt` (`fmt-check`), `go vet`, `go test -race`, the `bin/` Python tests
(SDLC launcher and `gh-pr-merge`) and the plugin's Node test. Each part also has its own target: `fmt-check`,
`vet`, `test`, `test-python`, `test-node`. The plugin's HTTP adapter Python tests
need `fastapi` and are skipped with a message when it is not installed.
