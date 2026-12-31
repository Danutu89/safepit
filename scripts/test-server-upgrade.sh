#!/bin/sh
# sp server upgrade on a machine set up by selfhost.sh with Firecracker and its
# jailer: to another version and back while clients call, and from the last release
# that couldn't hand over, which takes a restart. No call may fail during a
# handover, and every VM stays, with its processes. Called by test-server-ssh.sh,
# without any sandboxes left.
#
# Usage: sh scripts/test-server-upgrade.sh <the directory made by "make selfhost">

set -eu

# The last release from before handovers.
OLD=v0.1.0-rc11

one=$(cd "$1" && pwd)
case "$(uname -m)" in x86_64) arch=amd64 ;; *) arch=arm64 ;; esac
new=$one/safepit-linux-$arch
dir=$(mktemp -d)
stream=""
ids=""
fail() { echo "FAIL: $*" >&2; sudo journalctl -u safepit-server -n 100 --no-pager >&2 || true; exit 1; }
sp() { "$HOME/.safepit/bin/sp" "$@"; }
finish() {
  touch "$dir/stop"
  [ -z "$stream" ] || kill "$stream" 2> /dev/null || true
  wait
  for id in $ids; do sp rm "$id" > /dev/null 2>&1 || true; done
  rm -rf "$dir"
}
trap finish EXIT

main() { systemctl show -p MainPID --value safepit-server; }
vmm() {
  for p in $(pgrep -f -- "--id $1 " || true); do
    [ "$(cat "/proc/$p/comm" 2>/dev/null)" = firecracker ] && echo "$p"
  done | head -n 1
}
# runs <version>: that is what serves, and what /usr/local/bin/sp is.
runs() {
  got=$(curl -fsS -m 10 http://localhost:8080/healthz | sed -n 's/.*"version":"\([^"]*\)".*/\1/p')
  [ "$got" = "$1" ] || fail "/healthz says $got, not $1"
  [ "$(/usr/local/bin/sp version | awk '{print $2; exit}')" = "$1" ] || fail "/usr/local/bin/sp is not $1"
}

# This commit under the name of the next version.
v1=$("$new" version | awk '{print $2; exit}')
core=${v1%%-*}
v2=${core%.*}.$((${core##*.} + 1))
mkdir "$dir/next" "$dir/old"
CGO_ENABLED=0 GOOS=linux GOARCH=$arch go build -trimpath \
  -ldflags "-s -w -X github.com/Danutu89/safepit/internal/version.Version=$v2" -o "$dir/next/safepit-linux-$arch" ./cmd/sp
cp deploy/systemd/*.service "$dir/next/"
(cd "$dir/next" && sha256sum -- * > "$dir/sums" && mv "$dir/sums" SHA256SUMS)

running=$(sp create --template base --timeout 20m) || fail "sp create"
ids=$running
paused=$(sp create --template base --timeout 20m) || fail "sp create"
ids="$ids $paused"
sp pause "$paused" > /dev/null
running_vmm=$(vmm "$running")
paused_vmm=$(vmm "$paused")
[ -n "$running_vmm" ] && [ -n "$paused_vmm" ] || fail "no VMM found: $running_vmm $paused_vmm"

# client <name> <command...>: calls it until the end, and counts.
client() {
  name=$1
  shift
  (
    n=0
    while [ ! -e "$dir/stop" ]; do
      "$@" > "$dir/$name.out" 2>&1 || echo "call $n: $(cat "$dir/$name.out")" >> "$dir/failed.$name"
      n=$((n + 1))
    done
    echo "$n" > "$dir/calls.$name"
  ) &
}
create_one() { made=$(sp create --template base --timeout 5m) && sp exec "$made" -- true && sp rm "$made"; }
client list sp ls
client exec sp exec "$running" -- true
client create create_one
sp exec "$running" -- sh -c 'i=0; while [ ! -e /tmp/go ]; do i=$((i+1)); echo $i; sleep 0.1; done; echo end' > "$dir/stream" 2>&1 &
stream=$!
until [ -s "$dir/stream" ]; do sleep 0.1; done

# upgrade <version> <arguments...>, by a handover.
upgrade() {
  want=$1
  shift
  before=$(main)
  sudo /usr/local/bin/sp server upgrade "$@" > "$dir/upgrade" 2>&1 || fail "to $want: $(cat "$dir/upgrade")"
  cat "$dir/upgrade"
  grep -q "handed over" "$dir/upgrade" || fail "to $want: not by a handover"
  runs "$want"
  [ "$(main)" != "$before" ] || fail "to $want: the main process is still $before"
  [ "$(vmm "$running")" = "$running_vmm" ] || fail "to $want: the running sandbox has another VMM"
  [ "$(vmm "$paused")" = "$paused_vmm" ] || fail "to $want: the paused sandbox has another VMM"
}
sudo /usr/local/bin/sp server upgrade --check --from "$dir/next" | grep -q "hand over" || fail "--check does not say that it hands over"
runs "$v1"
upgrade "$v2" --from "$dir/next"
upgrade "$v1" --to-previous
sudo /usr/local/bin/sp server status --all | tee "$dir/all"
grep -q "everything runs $v1" "$dir/all" || fail "sp server status --all does not say that everything runs $v1"

sp exec "$running" -- touch /tmp/go
i=0
until [ "$(tail -n 1 "$dir/stream")" = end ]; do
  i=$((i + 1))
  [ $i -lt 100 ] || fail "what was open was cut: $(tail -n 2 "$dir/stream")"
  sleep 0.1
done
[ "$(grep -c '^[0-9]' "$dir/stream")" = "$(grep '^[0-9]' "$dir/stream" | tail -n 1)" ] || fail "the stream lost output"
touch "$dir/stop"
wait
stream=""
for name in list exec create; do
  echo "$name: $(cat "$dir/calls.$name") calls"
  [ "$(cat "$dir/calls.$name")" -gt 2 ] || fail "$name: too few calls to tell"
  [ ! -s "$dir/failed.$name" ] || fail "$name: $(cat "$dir/failed.$name")"
done
for id in $ids; do sp rm "$id" > /dev/null; done
ids=""

# From the last release that can't hand over. Going back to it is only for this
# test: it may not know what is in the record of a sandbox of today.
for f in "safepit-linux-$arch" SHA256SUMS safepit-server.service; do
  curl -fsSL --retry 5 --retry-all-errors -o "$dir/old/$f" "https://github.com/Danutu89/safepit/releases/download/$OLD/$f"
done
if sudo /usr/local/bin/sp server upgrade --from "$dir/old" < /dev/null > "$dir/upgrade" 2>&1; then
  fail "a restart without a question: $(cat "$dir/upgrade")"
fi
runs "$v1"
sudo /usr/local/bin/sp server upgrade --from "$dir/old" --yes || fail "back to $OLD"
runs "${OLD#v}"
running=$(sp create --template base --timeout 20m) || fail "sp create on $OLD"
ids=$running
paused=$(sp create --template base --timeout 20m) || fail "sp create on $OLD"
ids="$ids $paused"
sp exec "$running" -- sh -c 'echo kept > /root/note; nohup sleep 4545 < /dev/null > /dev/null 2>&1 &'
sp pause "$paused" > /dev/null
running_vmm=$(vmm "$running")
paused_vmm=$(vmm "$paused")
[ -n "$running_vmm" ] && [ -n "$paused_vmm" ] || fail "no VMM found on $OLD: $running_vmm $paused_vmm"
# It has no sp server upgrade: the new one is run from where it is.
sudo "$new" server upgrade --from "$one" --yes > "$dir/upgrade" 2>&1 || fail "from $OLD: $(cat "$dir/upgrade")"
cat "$dir/upgrade"
grep -q "restarted" "$dir/upgrade" || fail "from $OLD: not by a restart"
runs "$v1"
[ "$(vmm "$running")" = "$running_vmm" ] || fail "from $OLD: the running sandbox has another VMM"
[ "$(vmm "$paused")" = "$paused_vmm" ] || fail "from $OLD: the paused sandbox has another VMM"
[ "$(sp exec "$running" -- cat /root/note)" = kept ] || fail "from $OLD: the file is gone"
sp exec "$running" -- pgrep -x -f "sleep 4545" > /dev/null || fail "from $OLD: the background process is gone"
sp resume "$paused" > /dev/null
sp exec "$paused" -- true || fail "from $OLD: the paused sandbox does not resume"

# From here on without a restart.
before=$(main)
sudo systemctl reload safepit-server || fail "a reload after the upgrade from $OLD"
[ "$(main)" != "$before" ] || fail "the reload started no new process"
[ "$(vmm "$running")" = "$running_vmm" ] || fail "after a reload the running sandbox has another VMM"

for id in $ids; do sp rm "$id" > /dev/null; done
ids=""

sh "$(dirname "$0")/test-server-ha.sh" "$one" "$dir/next" /var/lib/safepit
echo "upgrades: OK"
