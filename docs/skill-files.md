# File-backed skills

A skill is a Markdown procedure that an agent follows. A configuration declares
a catalog of skills by ID, and `workflow.Load` reads each one from
`<skills_dir>/<id>/SKILL.md`.

IDs use lowercase letters, digits and single hyphens, start and end with a
letter or digit, and are at most 63 characters. Each file needs YAML
frontmatter with non-empty string `name` and `description`, then a non-empty
Markdown body. The `name` must equal the directory and configuration ID.
Additional frontmatter keys are permitted and ignored.

```markdown
---
name: summarize-document
description: Summarize the supplied document in a few plain sentences.
---

Instructions go here.
```

The configuration lists the catalog, and agents refer to its IDs:

```json
{
  "skills_dir": "skills",
  "skills": [{"id": "summarize-document"}],
  "agents": [{"id": "summarizer", "role": "Summarizer", "skills": ["summarize-document"], "tools": []}],
  "workflows": [{"id": "review", "agents": ["summarizer"]}]
}
```

`examples/document-review/` is a complete example.

## Rules

- `skills_dir` defaults to `skills` beside the configuration file. Relative
  directories are resolved against that file's directory, never the working
  directory. Absolute directories work too.
- Only catalog entries are loaded. Other directories are ignored.
- File access is confined to the skills directory, including symlinks.
  A link that points outside it is refused.
- Every command that reads the configuration loads and validates skills first.
  A missing file, malformed or unclosed frontmatter, a `name` that does not
  match the ID, an empty description or body, an invalid ID, or an agent
  referencing an unknown skill is an error with context. YAML errors are never
  treated as Markdown.
- The body becomes the runtime instructions, and the description is kept in the
  catalog. Loading happens once at startup, with no hot reload.
- The loader does not follow Markdown links. Anything a skill needs must be in
  its own body or in the configuration's `authority`, `team` or `context`.
- A skill grants nothing: it gives an agent no tools, and it cannot raise any
  limit. Authority comes from the configuration.

Catalog entries with inline `instructions` instead of a file remain supported
for callers that build configurations in code. Non-empty inline instructions
win over the file for that entry, and the file is not read. `workflow.Decode`
accepts already-resolved JSON without touching the filesystem.

The journal records a SHA-256 digest of the exact instructions each step used
([journal.md](journal.md)).
