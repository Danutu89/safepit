#!/bin/sh
# Runs the server image the way deploy/k3s/gateway.yaml does (not root, read-only,
# no capabilities) and asks it for its version and its health.
#
# Usage: sh scripts/test-image.sh <image> <version>
# Needs a running Docker engine. The one container is named sp-f4d-image-*, is
# removed on exit, and its port is open only on 127.0.0.1.

set -eu

[ $# -eq 2 ] || { echo "usage: sh scripts/test-image.sh <image> <version>" >&2; exit 2; }
IMAGE=$1
VERSION=$2
NAME="sp-f4d-image-$$"

fail() {
  echo "test-image: $*" >&2
  docker logs "$NAME" 2>&1 | sed 's/sp_[A-Za-z0-9_]*/sp_…/g' | tail -n 20 >&2 || true
  exit 1
}
trap 'docker rm -f "$NAME" >/dev/null 2>&1 || true' EXIT
trap 'exit 130' HUP INT TERM

label() {
  docker image inspect --format "{{index .Config.Labels \"org.opencontainers.image.$1\"}}" "$IMAGE"
}
[ "$(label version)" = "$VERSION" ] || fail "the version label is $(label version)"
[ "$(label source)" = https://github.com/Danutu89/safepit ] || fail "the source label is $(label source)"
[ "$(label licenses)" = Apache-2.0 ] || fail "the licenses label is $(label licenses)"
user=$(docker image inspect --format '{{.Config.User}}' "$IMAGE")
[ "$user" = 65532:65532 ] || fail "the image runs as $user"

docker run -d --name "$NAME" --cpus 2 --memory 512m \
  --read-only --cap-drop ALL --security-opt no-new-privileges \
  --tmpfs /var/lib/safepit:uid=65532,gid=65532,mode=0700 -p 127.0.0.1::8080 \
  "$IMAGE" server --role=gateway --store=memory --listen=:8080 --data-dir=/var/lib/safepit >/dev/null

# sp is in PATH: gateway.yaml has a kubectl exec for a new key.
got=$(docker exec "$NAME" sp version)
[ "$got" = "safepit $VERSION" ] || fail "expected safepit $VERSION, the image says: $got"

address=$(docker port "$NAME" 8080/tcp | head -n 1)
tries=0
until health=$(curl -fsS --noproxy '*' "http://$address/healthz" 2>/dev/null); do
  tries=$((tries + 1))
  [ "$tries" -le 100 ] || fail "no answer on /healthz"
  sleep 0.2
done
case "$health" in
  *"\"version\":\"$VERSION\""*) ;;
  *) fail "/healthz says $health" ;;
esac
echo "ok $IMAGE: $got, $health"
