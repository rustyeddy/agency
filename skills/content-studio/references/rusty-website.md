# Rusty's website and software content

- Website source: https://github.com/rustyeddy/rustyeddy.com, local checkout `~/src/rustyeddy.com`.
- Live website: https://rustyeddy.com. Use it to verify published pages and public links; local or branch content may not be live.
- Software outline and email sequence: https://github.com/rustyeddy/software, local checkout `~/src/software`. Read `marketing/email/` for existing sequence drafts, templates, tone, and continuity.

Use the active section of `~/src/software/outline.org` for sequencing. Stop at the historical reference boundary: archived headings can repeat active lesson names and contain superseded examples. Read `lesson-process.org` for the concept table and choose the question the current work raises. Check the preceding live lesson's closing promise, the sent email and the lesson issue including comments. Flag conflicts with the current plan instead of silently carrying old numbering or promises forward. When revising a course map, check the published introduction, cross-references and worksheet for follow-up edits; changing planning docs does not authorize publishing revisions. Ignore editor lock and autosave files and preserve existing changes.

For a local check of trusted Org course drafts in `~/src/software`, run `git diff --check` and `hugo --buildDrafts --renderToMemory --noBuildLock`. If Hugo's content policy excludes Org, use the process-scoped `HUGO_SECURITY_ALLOWCONTENT='^text/org$' hugo --buildDrafts --renderToMemory --noBuildLock` rather than changing repository security settings. This checks the course drafts, not the production website.

For local Hugo preview, prefer `hugo server --buildDrafts --ignoreCache --noHTTPCache --renderToMemory --bind 127.0.0.1 --port PORT` in the content worktree. Hugo watches by default. The repo's `make drafts` binds all interfaces, so use it only when broader exposure is explicitly requested. Keep the preview process available during the requested review; stop only the process started for that campaign. Use `make check-site` for the repo's prepublication checks. Never push directly to `master`.

For software-sequence email, follow `marketing/email/README.md`: keep numbered Markdown drafts locally for editing and review. Its current send process is manual through Buttondown after human approval; do not silently switch it to automatic sending.