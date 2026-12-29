#!/usr/bin/env bash
# Checks the desktop template on real gVisor: the desktop, its page and its API, who may
# open it, Chrome and VS Code behind the credential proxy (the sandbox's CA, the
# key put on by the host, also in a fork), the databases as dev, and pausing
# once nobody looks. A fake provider on a Docker network with no way out, no
# real key.
#
#   scripts/desktop-probe/probe.sh          # every case
#   CASES="page chrome" scripts/desktop-probe/probe.sh
#   HOLD=18080 scripts/desktop-probe/probe.sh   # then keep it, with the gateway on
#                                               # that port, to look with a browser
#   DESKTOP_IMAGE=… NODE_IMAGE=… PREFIX=…       # other names for the images and containers
#
# Needs Docker 28 or newer and Go; SKIP_BUILD=1 uses the images already built.
# The template's image is mounted, not copied. Why the container needs its
# security options: see agent-probe/probe.sh.
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")"
ROOT="$(cd ../.. && pwd)"
P="${PREFIX:-sbx-cp-desk}"
HOST=api.anthropic.com
arch="$(docker version --format '{{.Server.Arch}}')"
DESKTOP_IMAGE="${DESKTOP_IMAGE:-safepit-desktop:$arch}"
NODE_IMAGE="${NODE_IMAGE:-sbx-cp-node}"

if [ -z "${SKIP_BUILD:-}" ]; then
  (cd "$ROOT" && make build-guest ARCH="$arch" >/dev/null &&
    docker build -q --build-arg GUEST_ARCH="$arch" -f templates/desktop/Dockerfile -t "$DESKTOP_IMAGE" . >/dev/null)
  docker build -q --target node -t "$NODE_IMAGE" ../agent-probe >/dev/null
fi
mkdir -p bin
(cd "$ROOT" && export CGO_ENABLED=0 GOOS=linux GOARCH="$arch" &&
  go build -trimpath -o scripts/desktop-probe/bin/ ./cmd/sp ./scripts/agent-probe/upstream)

cleanup() {
  docker rm -f "$P-node" "$P-up" >/dev/null 2>&1 || true
  docker network rm "$P" "$P-out" >/dev/null 2>&1 || true
  docker volume rm "$P" >/dev/null 2>&1 || true
}
trap cleanup EXIT
cleanup
docker network create --internal "$P" >/dev/null
docker volume create "$P" >/dev/null
docker run -d --name "$P-up" --network "$P" --network-alias "$HOST" -v "$P:/shared" -v "$PWD/bin:/probe:ro" "$NODE_IMAGE" \
  sh -c "exec /probe/upstream -hosts $HOST -ca-out /shared/ca.pem > /shared/requests.log 2>&1" >/dev/null
# A port can't be published from the internal network, hence the second one.
net=(--network "$P")
if [ -n "${HOLD:-}" ]; then
  docker network create "$P-out" >/dev/null
  net+=(--network "$P-out" -p "127.0.0.1:$HOLD:8080")
fi
docker run --rm --name "$P-node" "${net[@]}" -v "$P:/shared" -v "$PWD:/probe:ro" \
  --mount "type=image,source=$DESKTOP_IMAGE,target=/template" \
  -v "$PWD/bin:/usr/local/probe:ro" --cpus "${CPUS:-4}" --cpu-shares 256 --memory 5g \
  --security-opt seccomp=unconfined --security-opt systempaths=unconfined --security-opt apparmor=unconfined \
  --security-opt writable-cgroups=true --cgroupns=private \
  -e CASES="${CASES:-}" -e HOLD="${HOLD:-}" "$NODE_IMAGE" bash /probe/run.sh
