# Set up `agency develop`

From nothing to a first merged change. The details are in [develop.md](develop.md).

## 1. Tools and logins

- Go 1.25.1 or later, then `make install`: `agency` goes to `~/go/bin`, which must be on your `PATH`.
- `git`, and `gh` signed in (`gh auth login`) with a login that may push.
- `claude` and `codex`, each signed in on a subscription plan.
- Rootless Podman, with the coder's image. Images are never pulled for you:

  ```sh
  podman pull docker.io/library/node:24-bookworm-slim
  ```

- A token for the coder, so that its container does not get your login file: run
  `claude setup-token`, keep the token in a file only you can read, and load it
  in the shell you run `agency` from:

  ```sh
  export AGENCY_CLAUDE_TOKEN="$(cat ~/.config/claude/auth-token.txt)"
  ```

## 2. Repository map

`~/.config/agency/repos.json`, or the file `AGENCY_REPOS` names, lists your
repositories:

```json
{
  "version": 1,
  "repos": [
    {"shortcut": "example", "github": "owner/example", "checkout": "~/src/example",
     "container": "docker.io/library/golang:1.25.1-bookworm"}
  ]
}
```

| Field               | Meaning                                                                                                                  |
|---------------------|--------------------------------------------------------------------------------------------------------------------------|
| `version`           | Required, `1`.                                                                                                           |
| `shortcut`          | Required. Lower-case letters, digits, `-` and `_`, starting with a letter; not `issue` or `pr`.                          |
| `github`            | Required. `OWNER/NAME` or `https://github.com/OWNER/NAME`.                                                               |
| `checkout`          | Required. The local clone; absolute or starting with `~`. Its only `origin` must be the same repository.                 |
| `container`         | Optional. The local Podman image the repository's checks run in.                                                         |
| `trust_host_checks` | Optional, default `false`. `true` allows `--host-checks`: checks run on your machine, with your access and no isolation. |

An unknown, missing or repeated field, or a repeated shortcut, repository or
checkout, is an error. `agency resolve example 72` tests an entry.

## 3. Checks

`agency` runs the `checks` in the repository's `.agency.json`, or
`make check` if it names none. They run **without network**, with your
Go module cache read-only. For a Go repository, download its modules
first, and again when they change. Then try the checks that way on an
unchanged `main` before the first run, from the checkout:

```sh
go mod download
podman run --rm --network=none --userns=keep-id -v "$PWD:/src" -w /src \
  -v "$(go env GOMODCACHE):/mod:ro" -e HOME=/tmp -e GOMODCACHE=/mod \
  -e GOFLAGS=-buildvcs=false -e GOPROXY=off -e GOSUMDB=off -e GOTOOLCHAIN=local \
  docker.io/library/golang:1.25.1-bookworm make check
```

- **A program is missing.** For a Go repository, the
  [Go checks image](go-checks-image.md) has `rsync`, `zstd`, `golangci-lint` and
  more. Otherwise build an image that has it and name it as `container`:

  ```sh
  podman build -t localhost/example-checks - <<'EOF'
  FROM docker.io/library/golang:1.25.1-bookworm
  RUN apt-get update && apt-get install -y --no-install-recommends rsync
  ENV GOSUMDB=off
  EOF
  ```

- **A check needs the network**, such as a linter run with `go run tool@version`.
  Leave it to CI, and merge an `.agency.json` that lists the others:

  ```json
  {
    "version": 1,
    "default_branch": "main",
    "checks": ["make vet", "make test"],
    "format": ["gofmt -w ."]
  }
  ```

## 4. A change, from issue to merge

Write the plan for one open issue to a file: what to change, what not to, and the
tests. Start it with a `# ` heading, as that becomes the pull request's title.
The coder has no shell, so name the files to read. Work in several parts gets one
issue for each part.

```sh
git -C ~/src/example pull --ff-only
agency develop start example 72 --plan plan.md --claude-token-env AGENCY_CLAUDE_TOKEN
# Shows the plan, then: Start this run? [y/N]
agency develop publish example 72       # Publish this? [y/N]   opens a draft pull request
# Read the change, wait for CI, then:
agency develop merge example 72         # Merge this and clean up? [y/N]
```

Each shows its preview first; only `y` or `yes` goes on. `example 72` names the
issue's run; if there are several, you are asked which. Without a terminal
nothing is asked: run the command again with `--approve DIGEST`.

`merge` marks the pull request ready, merges the reviewed commit, runs
`git pull --ff-only` in a checkout that is on the default branch, and removes the
run's worktree and branch. You can still do this by hand, with `gh pr ready`,
`gh pr merge --match-head-commit COMMIT`, `git pull --ff-only` and
`agency develop cleanup example 72`.

- **Do not merge anything else** into the default branch between `start` and the
  merge: `publish` refuses a run whose base has moved.
- **Run by hand what the checks leave out** before you merge.

## If a run is not approved

| Outcome | Do |
| --- | --- |
| `blocked` | Read the findings (`agency develop show RUN_ID`). Finish by hand on the run's branch and open the pull request yourself, or start again with a better plan. |
| `stopped`, `interrupted`, `limit` | Fix the cause, then `agency develop resume RUN_ID --claude-token-env AGENCY_CLAUDE_TOKEN`. |
| `failed` | Read the reason, then start again with a changed plan. The same plan on the same base is refused, as its branch exists. |

After a merge by hand, `cleanup` works as usual. It knows only runs of `agency develop`.
