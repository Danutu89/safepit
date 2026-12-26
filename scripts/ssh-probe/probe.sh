#!/usr/bin/env bash
# Checks SSH into sandboxes on real gVisor, the way an editor connects: `sp
# ssh-config` on the user's side, then ssh, scp, sftp, -L, a terminal and
# several connections at once through `sp tunnel`; the agents in `sh -lc`, the
# environment of the session, no OAuth token on the disk, a fork, and pausing
# once nobody is connected. A fake provider on a Docker network with no way
# out, no real key.
#
#   scripts/ssh-probe/probe.sh                       # coding-agent and desktop, every case
#   TEMPLATES=coding-agent CASES="config connect" scripts/ssh-probe/probe.sh
#
# Needs Docker 28 or newer and Go; SKIP_BUILD=1 uses the images already built.
# The images and containers are named $PREFIX-* (default sp-ssh). Why the
# container needs its security options: see agent-probe/probe.sh.
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")"
ROOT="$(cd ../.. && pwd)"
PREFIX="${PREFIX:-sp-ssh}"
P="$PREFIX-probe"
HOST=api.anthropic.com
arch="$(docker version --format '{{.Server.Arch}}')"
TEMPLATES="${TEMPLATES:-coding-agent desktop}"

if [ -z "${SKIP_BUILD:-}" ]; then
  (cd "$ROOT" && make build-guest ARCH="$arch" >/dev/null)
  for t in $TEMPLATES; do
    (cd "$ROOT" && docker build -q --build-arg GUEST_ARCH="$arch" -f "templates/$t/Dockerfile" -t "$PREFIX-$t:$arch" . >/dev/null)
  done
  docker build -q --target node -t "$PREFIX-node" ../agent-probe >/dev/null
  docker build -q --build-arg NODE_IMAGE="$PREFIX-node" -t "$PREFIX-ssh-node" . >/dev/null
fi
mkdir -p bin
(cd "$ROOT" && export CGO_ENABLED=0 GOOS=linux GOARCH="$arch" &&
  go build -trimpath -o scripts/ssh-probe/bin/ ./cmd/sp ./scripts/agent-probe/upstream)

cleanup() {
  docker rm -f "$P-node" "$P-up" >/dev/null 2>&1 || true
  docker network rm "$P" >/dev/null 2>&1 || true
  docker volume rm "$P" >/dev/null 2>&1 || true
}
trap cleanup EXIT
fails=0
for t in $TEMPLATES; do
  echo "##### $t"
  cleanup
  docker network create --internal "$P" >/dev/null
  docker volume create "$P" >/dev/null
  docker run -d --name "$P-up" --network "$P" --network-alias "$HOST" -v "$P:/shared" -v "$PWD/bin:/probe:ro" "$PREFIX-ssh-node" \
    sh -c "exec /probe/upstream -hosts $HOST -ca-out /shared/ca.pem > /shared/requests.log 2>&1" >/dev/null
  docker run --rm --name "$P-node" --network "$P" -v "$P:/shared" -v "$PWD:/probe:ro" \
    --mount "type=image,source=$PREFIX-$t:$arch,target=/template" \
    -v "$PWD/bin:/usr/local/probe:ro" --cpus "${CPUS:-2}" --cpu-shares 256 --memory 6g \
    --security-opt seccomp=unconfined --security-opt systempaths=unconfined --security-opt apparmor=unconfined \
    --security-opt writable-cgroups=true --cgroupns=private \
    -e CASES="${CASES:-}" -e TEMPLATE="$t" "$PREFIX-ssh-node" bash /probe/run.sh || fails=$((fails + 1))
done
[ "$fails" = 0 ]
