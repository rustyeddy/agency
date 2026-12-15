# Rusty's website and software content

- Website source: https://github.com/rustyeddy/rustyeddy.com, local checkout `~/src/rustyeddy.com`.
- Live website: https://rustyeddy.com. Use it to verify published pages and public links; local or branch content may not be live.
- Software outline and email sequence: https://github.com/rustyeddy/software, local checkout `~/src/software`. Read `marketing/email/` for existing sequence drafts, templates, tone, and continuity.

Use `~/src/software/outline.org` as the single source of truth for course structure and lesson sequencing. Ignore editor lock and autosave files. Preserve existing changes in both checkouts; campaign drafts may be edited locally at the paths governed by the campaign workflow.

For local Hugo preview, prefer `hugo server --buildDrafts --ignoreCache --noHTTPCache --renderToMemory --bind 127.0.0.1 --port PORT` in the content worktree. Hugo watches by default. The repo's `make drafts` binds all interfaces, so use it only when broader exposure is explicitly requested. Keep the preview process available during the requested review; stop only the process started for that campaign. Use `make check-site` for the repo's prepublication checks. Never push directly to `master`.

For software-sequence email, follow `marketing/email/README.md`: keep numbered Markdown drafts locally for editing and review. Its current send process is manual through Buttondown after human approval; do not silently switch it to automatic sending.