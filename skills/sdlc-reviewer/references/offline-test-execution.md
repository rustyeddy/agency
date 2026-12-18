# Offline execution of PR tests

Use a rootless container when a pinned checkout must be tested without host credentials or live network access. Inspect `podman images` for a trusted cached image matching the repository's declared toolchain, then run the relevant canonical check from the isolated checkout. Mount only that checkout and dependency-only caches, read-only; never mount the host home, credential stores, agent sockets, or service data. Put writable build output and HOME on tmpfs. If the dependencies are unavailable offline, report the gap rather than enabling network for untrusted code.

For Go, set `checkout`, `modcache`, and `image` to verified absolute host paths and the trusted image. Use `go test -count=1 ./...` in place of `make check` when an uncached direct test run is needed.

```sh
podman run --rm --pull=never --network=none --read-only \
  --cap-drop=ALL --security-opt=no-new-privileges --http-proxy=false \
  --userns=keep-id --tmpfs /tmp:rw,exec,mode=1777 \
  --mount "type=bind,source=$checkout,target=/src,ro" \
  --mount "type=bind,source=$modcache,target=/mod,ro" -w /src \
  -e HOME=/tmp -e GOCACHE=/tmp/go-cache -e GOMODCACHE=/mod \
  -e GOPROXY=off -e GOSUMDB=off -e GOTOOLCHAIN=local "$image" make check
```
