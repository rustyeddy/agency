# SDLC Launcher

In Hermes Desktop, select an **SDLC** chat and click **SDLC Runner** under the
SDLC agent in the chat sidebar. **Ctrl+K → Start SDLC Run** also opens the same
right-hand panel without navigating away from your chat. Enter `strategies 72`
or `trader 72` and preview the
canonical target. Choose **Dry Run** or, for a PR, **Review PR (read-only)**.
For merged PRs, use **Preview local cleanup** and then **Confirm local cleanup**.
Cleanup can switch the retained checkout to `main`, fast-forward it, and remove
the verified SDLC worktree, local topic branch, and stale tracking ref. A local
change, dirty worktree, moved ref, or non-fast-forward blocks the operation.
GitHub must already have deleted the remote branch. No GitHub writes are made
by the cleanup runner. Merge and issue development are not enabled here.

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