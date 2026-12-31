#!/bin/sh
# The admin API on real Firecracker: a command that ends with its sandbox, one
# that waits for a free place, a suspension, what is counted, and the events of
# it all (admin-probe/scenario.py), the guards of an owner
# (admin-probe/guards.py), how fast data leaves a sandbox
# (admin-probe/traffic.py), a second node that belongs to one owner
# (admin-probe/own_node.py) and the CPUs that owners share (admin-probe/cpu.py),
# on the machine that selfhost.sh installed.
# scripts/test-server-ssh.sh runs it.
#
# It restarts safepit-server with an admin address and back, so it is for a
# machine made for the test (CI).
#
# Usage: sh scripts/test-server-admin.sh
set -eu

[ -n "${CI:-}" ] || { echo "it restarts the server of this machine: set CI=1 if that is fine" >&2; exit 2; }
ENVFILE=/etc/safepit/server.env
ADMIN=127.0.0.1:8099
OUT=$(mktemp -d)
sudo cp -p "$ENVFILE" "$OUT/server.env"
data=$(sudo sed -n 's/^SAFEPIT_DATA_DIR=//p' "$ENVFILE" | tail -n 1)
listen=$(sudo sed -n 's/^SAFEPIT_LISTEN=//p' "$ENVFILE" | tail -n 1)
admin() { sudo /usr/local/bin/sp admin "$@" --data-dir "${data:-/var/lib/safepit}"; }

restart() {
  sudo systemctl restart safepit-server
  n=0
  until curl -fsS -o /dev/null "http://$listen/healthz" 2>/dev/null; do
    n=$((n + 1)); [ "$n" -lt 120 ] || { echo "FAIL: the server did not come back" >&2; return 1; }
    sleep 0.5
  done
}
OWN=${data:-/var/lib/safepit}/own-node # on its disk, so that the copies cost nothing
own_node_gone() { # with the status of the test so far
  if [ "$1" != 0 ]; then sudo journalctl -u safepit-own-node -n 60 --no-pager >&2 || true; fi
  sudo systemctl stop safepit-own-node 2>/dev/null || true
  sudo rm -rf "$OWN"
}
back() {
  code=$?
  trap - EXIT
  if [ "$code" != 0 ]; then sudo journalctl -u safepit-server -n 60 --no-pager >&2 || true; fi
  own_node_gone "$code"
  id=$(sed -n 's/^id: //p' "$OUT/token" 2>/dev/null || true)
  if [ -n "$id" ]; then admin revoke "$id" > /dev/null || code=1; fi
  sudo ip netns pids sp-sink 2>/dev/null | xargs -r sudo kill || true
  sudo ip netns del sp-sink 2>/dev/null || true # and with it both ends of the link
  sudo cp -p "$OUT/server.env" "$ENVFILE"
  restart || code=1
  sudo rm -rf "$OUT"
  exit "$code"
}
trap back EXIT

serve() { # with these flags too
  sudo sed "s|^SAFEPIT_EXTRA_ARGS=\(.*\)\$|SAFEPIT_EXTRA_ARGS=\1 --admin-listen=$ADMIN${1:+ $1}|" "$OUT/server.env" | sudo tee "$ENVFILE" > /dev/null
  sudo grep -q "^SAFEPIT_EXTRA_ARGS=.*--admin-listen=$ADMIN${1:+ $1}\$" "$ENVFILE" || { echo "FAIL: $ENVFILE has no SAFEPIT_EXTRA_ARGS" >&2; exit 1; }
  restart
}
probe() {
  name=$1; shift
  SAFEPIT_ADMIN_TOKEN=$(sed -n 's/^token: //p' "$OUT/token") python3 "$(dirname "$0")/admin-probe/$name.py" "http://$ADMIN" "$@"
}

(umask 077 && admin create --name probe > "$OUT/token" 2> /dev/null)
serve
probe scenario
probe guards

# Something to send to that isn't an address of this machine, which the proxy refuses.
sudo ip netns add sp-sink
sudo ip link add sp-sink0 type veth peer name sp-sink1 netns sp-sink
sudo ip addr add 10.213.77.1/30 dev sp-sink0
sudo ip link set sp-sink0 up
sudo ip netns exec sp-sink ip addr add 10.213.77.2/30 dev sp-sink1
sudo ip netns exec sp-sink ip link set sp-sink1 up
sudo ip netns exec sp-sink python3 "$(dirname "$0")/admin-probe/traffic.py" sink 10.213.77.2:8000 &
curl -fsS --retry 20 --retry-connrefused --retry-delay 1 -o /dev/null http://10.213.77.2:8000/1
probe traffic 10.213.77.2:8000

# A customer's machine: a node with nothing of the server but its address and the
# token. Whatever got there is on its disk.
owner="byon-$(date +%s)"
sudo mkdir -p "$OWN/templates"
sudo cp -a --reflink=auto "${data:-/var/lib/safepit}/vmlinux" "$OWN/"
sudo cp -a --reflink=auto "${data:-/var/lib/safepit}/templates/." "$OWN/templates/"
(umask 077 && printf 'SAFEPIT_JOIN_TOKEN=%s\n' "$(probe own_node token "$owner")" > "$OUT/own.env")
sudo systemd-run --quiet --unit=safepit-own-node -p Delegate=yes -p EnvironmentFile="$OUT/own.env" -E "PATH=$PATH:/usr/local/bin" \
  /usr/local/bin/sp join --runtime=firecracker --no-template-snapshots --id=own1 --data-dir="$OWN" "http://$listen"
probe own_node check "$owner" own1 | tee "$OUT/own"
grep -q '^others ' "$OUT/own"
for id in $(sed -n 's/^own //p' "$OUT/own"); do
  sudo find "$OWN" -name "*$id*" | grep -q . || { echo "FAIL: $id is not on the disk of its owner's node" >&2; exit 1; }
done
for id in $(sed -n 's/^others //p' "$OUT/own"); do
  if sudo find "$OWN" -name "*$id*" | grep . || sudo journalctl -u safepit-own-node --no-pager | grep -F "$id"; then
    echo "FAIL: $id got to the node of another owner" >&2; exit 1
  fi
done
probe own_node clean "$owner"
echo "the node of an owner: OK"
own_node_gone 0

serve --shared-cpu=busy=100,very-busy=100,constant-after=20s,constant-for=30m
probe cpu constant
serve
probe cpu upgraded
serve --shared-cpu=busy=0,spare=100,busy-after=15s,busy-for=40s
probe cpu busy
