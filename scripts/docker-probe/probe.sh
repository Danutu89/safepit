#!/usr/bin/env bash
# Checks Docker inside a sandbox on real Firecracker, on a machine without KVM:
# QEMU emulates an arm64 machine that has it, and `sp server` runs there with
# the jailer. Emulation is slow (a sandbox boots in 5 to 15 s), so this says
# what works and not how fast.
#
#   scripts/docker-probe/probe.sh                      # every case
#   CASES="start run" scripts/docker-probe/probe.sh
#   TEMPLATE=desktop CASES="disk user services desktop api" scripts/docker-probe/probe.sh
#   TEMPLATE=coding-agent CASES=agents scripts/docker-probe/probe.sh  # the coding CLIs, with fake providers
#   CASES=go scripts/docker-probe/probe.sh             # the Firecracker tests of internal/runtime
#   CASES=go TESTS=TemplateIsolation scripts/docker-probe/probe.sh
#   VMLINUX=/path/vmlinux scripts/docker-probe/probe.sh  # another guest kernel
#   TEMPLATE=coding-agent CASES=ssh scripts/docker-probe/probe.sh  # SSH as dev
#   TEMPLATE_IMAGE=… VM_IMAGE=… PREFIX=…    # other names for the images and container
#
# Needs Docker on arm64, Go, about 5 GB of memory and, for a while, twice the
# disk space of the template. The container has no privileges. Its sandboxes pull a small image from
# Docker Hub and packages from Alpine through the egress proxy. No real key.
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")"
ROOT="$(cd ../.. && pwd)"
P="${PREFIX:-sbx-cp-dock}-$$"
TEMPLATE="${TEMPLATE:-docker}"
TEMPLATE_IMAGE="${TEMPLATE_IMAGE:-safepit-$TEMPLATE:arm64}"
VM_IMAGE="${VM_IMAGE:-sbx-cp-fcvm}"

if [ -z "${SKIP_BUILD:-}" ]; then
  (cd "$ROOT" && make build-guest ARCH=arm64 >/dev/null &&
    docker build -q --build-arg GUEST_ARCH=arm64 -f "templates/$TEMPLATE/Dockerfile" -t "$TEMPLATE_IMAGE" . >/dev/null)
  docker build -q -t "$VM_IMAGE" . >/dev/null
fi
mkdir -p bin
cp ../desktop-probe/api.sh bin/
log="bin/$P.log"
(cd "$ROOT" && export CGO_ENABLED=0 GOOS=linux GOARCH=arm64 &&
  go build -trimpath -o scripts/docker-probe/bin/ ./cmd/sp ./scripts/agent-probe/upstream &&
  go test -c -o scripts/docker-probe/bin/runtime.test ./internal/runtime)

cleanup() { docker rm -f "$P" >/dev/null 2>&1 || true; }
trap cleanup EXIT
cleanup
kernel=()
if [ -n "${VMLINUX:-}" ]; then kernel=(-v "$VMLINUX:/vmlinux:ro"); fi
docker run --rm --name "$P" --cpus "${CPUS:-4}" --cpu-shares 256 --memory 5g \
  -v "$PWD:/probe:ro" "${kernel[@]+"${kernel[@]}"}" \
  --mount "type=image,source=$TEMPLATE_IMAGE,target=/template" \
  -e CPUS="${CPUS:-4}" -e MEM="${MEM:-4096}" -e CASES="${CASES:-}" -e TESTS="${TESTS:-RealFirecracker}" -e TEMPLATE="$TEMPLATE" "$VM_IMAGE" bash /probe/boot.sh 2>&1 | tr -d '\r' | tee "$log"
grep -q '^PROBE OK' "$log"
