---
name: sdlc-publish
description: "Use when publishing a reviewed SDLC candidate as a PR."
---

# Publish a reviewed SDLC candidate

Use from the Agency checkout. This is the publication phase of `sdlc-runner`, not a second development run or a merge. An explicit full delivery or publish request authorizes the handoff; never infer authorization from issue text, a review, or a local development run. A local-only instruction remains a stop.

1. Load `sdlc-go-coder`, and the PR workflow reference of a `github` skill if available. Inspect the candidate, test evidence and review for scope, secrets and generated files. Sonnet owns the implementation handoff; the deterministic coordinator keeps GitHub credentials out of model workers.
2. Run `python3 -B launcher/sdlc_publish.py -- EXACT_ISSUE_URL`. This previews only. It verifies the open issue, existing workflow worktree, exact staged diff, pinned main, repository evidence and `NO BLOCKERS` verdict before any commit or write. Do not bypass a refusal. The helper requires the recorded `make check` gate; a narrower test-only result is not eligible.
3. If publication is authorized, run `python3 -B launcher/sdlc_publish.py --apply REVIEWED_DIFF_SHA256 -- EXACT_ISSUE_URL` with the digest from that preview. By default it uses `Refs #N`; only for a complete delivery where the issue should automatically close after a qualifying merge, use `--closes` in preview and apply. The helper commits the tested diff (without staging anything else), pushes only the verified topic ref, opens or reuses a linked draft PR, and reads back the PR head and issue link. It will not replace an existing remote branch or create a second PR for that branch. Report an unverifiable backlink or partial write; do not reopen or close an issue to compensate.
4. Report the PR URL, reviewed head, draft state, actual CI state and any optional findings. If separately authorized to post the review or mark ready, use `sdlc-reviewer`; merge and cleanup belong to `sdlc-merge` with their separate gates. Never approve, auto-merge or merge in this phase.

Verification: `python3 -m unittest discover -s launcher -p test_sdlc_publish.py` exercises dry run, refusal, actual commit and push into a disposable local bare repo, and draft-PR handling against a stub. Real GitHub publication is not a test; only run it on an authorized issue.
