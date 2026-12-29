#!/usr/bin/env bash
# Applies deploy/k3s to a real k3s: two gateway replicas on Postgres behind
# Traefik, and a node pod whose sandboxes are Firecracker VMs with the jailer.
# QEMU emulates the arm64 machine with KVM that k3s runs on (see
# ../docker-probe), so this says what works and not how fast: about 15 minutes.
#
#   scripts/k3s-probe/probe.sh
#   DEBUG=1 scripts/k3s-probe/probe.sh    # a line every 15 s, and the kernel's log
#
# Needs Docker on arm64, Go, about 6 GB of memory and 6 GB of disk. The
# containers have no privileges; the node pod has, inside the emulated machine.
# Images and containers are named $PREFIX-* (default sp-k3s).
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")"
ROOT="$(cd ../.. && pwd)"
PREFIX="${PREFIX:-sp-k3s}"
CPUS="${CPUS:-4}"
K3S="${K3S:-v1.37.4+k3s1}"
MINIO_IMAGE="${MINIO_IMAGE:-cgr.dev/chainguard/minio:latest}"
POSTGRES_IMAGE="${POSTGRES_IMAGE:-postgres:17-alpine}"

mkdir -p bin
url="https://github.com/k3s-io/k3s/releases/download/${K3S/+/%2B}"
if [ ! -f "bin/$K3S" ]; then
  (cd bin && curl -fsSL -o sums "$url/sha256sum-arm64.txt" && curl -fsSLO "$url/k3s-arm64" && curl -fsSLO "$url/k3s-airgap-images-arm64.tar.zst" &&
    grep -E ' (k3s-arm64|k3s-airgap-images-arm64.tar.zst)$' sums | shasum -a 256 -c - && mv k3s-arm64 k3s && chmod 755 k3s && touch "$K3S")
fi
if [ -z "${SKIP_BUILD:-}" ]; then
  (cd "$ROOT" && make build-guest ARCH=arm64 >/dev/null && make image ARCH=arm64 VERSION=probe >/dev/null 2>&1 &&
    docker build -q --build-arg GUEST_ARCH=arm64 -f templates/base/Dockerfile -t "$PREFIX-base:arm64" . >/dev/null)
  docker build -q -t "$PREFIX-vm" ../docker-probe >/dev/null
  # As the header of node.yaml says.
  docker build -q -t safepit-node:probe - >/dev/null <<EOF
FROM $PREFIX-vm AS vm
FROM safepit:probe
COPY --from=vm /vm/usr/local/bin/firecracker /vm/usr/local/bin/jailer /usr/local/bin/
USER 0:0
EOF
  docker pull -q "$POSTGRES_IMAGE" >/dev/null
  docker tag "$POSTGRES_IMAGE" postgres:probe
  docker save -o bin/images.tar safepit:probe safepit-node:probe postgres:probe
fi
cp "$ROOT/deploy/k3s/gateway.yaml" "$ROOT/deploy/k3s/node.yaml" bin/
(cd "$ROOT" && CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -o scripts/k3s-probe/bin/ ./cmd/sp ./scripts/agent-probe/upstream)

cleanup() { docker rm -f "$PREFIX-run" "$PREFIX-s3" >/dev/null 2>&1 || true; }
trap cleanup EXIT
cleanup
S3_KEY="$(openssl rand -hex 16)"
MINIO_ROOT_PASSWORD="$S3_KEY" docker run -d --name "$PREFIX-s3" --cpus 1 --cpu-shares 256 \
  -e MINIO_ROOT_USER=probe -e MINIO_ROOT_PASSWORD "$MINIO_IMAGE" server /tmp/data >/dev/null
# In the network of MinIO: for the machine that is its gateway, 10.0.2.2.
docker run --rm --name "$PREFIX-run" --network "container:$PREFIX-s3" --cpus "$CPUS" --cpu-shares 256 --memory 6g \
  -v "$PWD:/probe:ro" -v "$ROOT/scripts/docker-probe/boot.sh:/boot.sh:ro" \
  --mount "type=image,source=$PREFIX-base:arm64,target=/template" \
  -e CPUS="$CPUS" -e MEM="${MEM:-5120}" -e CASES="${DEBUG:+debug}" -e TESTS="$S3_KEY" -e TEMPLATE=base -e ROOTFS_SIZE=2G \
  "$PREFIX-vm" bash -c "bash /boot.sh 2>&1 | stdbuf -o0 tr -d '\r'" | tee bin/log
grep -q '^PROBE OK' bin/log
