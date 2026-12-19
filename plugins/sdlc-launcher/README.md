# SDLC Launcher

In Hermes Desktop, select an **SDLC** chat and click **SDLC Runner** under the
SDLC agent in the chat sidebar. **Ctrl+K → Start SDLC Run** also opens the same
right-hand panel without navigating away from your chat. Enter `strategies 72`
or `trader 72` and preview the
canonical target. Choose **Dry Run** or, for a PR, **Review PR (read-only)**.

For a small bug in an open issue, click **Run development locally** under
**Develop this issue**. No package field is required. If you reopen the panel after a completed issue
dry run, **Continue to development** previews that same issue again; it does
not start writing until you click **Run development locally**.
The runner verifies the issue and base, asks the pinned GPT Sol coordinator to
identify the affected packages using the issue and tracked Go package inventory,
and checks the selected packages against the issue's scope. If scope is unclear
or exceeds the bounded work set, it stops before creating a worktree.
For an eligible change, it uses tool-free Claude Code Sonnet 5.5 on Pro for the test and
fix. It creates a separate branch/worktree from the verified `main` SHA, builds
the full Go module before and after editing, and requires the named regression
to fail before the fix and pass afterward. It checks formatting and package
coverage and runs the offline repository gate (`make check` for Strategies,
`go test -mod=readonly ./...` for Trader) in rootless Podman with no network.
It sends the local diff to a separate
tool-free GPT Sol review session. The base, worktree, test evidence and review
are shown in the panel. The staged candidate is not a commit or a PR. Failures
after worktree creation preserve local artifacts for inspection.

After an interruption during implementation, select an SDLC chat and open the
runner. **Saved development** lists unfinished checkpoints from disk even if
there is no recent run in memory. Click **Resume development · repo #number**,
not **Run development locally**. Recovery requires one saved
checkpoint after the red regression gate, checks the same worktree, base and
regression content, and uses the exact saved Claude session ID. A run made
before session persistence can be registered locally with no session ID: its
first recovery starts a fresh Claude session in the same worktree. Resume never
creates a new branch or overwrites additional worktree changes.

This pilot supports up to four existing packages using Go 1.25.1 and a locally cached
`docker.io/library/golang:1.25.1-bookworm` image and dependencies. It stops if
the exact Claude subscription route or offline test gate cannot run; no
alternate billing route is used by this pilot. No push, draft PR, review
posting, merge, or automatic fixes are enabled.

Explicitly approved local issue decisions can be stored in the SDLC profile as
`sdlc-intake/<repo-alias>/<issue-number>.md`. They supplement the GitHub issue as
requirements data; they cannot authorize publication or commands.

For merged PRs, use **Preview local cleanup** and then **Confirm local cleanup**.
Cleanup can switch the retained checkout to `main`, fast-forward it, and remove
the verified SDLC worktree, local topic branch, and stale tracking ref. A local
change, dirty worktree, moved ref, or non-fast-forward blocks the operation.
GitHub must already have deleted the remote branch. No GitHub writes are made
by the cleanup runner. Merge is not enabled here.

The coordinator records ownership after creating or revising an open workflow PR
and verifying its exact head. From the Agency checkout, the trusted handoff is
`python3 bin/sdlc_cleanup.py --record-owned-worktree /absolute/worktree REPO pr NUMBER`
with a supported alias (`strategies` or `trader`). Do not register a worktree
the workflow did not create. The Desktop panel cannot record ownership or
accept arbitrary local paths. A merged PR without a matching record cannot
delete existing artifacts.

Switch chats or close the panel while a run is active. Reopen it from an SDLC
chat to see the active run or latest result; you don't need to submit it again.
The backend owns the run and its latest result for the lifetime of that plugin
host. A backend restart can clear it; closing the panel does not.

Link this package into the SDLC profile’s `plugins/` folder and enable it for
that profile without granting tool override. Keep the linked source in the
`agency` checkout so the backend can find `agency/bin`. In Desktop, use
**Capabilities → Plugins → Rescan**, then enable the Desktop part of
**SDLC Launcher** if it is off. The launcher never uses the current chat model.

Check the package with `hermes -p sdlc plugins doctor plugins/sdlc-launcher`.
Run launcher tests with `python3 -m unittest discover -s bin -p 'test_sdlc*.py'`,
and HTTP adapter tests with `python3 -m unittest discover -s plugins/sdlc-launcher`.
Exercise sidebar, panel, and reopen behavior with `node --experimental-vm-modules plugins/sdlc-launcher/test_desktop.mjs`.
The adapter tests include a read-only query to Strategies PR #72 and need the
local clone and `gh` access.