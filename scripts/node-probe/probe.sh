#!/usr/bin/env bash
# Checks on a real runtime what the Go tests check on fakes and on `local`: users,
# terminals, jobs, running out of memory, history, leases, API key policies,
# secrets behind the TLS proxy, sandboxes that end, rebuild, resize, sleep and
# wake on a real S3 server (MinIO), a node killed meanwhile, and forks and
# snapshots that go to a second node.
#
#   scripts/node-probe/probe.sh                          # on Firecracker
#   RUNTIME=gvisor scripts/node-probe/probe.sh
#   CASES="s3 restart" scripts/node-probe/probe.sh
#
# Firecracker runs in an arm64 machine with KVM that QEMU emulates (see
# ../docker-probe): it is slow and says what works, not how fast. The two nodes
# are two processes of one machine. Needs Docker 28 or newer, on arm64 for
# Firecracker, Go, and about 5 GB of memory. The containers have no privileges;
# the providers are fake and no key is real. Images and containers are named
# $PREFIX-* (default sp-node).
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")"
ROOT="$(cd ../.. && pwd)"
PREFIX="${PREFIX:-sp-node}"
RUNTIME="${RUNTIME:-firecracker}"
CPUS="${CPUS:-2}"
MINIO_IMAGE="${MINIO_IMAGE:-cgr.dev/chainguard/minio:latest}"
arch="$(docker version --format '{{.Server.Arch}}')"

case "$RUNTIME" in
  firecracker) image="$PREFIX-vm" context=../docker-probe target=() ;;
  gvisor) image="$PREFIX-gvisor" context=../agent-probe target=(--target node) ;;
  *) echo "RUNTIME is firecracker or gvisor" >&2; exit 2 ;;
esac
if [ -z "${SKIP_BUILD:-}" ]; then
  (cd "$ROOT" && make build-guest ARCH="$arch" >/dev/null &&
    docker build -q --build-arg GUEST_ARCH="$arch" -f templates/base/Dockerfile -t "$PREFIX-base:$arch" . >/dev/null)
  docker build -q "${target[@]+"${target[@]}"}" -t "$image" "$context" >/dev/null
fi
mkdir -p bin
log="bin/$RUNTIME.log"
(cd "$ROOT" && export CGO_ENABLED=0 GOOS=linux GOARCH="$arch" &&
  go build -trimpath -o scripts/node-probe/bin/ ./cmd/sp ./scripts/agent-probe/upstream)

cleanup() {
  docker rm -f "$PREFIX-run" "$PREFIX-s3" "$PREFIX-up" >/dev/null 2>&1 || true
  docker network rm "$PREFIX" >/dev/null 2>&1 || true
  docker volume rm "$PREFIX" >/dev/null 2>&1 || true
}
trap cleanup EXIT
cleanup
S3_KEY="$(openssl rand -hex 16)"
export S3_KEY
docker network create "$PREFIX" >/dev/null
MINIO_ROOT_PASSWORD="$S3_KEY" docker run -d --name "$PREFIX-s3" --network "$PREFIX" --cpus 1 --cpu-shares 256 \
  -e MINIO_ROOT_USER=probe -e MINIO_ROOT_PASSWORD "$MINIO_IMAGE" server /tmp/data >/dev/null
# In the network of MinIO, which is then on the loopback of the machine that
# QEMU runs in.
run=(docker run --rm --name "$PREFIX-run" --network "container:$PREFIX-s3" --cpus "$CPUS" --cpu-shares 256 --memory 5g
  -v "$PWD:/probe:ro" --mount "type=image,source=$PREFIX-base:$arch,target=/template"
  -e S3_KEY -e CASES="${CASES:-}" -e RUNTIME="$RUNTIME")
if [ "$RUNTIME" = firecracker ]; then
  # boot.sh passes CASES, TEMPLATE and TESTS on to the machine, in a file.
  run+=(-v "$ROOT/scripts/docker-probe/boot.sh:/boot.sh:ro" -e TESTS="$S3_KEY" -e TEMPLATE=base -e ROOTFS_SIZE=2G
    -e CPUS="$CPUS" -e MEM="${MEM:-4096}" "$image" bash /boot.sh)
else
  # The provider has a machine of its own: a sandbox never reaches its node's.
  docker volume create "$PREFIX" >/dev/null
  docker run -d --name "$PREFIX-up" --network "$PREFIX" --network-alias api.anthropic.com -v "$PREFIX:/shared" -v "$PWD/bin:/probe:ro" "$image" \
    /probe/upstream -hosts api.anthropic.com -ca-out /shared/ca.pem >/dev/null
  run+=(-v "$PREFIX:/shared:ro" --security-opt seccomp=unconfined --security-opt systempaths=unconfined --security-opt apparmor=unconfined
    --security-opt writable-cgroups=true --cgroupns=private "$image" bash /probe/run.sh)
fi
"${run[@]}" 2>&1 | tr -d '\r' | tee "$log"
if [ "$RUNTIME" = gvisor ]; then docker logs "$PREFIX-up" 2>&1 | sed 's/^/the API saw: /' | sort | uniq -c | tee -a "$log"; fi
grep -q '^PROBE OK' "$log"
if grep -q 'the API saw:.*"placeholder"' "$log"; then echo "FAIL  the API got a placeholder in the place of a key"; exit 1; fi
