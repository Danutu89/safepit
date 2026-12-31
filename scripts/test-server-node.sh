#!/bin/sh
# A node made with one command, on a machine with systemd and KVM: node-install.sh
# as its user runs it, on Firecracker with its jailer, against a gateway and an S3
# server (MinIO, in Docker) of the test on the same machine. A machine that fails
# the entry test stays closed; one that passes opens, runs a sandbox, and is open
# again after its service was restarted. A reboot can't be tested in here.
#
# It installs into /usr/local, /etc/safepit and /etc/systemd/system, so it is for a
# machine made for the test. A Safepit server that is there waits meanwhile.
#
# Usage: sh scripts/test-server-node.sh <the directory made by "make selfhost">
# FULL_ARGS: more flags for the test that has to pass, for a slow machine.

set -eu

bundle=$(cd "$1" && pwd)
case "$(uname -m)" in x86_64) arch=amd64 ;; *) arch=arm64 ;; esac
new=$bundle/safepit-linux-$arch
port=18090
url=http://127.0.0.1:$port
s3=http://127.0.0.1:19000
minio=safepit-node-test-minio
image=cgr.dev/chainguard/minio@sha256:e234321fd3abff7fb968b0674056e883b702aa1ad93a0d4d795cb6c21fa46407
gateway=safepit-node-test-gateway
units=/etc/systemd/system
dir=$(mktemp -d)

[ "$(id -u)" = 0 ] || root=sudo
as_root() { ${root:-} "$@"; }
fail() {
  echo "FAIL: $*" >&2
  as_root journalctl -u safepit-node -u "$gateway" -n 80 --no-pager >&2 || true
  exit 1
}
[ ! -e /var/lib/safepit-node ] || [ -z "$(as_root ls -A /var/lib/safepit-node)" ] || fail "this machine is a node already"

was=""
server=""
[ ! -e /usr/local/bin/sp ] || was=$(readlink -f /usr/local/bin/sp)
finish() {
  rc=$?
  as_root systemctl stop safepit-node > /dev/null 2>&1 || true
  as_root "$new" node stop-sandboxes --data-dir /var/lib/safepit-node > /dev/null 2>&1 || true
  as_root systemctl disable --now safepit-node 'var-lib-safepit\x2dnode.mount' > /dev/null 2>&1 || true
  as_root systemctl stop "$gateway" > /dev/null 2>&1 || true
  docker rm -f "$minio" > /dev/null 2>&1 || true
  as_root rm -rf "${units:?}/safepit-node.service" "${units:?}/safepit-node.service.d" "${units:?}/var-lib-safepit\\x2dnode.mount" \
    /var/lib/safepit-node /var/lib/safepit-node.xfs /etc/safepit/node.env "${dir:?}/gateway"
  if [ -n "$server" ]; then
    as_root mv "$dir/safepit-server.service" "$units/"
    as_root ln -sfn "$was" /usr/local/bin/sp
  fi
  as_root systemctl daemon-reload
  [ -z "$server" ] || as_root systemctl start safepit-server
  rm -rf "${dir:?}"
  exit "$rc"
}
trap finish EXIT
trap 'exit 130' HUP INT TERM
if [ -f "$units/safepit-server.service" ]; then
  # The script refuses a machine with a server: that runs sandboxes itself.
  as_root systemctl stop safepit-server
  as_root mv "$units/safepit-server.service" "$dir/"
  as_root systemctl daemon-reload
  server=yes
fi

random() { od -An -N16 -tx1 /dev/urandom | tr -d ' \n'; }
AWS_ACCESS_KEY_ID=node-test
AWS_SECRET_ACCESS_KEY=$(random)
MINIO_ROOT_USER=$AWS_ACCESS_KEY_ID MINIO_ROOT_PASSWORD=$AWS_SECRET_ACCESS_KEY \
  docker run -d --name "$minio" -p 127.0.0.1:19000:9000 -e MINIO_ROOT_USER -e MINIO_ROOT_PASSWORD "$image" server /tmp/data > /dev/null
curl -fsS --retry 30 --retry-all-errors --retry-delay 1 "$s3/minio/health/live"
printf 'user = "%s:%s"\n' "$AWS_ACCESS_KEY_ID" "$AWS_SECRET_ACCESS_KEY" |
  curl -fsS -K - --aws-sigv4 aws:amz:us-east-1:s3 -X PUT "$s3/safepit-node" > /dev/null || fail "no bucket"

as_root mkdir -m 0700 "$dir/gateway"
as_root systemd-run --quiet --unit="$gateway" --setenv=HOME=/root \
  "$new" server --role=gateway --data-dir="$dir/gateway" --listen="127.0.0.1:$port" --domain=localhost
i=0
until curl -fsS "$url/healthz" > /dev/null 2>&1; do
  i=$((i + 1))
  [ $i -lt 100 ] || fail "the gateway doesn't answer"
  sleep 0.2
done
as_root "$new" key create --data-dir "$dir/gateway" --name test > "$dir/key"
SAFEPIT_API_KEY=$(grep -o 'sp_[A-Za-z0-9_-]*' "$dir/key" | tail -n 1)
export SAFEPIT_API_KEY SAFEPIT_URL=$url
as_root "$new" token create --data-dir "$dir/gateway" --max-uses 1 > "$dir/token"
sed -n 's/^token: *//p' "$dir/token" > "$dir/join-token"
[ -s "$dir/join-token" ] || fail "no join token"

# state: of the only node.
state() { as_root "$new" node ls --data-dir "$dir/gateway" | grep -oE '(ready|closed|cordoned|offline)' | head -n 1; }
is_state() {
  i=0
  until [ "$(state)" = "$1" ]; do
    i=$((i + 1))
    [ $i -lt 60 ] || fail "$2: the node is '$(state)', not $1"
    sleep 1
  done
}
install_node() {
  AWS_ACCESS_KEY_ID=$AWS_ACCESS_KEY_ID AWS_SECRET_ACCESS_KEY=$AWS_SECRET_ACCESS_KEY \
    sh "$bundle/node-install.sh" --from "$bundle" --join-token-file "$dir/join-token" --id node-test \
    --snapshots "s3://safepit-node/test?endpoint=$s3&region=us-east-1" "$@" "$url"
}

# No machine has a disk like that.
if install_node --check-args "--sandboxes=2 --min-disk=100000000"; then fail "a slow disk passed the test"; fi
is_state closed "after a test that failed"
if id=$("$new" create --template base --timeout 5m 2> "$dir/err"); then fail "a closed node took sandbox $id"; fi
echo "a node that failed its test: closed"

# Again, and without a token: the one there was can't be used twice.
: > "$dir/join-token"
# node-install.sh takes --check-args only with a value.
if [ -n "${FULL_ARGS:-}" ]; then set -- --check-args "$FULL_ARGS"; else set --; fi
install_node "$@" || fail "the entry test"
is_state ready "after the test"
as_root grep -q -- '--entry-check=full' /etc/safepit/node.env || fail "it was not the full test"
[ "$(as_root sed -n 's/^SAFEPIT_RUNTIME=//p' /etc/safepit/node.env)" = firecracker ] || fail "not Firecracker"
if as_root ls /var/lib/safepit-node/check 2> /dev/null; then fail "the test left its sandboxes behind"; fi

id=$("$new" create --template base --timeout 10m) || fail "no sandbox on the node"
[ "$("$new" exec "$id" -- echo works)" = works ] || fail "exec"
as_root systemctl restart safepit-node
i=0
until "$new" exec "$id" -- true > /dev/null 2>&1; do
  i=$((i + 1))
  [ $i -lt 100 ] || fail "the sandbox does not answer after a restart of the node"
  sleep 0.5
done
is_state ready "after a restart"
"$new" rm "$id" > /dev/null
id=$("$new" create --template base --timeout 10m) || fail "no new sandbox after a restart"
"$new" rm "$id" > /dev/null
systemctl is-enabled --quiet safepit-node || fail "the node does not start with the machine"

as_root sh "$bundle/node-install.sh" --uninstall
[ ! -e "$units/safepit-node.service" ] || fail "uninstall left the unit"
if systemctl is-active --quiet safepit-node; then fail "uninstall left the node running"; fi
if grep -q ' /var/lib/safepit-node ' /proc/mounts; then fail "uninstall left the volume mounted"; fi
echo "a node with one command: OK"
