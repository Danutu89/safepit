#!/usr/bin/env bash
# Checks the coding-agent template on real gVisor: its toolchains, Postgres and
# Redis, the CPU and memory limits, and how the coding CLIs behave behind the
# credential proxy: which hosts and headers they use, that they start with a
# placeholder key, trust the sandbox's CA, and get an answer when the proxy puts
# the key on. Fake providers on a Docker network with no way out, no real key.
#
#   scripts/agent-probe/probe.sh            # every case
#   CASES="claude codex" scripts/agent-probe/probe.sh
#   PROBE_IMAGE=my-probe TEMPLATE_IMAGE=my-agent:dev scripts/agent-probe/probe.sh
#                                           # other image names than the default
#
# Needs Docker (28 or newer, for writable-cgroups) and Go. The container is not
# privileged: runsc runs in a user namespace, which needs seccomp and the masked
# /proc paths out of the way.
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")"
ROOT="$(cd ../.. && pwd)"
IMAGE="${PROBE_IMAGE:-sbx-cp-probe}"
P="$IMAGE${SUFFIX:-}" # SUFFIX=-2: a second probe beside the first
HOSTS=api.anthropic.com,api.openai.com,generativelanguage.googleapis.com,openrouter.ai,platform.claude.com
arch="$(docker version --format '{{.Server.Arch}}')"
TEMPLATE_IMAGE="${TEMPLATE_IMAGE:-safepit-coding-agent:$arch}"

if [ -z "${SKIP_BUILD:-}" ]; then
export CGO_ENABLED=0 GOOS=linux GOARCH="$arch"
mkdir -p bin
(cd "$ROOT" && go build -trimpath -o scripts/agent-probe/bin/sp ./cmd/sp &&
  go build -trimpath -o scripts/agent-probe/bin/upstream ./scripts/agent-probe/upstream)
(cd "$ROOT" && make build-guest ARCH="$arch" >/dev/null &&
  docker build -q --build-arg GUEST_ARCH="$arch" -f templates/coding-agent/Dockerfile -t "$TEMPLATE_IMAGE" . >/dev/null)
docker build -q --build-arg TEMPLATE_IMAGE="$TEMPLATE_IMAGE" -t "$IMAGE" . >/dev/null
fi

cleanup() {
  docker rm -f "$P-node" "$P-up" >/dev/null 2>&1 || true
  docker network rm "$P" >/dev/null 2>&1 || true
  docker volume rm "$P" >/dev/null 2>&1 || true
}
trap cleanup EXIT
cleanup
docker network create --internal "$P" >/dev/null
docker volume create "$P" >/dev/null
aliases=(); for h in ${HOSTS//,/ }; do aliases+=(--network-alias "$h"); done
docker run -d --name "$P-up" --network "$P" "${aliases[@]}" -v "$P:/shared" --entrypoint sh "$IMAGE" \
  -c "exec upstream -hosts $HOSTS -ca-out /shared/ca.pem > /shared/requests.log 2>&1" >/dev/null
docker run --rm --name "$P-node" --network "$P" -v "$P:/shared" -v "$PWD/run.sh:/run.sh:ro" --cpus "${CPUS:-2}" --cpu-shares 256 --memory 3g \
  --security-opt seccomp=unconfined --security-opt systempaths=unconfined --security-opt apparmor=unconfined \
  --security-opt writable-cgroups=true --cgroupns=private \
  -e CASES="${CASES:-}" -e KEEP_LOG="${KEEP_LOG:-}" "$IMAGE" \
  bash /run.sh
