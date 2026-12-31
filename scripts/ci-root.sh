#!/bin/sh
# Runs the Go tests that everywhere else are skipped: those that need root, an X
# server, userfaultfd, or the real gVisor. Fails when one of them is skipped here too.
# Real Firecracker is tested by scripts/test-server-perf.sh.
#
# It installs packages, mounts, and starts containers as root, so it is for a machine
# made for the test (CI).
#
# Usage: sh scripts/ci-root.sh <base-rootfs.tar> [<directory for the coverage and the logs>]
#   The template: make rootfs FORMAT=tar

set -eu

[ -n "${CI:-}" ] || { echo "it changes this machine: set CI=1 if that is fine" >&2; exit 2; }
[ $# -ge 1 ] || { echo "usage: sh scripts/ci-root.sh <base-rootfs.tar> [<directory for the coverage>]" >&2; exit 2; }
ROOTFS=$1
COVER=${2:-}
WORK=$(mktemp -d)
trap 'sudo rm -rf "$WORK"' EXIT

sudo apt-get update -qq
sudo apt-get install -y -qq --no-install-recommends tigervnc-standalone-server xvfb zstd > /dev/null

# The gVisor that selfhost.sh installs, with its checksum.
pin() { sed -n "/^ *$(uname -m))\$/,/;;/p" scripts/selfhost.sh | sed -n "s/^ *$1=//p"; }
version=$(sed -n 's/^ *GV_VERSION=//p' scripts/selfhost.sh)
url=$(sed -n 's/^ *GV_URL=//p' scripts/selfhost.sh)
curl -fsSL --retry 3 -o "$WORK/gvisor.tar.zstd" "$url/$version/$(uname -m)/gvisor.tar.zstd"
echo "$(pin GV_SHA512_zstd)  $WORK/gvisor.tar.zstd" | sha512sum -c - > /dev/null
mkdir -p "$WORK/gvisor" "$WORK/templates/base/rootfs"
zstd -dc "$WORK/gvisor.tar.zstd" | tar -xf - -C "$WORK/gvisor"
sudo tar --numeric-owner -xpf "$ROOTFS" -C "$WORK/templates/base/rootfs"
sudo chmod 755 "$WORK" "$WORK/templates"

failed=""
for p in guest x11 e2e runtime node app; do
  # shellcheck disable=SC2046 # no word, or two
  go test -c $([ -z "$COVER" ] || echo -cover -coverpkg=./...) -o "$WORK/$p.test" "./internal/$p"
  only=""
  [ "$p" != e2e ] || only=Desktop
  [ "$p" != app ] || only=RealGVisor
  echo "== internal/$p"
  (cd "internal/$p" && sudo env "PATH=$WORK/gvisor:$PATH" "HOME=$HOME" SAFEPIT_TEST_GVISOR_TEMPLATES="$WORK/templates" \
    "$WORK/$p.test" -test.v -test.timeout 10m -test.run "$only" ${COVER:+-test.coverprofile="$WORK/$p.out"}) > "$WORK/$p.log" 2>&1 ||
    { # What the tests themselves say, without the log of the code: that is in the whole log.
      grep -vE '^=== (RUN|PAUSE|CONT)|^ *--- (PASS|SKIP)|^[0-9]{4}/[0-9/]+ [0-9:]+ ' "$WORK/$p.log" | tail -n 200
      grep -E '^ *--- FAIL|^panic' "$WORK/$p.log" || true
      failed="$failed $p"; }
  echo "$(grep -c '^--- PASS' "$WORK/$p.log" || true) tests passed"
  # Skipped tests would look like passed ones.
  must='RealGVisor|Transparent|Pager|LoadMemory|Desktop|PID1'
  [ "$p" != x11 ] || must=Test
  if grep -E -- "^ *--- SKIP: [^ ]*($must)" "$WORK/$p.log"; then
    failed="$failed $p(skipped)"
  fi
done
if [ -n "$COVER" ]; then
  mkdir -p "$COVER"
  for f in "$WORK"/*.out "$WORK"/*.log; do [ ! -f "$f" ] || cp "$f" "$COVER/"; done
fi
[ -z "$failed" ] || { echo "FAIL:$failed" >&2; exit 1; }
