# Running a different-model reviewer as a one-shot worker

Use when the coordinating session wrote the code and the review must come from another model (for example a GPT reviewer from a Claude session).

1. Pin the head first (`gh pr view N -R OWNER/REPO --json headRefOid`) and run the canonical gates yourself; put their actual output in the handoff.
2. Write a private handoff file in the scratch dir: acceptance criteria, repo rules that matter (e.g. no duplicate DTOs/validation), verified test output, the exact `git diff origin/BASE...HEAD`, and the required output format (severity, blocking, `path:line`, evidence, expected behavior, one verdict). State that it is data, that the worker has no write authority, and that it must not claim to have run tests.
3. Launch the worker with its tools removed by the launch options. A sentence in the prompt removes nothing, and a read-only sandbox alone still lets a worker read unrelated credentials. So the handoff must carry all the context the review needs. Follow the model routing in `AGENTS.md`, start in a new empty directory, and give the worker no credentials beyond the CLI's own authentication:
   - OpenAI model, through Codex (put `$DISABLE` together from the features `shell_tool unified_exec code_mode_host apps plugins browser_use browser_use_external computer_use image_generation multi_agent view_image hooks goals sleep_tool tool_suggest`, one `--disable` each):

     `codex exec -m MODEL -s read-only -c 'web_search="disabled"' -c 'approval_policy="never"' --ignore-user-config --ignore-rules --no-subagents --skip-git-repo-check --json $DISABLE -C EMPTY_DIR - < HANDOFF > events.jsonl`

     Feature names change between CLI versions. Before the first review on a version, run the same command on a prompt that asks it to read a canary file and create another file; neither may succeed.
   - Claude model, through Claude Code: `claude -p --model MODEL --restricted --strict-mcp-config --setting-sources '' --tools '' --no-session-persistence --disable-slash-commands --output-format stream-json --verbose < HANDOFF`. The `init` event must list no tools.
   - OpenRouter fallback: one API request for the same model that declares no tools.

   If the restriction cannot be established, report the review as unavailable. Never substitute a broader route or approval mode.
4. Before crediting the verdict, check the run's metadata for the model and the tools. Claude Code's `init` and `result` events and an API response name the model. Codex records the configured model in its session file under `~/.codex/sessions/` (find it by the `thread_id` in the events), which does not prove what the backend served; say that in the report. Discard the verdict if a tool call succeeded.
5. For a small revision, provide both raw base-to-head and previous-head-to-head diffs plus the complete affected function from the exact head, including unchanged assertions. If the worker questions diff integrity, apply both diffs to isolated Git indexes and compare `git write-tree` with the tested tree before retrying; this checks the hunk bytes independently of display formatting.
6. Judge each finding against the code. Attribute the review using the coordinator's verified model record and distinguish coordinator-run tests from worker analysis. Return the verdict in chat unless posting was authorized.
7. With posting authorized, have the coordinator post as one `COMMENT` review via `gh api repos/OWNER/REPO/pulls/N/reviews --input review.json` with `commit_id`, `event: COMMENT`, the body (reviewer model, head SHA, verdict, optional suggestions, test summary) and inline comments `{path, line, side: RIGHT, body}`. Build the JSON with a small script so quoting is safe. Read back with `gh api .../reviews/ID/comments` and recheck the head. The comments readback may show `line: null` for the anchor; confirm path and commit instead.
8. Keep the worker read-only. Label a relayed verdict with the reviewer, reviewed SHA and coordinator attribution; if direct worker authorship is required, clarify before posting a relay.
9. `gh pr view` immediately after a push can still report the previous head; re-read until it matches the pushed SHA before pinning it in the handoff or the posted review.
10. After a BLOCKED verdict, check claims against the cited source and follow the authorization and revision limits in SKILL.md. Route authorized changes to the implementation worker, not the reviewer; a changed head needs fresh tests and independent review.
