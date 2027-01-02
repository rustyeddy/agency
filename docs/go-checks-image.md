# Go checks image

A Podman image for the checks of Go repositories, including ones whose tests
run backup scripts. It is optional: `agency` runs checks in whatever local image
you name, and its own `make check` needs neither Podman nor this image.

The image is `localhost/agency-go-checks:1.25.1-v2`, made from
[images/go-checks/Containerfile](../images/go-checks/Containerfile):

| Contents                               | Source                                              |
|----------------------------------------|-----------------------------------------------------|
| Go 1.25.1, `gofmt`                     | The official `golang:1.25.1-bookworm`, by digest.   |
| `make`, `gcc` and libc headers (`-race`), Bash, Git | The same base.                         |
| GNU core and text utilities, `flock`   | Debian bookworm.                                    |
| `rsync`, `zstd`                        | Debian bookworm.                                    |
| `golangci-lint` v2.13.0                | Its release binary, checked against pinned SHA-256. |

It sets `GOTOOLCHAIN=local` and `GOSUMDB=off`. The Debian packages are not
pinned to versions, so two builds on different days can differ in their patch
releases.

## Build and test

From the root of this repository, with rootless Podman. Building needs the
network, for the base image, Debian and GitHub; `agency` never builds or pulls
it for you.

```sh
podman build -t localhost/agency-go-checks:1.25.1-v2 images/go-checks
images/go-checks/test.sh            # or: images/go-checks/test.sh OTHER_IMAGE
```

[test.sh](../images/go-checks/test.sh) runs
[smoke.sh](../images/go-checks/smoke.sh) in the image with no network, a
read-only root and a private `/tmp`. It checks the tools and their versions,
builds and tests a small module with the race detector and the linter (and
requires both to report a planted fault), and does a backup and restore with
`rsync`, `tar`, `zstd` and `flock`. Run it after every build.

The build is pinned for `amd64` and `arm64`. Only the machine you build on is
tested.

## Before a repository uses it

- **Download its modules** on the host, and again when they change:
  `go mod download`. The checks see your module cache read-only and have no
  network.
- **Call the linter as `golangci-lint`.** A check such as
  `go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.13.0` builds
  the linter, which needs a newer Go than this image has. For a Makefile:

  ```make
  LINT ?= go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.13.0
  lint: ; $(LINT) run ./...
  ```

  with `make lint LINT=golangci-lint` as the check. The check commands belong in
  that repository's `.agency.json`.
- **Try its checks** on an unchanged default branch, from a clean checkout. The
  checks may write to the checkout. Replace `make check` with each command of
  `.agency.json`:

  ```sh
  go mod download
  mod=$(go env GOMODCACHE)
  podman run --rm --pull=never --network=none --read-only --tmpfs /tmp \
    --userns=keep-id --cap-drop=ALL --security-opt=no-new-privileges --http-proxy=false \
    -v "$PWD:$PWD" -w "$PWD" -v "$mod:$mod:ro" \
    -e HOME=/tmp -e GOMODCACHE="$mod" -e GOPROXY=off -e GOFLAGS=-mod=readonly \
    localhost/agency-go-checks:1.25.1-v2 make check
  ```

  This is for an ordinary clone. In a linked worktree, also mount the
  repository's git directory, read-only, at its own path.

## Map a repository to it

After its checks pass, set `container` in the
[repository map](setup.md#2-repository-map):

```json
{"shortcut": "example", "github": "owner/example", "checkout": "~/src/example",
 "container": "localhost/agency-go-checks:1.25.1-v2"}
```

To try it for one run without changing the map, use
`--check-image localhost/agency-go-checks:1.25.1-v2`. The image does not need
`trust_host_checks` or `--host-checks`.

## Change and roll back

- A change to the contents gets a new tag (`-v3`, …), in `test.sh` and on this
  page, so that an existing tag keeps its meaning.
- To roll back, set `container` to its previous value. That affects new runs.
- A run records its check image, and `resume` uses it again. Keep an image until
  no unfinished run names it; only then remove it, with `podman rmi`.
