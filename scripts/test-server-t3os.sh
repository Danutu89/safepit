#!/bin/sh
# The t3os template on a server that selfhost.sh installed on this machine: puts
# the image in its place, makes a sandbox with `sp code`, and uses it over SSH as
# T3 Code and an agent do. It writes to ~/.ssh and to the configuration of sp, so
# it is for a machine made for the test (CI).
#
# Usage: sh scripts/test-server-t3os.sh <t3os-rootfs-<arch>.ext4>

set -eu

[ -n "${CI:-}" ] || { echo "it changes ~/.ssh of this machine: set CI=1 if that is fine" >&2; exit 2; }
IMAGE=$1
HERE=$(cd "$(dirname "$0")" && pwd)

fail() { echo "FAIL: $*" >&2; exit 1; }

sudo install -D -m 0644 "$IMAGE" /var/lib/safepit/templates/t3os/rootfs.ext4
sudo systemctl restart safepit-server
for _ in $(seq 100); do curl -fsS http://127.0.0.1:8080/healthz >/dev/null 2>&1 && break; sleep 0.3; done
sudo cat /etc/safepit/api-key | sp login --url http://127.0.0.1:8080
sp ssh-config --install

# The gateway answers before its node is connected again after the restart:
# until then a create gets "no ready node", and nothing is made.
until_node() {
  err=$(mktemp)
  for _ in $(seq 60); do
    if out=$("$@" 2>"$err"); then rm -f "$err"; printf '%s\n' "$out"; return 0; fi
    grep -q 'no ready node' "$err" || break
    sleep 0.5
  done
  cat "$err" >&2; rm -f "$err"; return 1
}

id=$(until_node sp code --template t3os --timeout 20m --allow archive.ubuntu.com --allow security.ubuntu.com)
trap 'sp rm "$id" >/dev/null 2>&1 || true' EXIT
on() { ssh -o BatchMode=yes -o ConnectTimeout=10 -o StrictHostKeyChecking=accept-new "$id.safepit" "$@"; }

[ "$(on id -un)" = dev ] || fail "the SSH session is not dev's"
# Temporary files take disk, not memory: /tmp is no mount of its own.
[ "$(on 'findmnt -n -o FSTYPE /tmp; stat -f -c %T /tmp; stat -c %a /tmp' | tr '\n' ' ')" = "ext2/ext3 1777 " ] || fail "/tmp is not on the disk"
for a in claude codex opencode t3 gh uv; do
  got=$(on "sh -lc '$a --version'" 2>&1 | head -n 1) || fail "$a does not run: $got"
  echo "$a: $got"
done
[ "$(on sudo -n id -u)" = 0 ] || fail "sudo asks for a password"
on 'sudo apt-get update -qq && sudo apt-get install -y -qq sl' >/dev/null || fail "an agent can't install a package"
[ "$(on cat /proc/sys/fs/inotify/max_user_watches)" = 524288 ] || fail "the start hook did not run"

on 'exec bash -l -c "setsid -f t3 serve --host 127.0.0.1 --port 3773 --base-dir ~/.t3 > /tmp/t3.log 2>&1 < /dev/null"'
on 'for i in $(seq 100); do curl -fsS -o /dev/null http://127.0.0.1:3773/ 2>/dev/null && exit 0; sleep 0.3; done; cat /tmp/t3.log; exit 1' ||
  fail "the server of T3 Code does not answer"

sp cp "$HERE/ssh-probe/mcp.py" "$id:/tmp/mcp.py"
got=$(on 'python3 /tmp/mcp.py https://github.com/' | xargs) || fail "the desktop MCP server: $got"
[ "$got" = "True True image" ] || fail "the desktop MCP server: $got"
sp desktop "$id" | grep -q '^http' || fail "sp desktop"
if on 'curl -fsS -m 10 https://example.com' >/dev/null 2>&1; then
  fail "the sandbox reaches a host that is not on its list"
fi
echo "t3os: OK"
