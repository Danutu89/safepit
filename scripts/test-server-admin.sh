#!/bin/sh
# The admin API on real Firecracker: a command that ends with its sandbox, one
# that waits for a free place, a suspension, what is counted, and the events of
# it all (admin-probe/scenario.py), the guards of an owner
# (admin-probe/guards.py) and the CPUs that owners share (admin-probe/cpu.py),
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
back() {
  code=$?
  trap - EXIT
  if [ "$code" != 0 ]; then sudo journalctl -u safepit-server -n 60 --no-pager >&2 || true; fi
  id=$(sed -n 's/^id: //p' "$OUT/token" 2>/dev/null || true)
  if [ -n "$id" ]; then admin revoke "$id" > /dev/null || code=1; fi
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
serve --shared-cpu=busy=100,very-busy=100,constant-after=20s,constant-for=30m
probe cpu constant
serve
probe cpu upgraded
serve --shared-cpu=busy=0,spare=100,busy-after=15s,busy-for=40s
probe cpu busy
