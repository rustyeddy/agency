# Website agent definition

This directory holds the design, setup notes, and portable [role instructions](SOUL.md) for the `website` Hermes profile. The installed profile stays under `~/.hermes/profiles/website/`. Do not put credentials, memory, chat history, or other runtime files in this repository.

## Current setup

- Coordinator model: `openai-codex` / `gpt-6.2-sol`.
- Shared workflow: [`content-studio`](../../skills/content-studio/SKILL.md), discovered through the profile's `skills.external_dirs` entry for this checkout's `skills/` directory.
- Entry point: `/content-studio`, with `campaign`, `resume`, `report`, `copy`, `graphic`, and `email` modes. Current routing is documented in the skill. Loading a mode does not change the chat model.

## Proposed worker split (not implemented)

Keep `content-studio` as the front door and runner. Keep `campaign`, `resume`, and `report` as runner modes and preserve `copy`, `graphic`, and `email` as user-facing shortcuts. The runner owns campaign state and approval gates; workers return drafts or assets, not published pages or sent emails.

Extract graphics first because rendering, layout, and alt-text checks differ from copy work. Keep copy and email together if they share an editorial process and model; separate them if independent reuse or distinct model routes warrant it.

Keep the worker-to-model map with the runner. Launch each worker in a separate run with explicit `--provider`, `--model`, and `--skills` flags, or use the appropriate external tool for a subscription-backed route. Put the mapping in a launcher script if it must be enforced. No new worker models are selected here.

## Portability

On another machine, use a local `website` Hermes profile, apply the coordinator defaults, and register that machine's absolute path to this checkout's `skills/` directory without dropping other registered directories. Verify `content-studio` with `hermes -p website skills list --source local --enabled-only`. Set up authentication on that machine rather than copying tokens. This document is not an installable Hermes distribution.
