#!/usr/bin/env bash
# Docker-based verification for the installer, systemd units, Go tests and
# the Postgres store suite.
#
# Rules for containers: every container and network is named sp-f4d-*,
# removed on exit; nothing runs --privileged; the Docker socket is never
# mounted; no port is published. Exits with a clear message when no Docker
# engine is running. The checks run in parallel, each with a CPU limit; every
# one runs to the end and prints its whole output when it is done.
#
# Override images with SAFEPIT_TEST_GO_IMAGE, SAFEPIT_TEST_POSTGRES_IMAGE,
# SAFEPIT_TEST_UBUNTU_IMAGE, SAFEPIT_TEST_ALPINE_IMAGE if needed.

set -euo pipefail

ROOT=$(cd "$(dirname "$0")/.." && pwd)
cd "$ROOT"

if ! command -v docker >/dev/null 2>&1; then
  echo "SKIP: docker is not installed; cannot run the container checks" >&2
  exit 0
fi
if ! docker info >/dev/null 2>&1; then
  echo "SKIP: the Docker engine is not running; start Docker/OrbStack and re-run $0" >&2
  exit 0
fi

GO_IMAGE="${SAFEPIT_TEST_GO_IMAGE:-golang:1.24-bookworm}"
POSTGRES_IMAGE="${SAFEPIT_TEST_POSTGRES_IMAGE:-postgres:17-alpine}"
UBUNTU_IMAGE="${SAFEPIT_TEST_UBUNTU_IMAGE:-ubuntu:24.04}"
ALPINE_IMAGE="${SAFEPIT_TEST_ALPINE_IMAGE:-alpine:3.20}"

RUN_ID="sp-f4d-$(date +%Y%m%d%H%M%S)-$$"
NET="${RUN_ID}-net"
# The throwaway database has one password, for the server and for the tests.
PG_LOGIN="pg-$$"
LOGS=$(mktemp -d)
FAILED=0

cleanup() {
  local ids
  # The checks run in the background: stop them first, so that none starts a
  # container after the list is read.
  # shellcheck disable=SC2046 # one pid per word
  kill $(jobs -p) 2>/dev/null || true
  wait 2>/dev/null || true
  ids=$(docker ps -aq --filter "name=^/?${RUN_ID}-" || true)
  # shellcheck disable=SC2086 # one id per word
  [ -z "$ids" ] || docker rm -fv $ids >/dev/null 2>&1 || true
  docker network rm "$NET" >/dev/null 2>&1 || true
  rm -rf "$LOGS"
}
trap cleanup EXIT
trap 'exit 130' HUP INT TERM

run_named() {
  local name=$1 cpus=$2
  shift 2
  # --init: the tests kill process groups and need a PID 1 that reaps orphans.
  docker run --rm --init --name "$RUN_ID-$name" --cpus "$cpus" -v "$ROOT:/src:ro" "$@"
}

case "$(uname -m)" in
  x86_64|amd64) ARCH=amd64 ;;
  arm64|aarch64) ARCH=arm64 ;;
  *)
    echo "error: unsupported host architecture $(uname -m)" >&2
    exit 1
    ;;
esac

# Always rebuilt: a dist/ left by an older checkout would be verified instead.
echo "==> building release binaries"
make release >/dev/null

# As root, then as an ordinary user: only that run goes through sudo.
INSTALLER_CMD='
sh /src/scripts/test-install.sh
sh /src/scripts/test-install-cli.sh
sh /src/scripts/test-selfhost.sh
adduser --disabled-password --gecos "" tester >/dev/null 2>&1 || adduser -D tester
su tester -c "TMPDIR=/tmp sh /src/scripts/test-install.sh"
su tester -c "TMPDIR=/tmp sh /src/scripts/test-install-cli.sh"
su tester -c "TMPDIR=/tmp sh /src/scripts/test-selfhost.sh"
'
APT_CMD='set -eu
export DEBIAN_FRONTEND=noninteractive
apt-get update -qq
apt-get install -y -qq --no-install-recommends python3 curl wget openssl ca-certificates adduser bzip2 perl >/dev/null 2>&1
'

check_debian() { # sh = dash
  run_named debian 2 debian:bookworm-slim sh -c "$APT_CMD$INSTALLER_CMD"
}

check_ubuntu() { # sh = dash
  run_named ubuntu 2 "$UBUNTU_IMAGE" sh -c "$APT_CMD$INSTALLER_CMD"
}

check_alpine() { # no systemd; sh = busybox ash
  run_named alpine 2 "$ALPINE_IMAGE" \
    sh -c "set -eu; apk add --no-cache python3 curl openssl >/dev/null; $INSTALLER_CMD"
}

# shellcheck disable=SC2016 # expanded inside the container, not on the host
VERIFY_CMD='
set -eu
mkdir -p /etc/safepit /usr/local/bin
: > /etc/safepit/server.env
: > /etc/safepit/node.env
: > /etc/safepit/gateway.env
cp "/src/dist/safepit-linux-$SAFEPIT_ARCH" /usr/local/bin/sp
chmod 0755 /usr/local/bin/sp
for unit in /src/deploy/systemd/*.service; do
  echo "verify $unit"
  systemd-analyze verify "$unit"
done
'

check_units() {
  run_named units 1 -e SAFEPIT_ARCH="$ARCH" debian:bookworm-slim \
    sh -c 'set -eu; apt-get update -qq; apt-get install -y -qq --no-install-recommends systemd >/dev/null 2>&1; '"$VERIFY_CMD"
}

check_go() {
  run_named go 3 -w /src -e CGO_ENABLED=1 "$GO_IMAGE" go test -count=1 -race ./...
}

check_postgres() {
  local ready=0
  docker network create "$NET" >/dev/null || return 1
  docker run -d --name "${RUN_ID}-pg" --cpus 2 --network "$NET" --network-alias safepit-pg \
    -e POSTGRES_USER=safepit -e POSTGRES_PASSWORD="$PG_LOGIN" -e POSTGRES_DB=safepit \
    "$POSTGRES_IMAGE" >/dev/null || return 1
  for _ in $(seq 1 60); do
    # Over TCP: the socket also answers while the image is still initialising.
    if docker exec "${RUN_ID}-pg" pg_isready -h 127.0.0.1 -U safepit -d safepit >/dev/null 2>&1; then
      ready=1
      break
    fi
    sleep 1
  done
  if [ "$ready" -ne 1 ]; then
    echo "error: Postgres container did not become ready" >&2
    docker logs "${RUN_ID}-pg" >&2 || true
    return 1
  fi
  run_named pgtest 2 -w /src --network "$NET" -e CGO_ENABLED=1 \
    -e SAFEPIT_TEST_POSTGRES_DSN="postgres://safepit:$PG_LOGIN@safepit-pg:5432/safepit?sslmode=disable" \
    "$GO_IMAGE" go test -count=1 ./internal/store/...
}

CHECKS="debian ubuntu alpine units go postgres"
for c in $CHECKS; do
  echo "==> $c: started"
  (
    rc=0
    "check_$c" >"$LOGS/$c.log" 2>&1 || rc=$?
    echo "$rc" >"$LOGS/$c.rc"
  ) &
done
wait
for c in $CHECKS; do
  echo "==> $c"
  cat "$LOGS/$c.log"
  if [ "$(cat "$LOGS/$c.rc" 2>/dev/null)" != 0 ]; then
    echo "error: $c failed" >&2
    FAILED=1
  fi
done

if [ "$FAILED" -ne 0 ]; then
  echo "some Docker checks failed" >&2
  exit 1
fi
echo "all Docker checks passed"
