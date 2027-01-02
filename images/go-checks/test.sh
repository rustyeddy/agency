#!/bin/sh
# Run smoke.sh in the image, under the restrictions agency puts on a check:
# rootless Podman, no network, a read-only root and a private /tmp.
#
#	images/go-checks/test.sh [IMAGE]
set -eu

image=${1:-localhost/agency-go-checks:1.25.1-v2}
dir=$(dirname -- "$0")

exec podman run --rm -i --pull=never --network=none --read-only --tmpfs /tmp \
	--userns=keep-id --cap-drop=ALL --security-opt=no-new-privileges \
	--http-proxy=false --env HOME=/tmp "$image" bash -s <"$dir/smoke.sh"
