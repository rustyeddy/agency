# SDLC agent definition

This directory holds the shareable definition for the `sdlc` Hermes agent:
`SOUL.md` contains its role instructions and `config.yaml` pins the coordinator
default to OpenAI Codex / `gpt-6-luna`.

## Shared skills and tools

The workflow skills live in this repository's top-level `skills/` directory and
are the source of truth. When setting up a Hermes profile from this definition,
add the absolute path to this checkout's `skills/` directory under the profile's
`skills.external_dirs`. In particular, `sdlc-runner` routes implementation and
independent review to separate model routes; see that skill for required
provider access and execution constraints.

Tool availability is supplied by the Hermes installation and enabled toolsets;
this definition does not grant tools or copy credentials. Each user must set up
their own provider login and integrations. Do not store credentials, memories,
sessions, or runtime profile state here.

## Layout

This is a source definition, not a standalone Hermes profile or distribution.
The repository can hold multiple definitions under `agents/<name>/`, while
reusing the top-level `skills/` tree. The live Hermes profile and its local
state remain under the user's Hermes home; use the instructions and defaults
here when setting up that profile. Do not copy credentials, memories, sessions,
or runtime state into this directory.
