# Agency project context

The following GitHub repositories work together on this project:

- https://github.com/rustyeddy/trader — local checkout: `~/src/trader`
- https://github.com/rustyeddy/strategies — local checkout: `~/src/strategies`
- https://github.com/rustyeddy/portfolio — local checkout: `/srv/portfolio`

This `agency` repository holds shared workflow definitions. The `trader-dev` workflow now lives in the Strategies checkout under `agency/skills/trader-dev/`. When running it, use the repository named in the request or issue URL; don't assume one of the three is the default target.
