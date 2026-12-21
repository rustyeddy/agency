# Hermes runtime

Everything in this directory depends on Hermes Agent and belongs to the
Hermes-specific runtime layer of this repository. Nothing under here is part of
the Go module, and the generic layers (`cmd/`, `internal/`, `workflows/`,
`skills/`, `agents/`, `docs/`, `examples/`) must not depend on it.

| Path | Contents |
| --- | --- |
| `plugins/sdlc-launcher/` | The Hermes Desktop plugin (sidebar panel, ⌘K command) and its dashboard API adapter, which invokes the runtime-agnostic scripts in the top-level `launcher/` directory. |

## Why this directory exists

`runtimes/<name>/` holds one agent runtime's glue so the rest of the repository
stays runtime-neutral. This directory holds only the Hermes Desktop surface;
the SDLC pipeline itself (`launcher/`) is runtime-agnostic: it talks to model
providers directly with environment-variable API keys and keeps its state
under `SDLC_HOME` (default `~/.sdlc`). The plugin here is a thin UI over that
pipeline.

## Running the checks

From the repository root:

```sh
make check   # gofmt, go vet, go test -race, plus the launcher's Python and Node tests
```

The Makefile targets `test-python` and `test-node` point at this directory.

## Notes

- The plugin's dashboard adapter resolves `launcher/` relative to the
  repository root (`plugin_api.py`: `AGENCY`).
- The launcher scripts are invoked by the skills `sdlc-runner`, `sdlc-publish`,
  `sdlc-merge` and `sdlc-go-coder` via their documented commands.
- Credentials, memories, sessions and other runtime profile state stay under
  `~/.hermes/profiles/<name>/`; nothing here stores them.
