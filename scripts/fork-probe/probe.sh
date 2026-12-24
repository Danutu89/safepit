#!/usr/bin/env bash
# Checks on real gVisor that a terminal and a streaming exec don't keep a
# sandbox awake once a fork has cut their connections: the source and the copy
# both pause by themselves, and what ran there is ended. Then, without a fork,
# that a quiet terminal and a quiet exec stay open.
#
#   scripts/fork-probe/probe.sh                      # every case
#   CASES="shell" scripts/fork-probe/probe.sh
#
# Needs Docker 28 or newer and Go; SKIP_BUILD=1 uses the images already built.
# The images and containers are named $PREFIX-* (default sp-fork). Why the
# container needs its security options: see agent-probe/probe.sh. It has no
# network.
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")"
ROOT="$(cd ../.. && pwd)"
PREFIX="${PREFIX:-sp-fork}"
arch="$(docker version --format '{{.Server.Arch}}')"

if [ -z "${SKIP_BUILD:-}" ]; then
  (cd "$ROOT" && make build-guest ARCH="$arch" >/dev/null &&
    docker build -q --build-arg GUEST_ARCH="$arch" -f templates/base/Dockerfile -t "$PREFIX-base:$arch" . >/dev/null)
  docker build -q --target node -t "$PREFIX-node" ../agent-probe >/dev/null
fi
mkdir -p bin
(cd "$ROOT" && CGO_ENABLED=0 GOOS=linux GOARCH="$arch" go build -trimpath -o scripts/fork-probe/bin/ ./cmd/sp)
# Which code this is about; run.sh compares the hash with the agent that runs.
sha="$(openssl dgst -sha256 -r "$ROOT/bin/guest-agent-linux-$arch" | cut -d' ' -f1)"
echo "guest-agent $sha"
echo "of $(git -C "$ROOT" log -1 --format='%h %s') $(git -C "$ROOT" diff --quiet HEAD -- '*.go' go.mod go.sum || echo '+ changes')"

trap 'docker rm -f "$PREFIX-probe" >/dev/null 2>&1 || true' EXIT
docker run --rm --name "$PREFIX-probe" --network none -v "$PWD:/probe:ro" \
  --mount "type=image,source=$PREFIX-base:$arch,target=/template" \
  --cpus "${CPUS:-2}" --cpu-shares 256 --memory 3g \
  --security-opt seccomp=unconfined --security-opt systempaths=unconfined --security-opt apparmor=unconfined \
  --security-opt writable-cgroups=true --cgroupns=private \
  -e CASES="${CASES:-}" -e WATCH="${WATCH:-}" -e GUEST_SHA="$sha" "$PREFIX-node" bash /probe/run.sh
