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
| `docs/` | [Architecture](docs/architecture.md), [skill files](docs/skill-files.md) and [journal format](docs/journal.md). |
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
`ANTHROPIC_API_KEY` or `OPENAI_API_KEY`. `serve` always uses the dry-run
runtime and has no authentication, so keep it on a loopback address.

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
