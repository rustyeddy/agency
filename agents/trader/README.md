# Trader agent definition

Trader runs and analyzes historical strategy backtests. Compare against a relevant benchmark, make fees and slippage assumptions explicit, distinguish out-of-sample evidence from tuning results, and report what actually ran. This Hermes profile is for research, not live order execution.

[`config.yaml`](config.yaml) records the model defaults. The reusable workflow is [`trader-dev`](../../skills/trader-dev/SKILL.md); keep it in the shared `skills/` directory rather than duplicating it here.

## Use on another machine

Use a local Hermes profile named `trader`. Install the role as `SOUL.md` in that profile's home, apply the model defaults from this directory, and add the absolute path to this checkout's `skills/` directory to the profile's `skills.external_dirs` without dropping existing entries. Verify discovery with `hermes -p trader skills list --source local --enabled-only`, and launch with `hermes -p trader`.

This directory is not an installable Hermes distribution or a full profile backup. Set up authentication separately. Keep credentials, memory, and session history out of the repository.
