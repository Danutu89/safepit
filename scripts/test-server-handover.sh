#!/bin/sh
# systemctl reload puts new processes in the place of the server, on a machine set
# up by selfhost.sh with Firecracker and its jailer. Clients notice nothing: not
# an SSH session, nor a command that runs, nor those that call the server, create
# sandboxes or go out to the internet. Called by test-server-ssh.sh with a sandbox
# of the coding-agent template, which reaches claude.ai and not example.com.
#
# Usage: sh scripts/test-server-handover.sh <sandbox id>

set -eu

id=$1
dir=$(mktemp -d)
fail() { echo "FAIL: $*" >&2; sudo journalctl -u safepit-server -n 100 --no-pager >&2 || true; exit 1; }
sp() { "$HOME/.safepit/bin/sp" "$@"; }
on() { ssh -o BatchMode=yes -o ConnectTimeout=10 "$id.safepit" "$@"; }
main() { systemctl show -p MainPID --value safepit-server; }
vmm() {
  for p in $(pgrep -f -- "--id $1 " || true); do
    [ "$(cat "/proc/$p/comm" 2>/dev/null)" = firecracker ] && echo "$p"
  done | head -n 1
}

paused=$(sp create --template base --timeout 20m) || fail "sp create"
streams=""
finish() {
  touch "$dir/stop"
  # Those of a run that failed would go on until the sandbox ends.
  # shellcheck disable=SC2086 # two words
  [ -z "$streams" ] || kill $streams 2> /dev/null || true
  wait
  sp rm "$paused" > /dev/null 2>&1 || true
  rm -rf "$dir"
}
trap finish EXIT
sp pause "$paused" > /dev/null || fail "pause $paused"
running_vmm=$(vmm "$id")
paused_vmm=$(vmm "$paused")
[ -n "$running_vmm" ] && [ -n "$paused_vmm" ] || fail "no VMM found: $running_vmm $paused_vmm"

# client <name> <command...>: calls it until the end, and counts.
client() {
  name=$1
  shift
  (
    n=0
    while [ ! -e "$dir/stop" ]; do
      "$@" > "$dir/$name.out" 2>&1 || { echo "call $n: $(cat "$dir/$name.out")" >> "$dir/failed.$name"; }
      n=$((n + 1))
    done
    echo "$n" > "$dir/calls.$name"
  ) &
}
create_one() { new=$(sp create --template base --timeout 5m) && sp exec "$new" -- true && sp rm "$new"; }
printf 'header = "Authorization: Bearer %s"\n' "$(sudo cat /etc/safepit/api-key)" > "$dir/curlrc"
chmod 0600 "$dir/curlrc"
client list curl -fsS -m 30 -K "$dir/curlrc" http://localhost:8080/v1/sandboxes
client exec sp exec "$id" -- true
client create create_one
client egress sp exec "$id" -- curl -sS -m 20 -o /dev/null https://claude.ai

# What is open the whole time.
count='i=0; while [ ! -e /tmp/handover-done ]; do i=$((i+1)); echo $i; sleep 0.1; done; echo end'
on 'rm -f /tmp/handover-done'
on "$count" > "$dir/ssh" 2> "$dir/ssh.err" &
streams=$!
sp exec "$id" -- sh -c "$count" > "$dir/stream" 2> "$dir/stream.err" &
streams="$streams $!"
until [ -s "$dir/ssh" ] && [ -s "$dir/stream" ]; do sleep 0.1; done

for round in 1 2; do
  before=$(main)
  since=$(date '+%Y-%m-%d %H:%M:%S')
  sudo systemctl reload safepit-server || fail "reload $round"
  after=$(main)
  [ "$before" != "$after" ] && [ "$after" != 0 ] || fail "reload $round: the main process is still $before"
  systemctl is-active --quiet safepit-server || fail "reload $round: the service is not active"
  sudo journalctl -u safepit-server --since "$since" --no-pager | grep "handed over to a new process" || fail "reload $round: no handover"
  [ "$(vmm "$id")" = "$running_vmm" ] || fail "reload $round: the running sandbox has another VMM"
  [ "$(vmm "$paused")" = "$paused_vmm" ] || fail "reload $round: the paused sandbox has another VMM"
  sleep 3
done
sudo /usr/local/bin/sp server status --data-dir /var/lib/safepit
sudo /usr/local/bin/sp server status --data-dir /var/lib/safepit | grep -q "before it:.*exec" || fail "the old processes don't have the command that runs"

on 'touch /tmp/handover-done'
i=0
until [ "$(tail -n 1 "$dir/ssh")" = end ] && [ "$(tail -n 1 "$dir/stream")" = end ]; do
  i=$((i + 1))
  [ $i -lt 100 ] || fail "what was open was cut: $(tail -n 2 "$dir/ssh" "$dir/ssh.err" "$dir/stream" "$dir/stream.err")"
  sleep 0.1
done
for f in ssh stream; do # nothing is missing in between
  [ "$(grep -c '^[0-9]' "$dir/$f")" = "$(grep '^[0-9]' "$dir/$f" | tail -n 1)" ] || fail "$f lost output"
done
touch "$dir/stop"
wait
streams=""
for name in list exec create egress; do
  echo "$name: $(cat "$dir/calls.$name") calls"
  [ "$(cat "$dir/calls.$name")" -gt 2 ] || fail "$name: too few calls to tell"
  [ ! -s "$dir/failed.$name" ] || fail "$name: $(cat "$dir/failed.$name")"
done
sp resume "$paused" > /dev/null || fail "the paused sandbox does not resume"
sp exec "$paused" -- true || fail "no command runs in the sandbox that was paused"
[ "$(vmm "$paused")" = "$paused_vmm" ] || fail "it woke in another VMM"

# The old processes end once nobody needs them.
i=0
until [ "$(pgrep -fc '^/usr/local/bin/sp server ')" = 1 ]; do
  i=$((i + 1))
  [ $i -lt 1500 ] || fail "old processes stay: $(sudo /usr/local/bin/sp server status --data-dir /var/lib/safepit)"
  sleep 0.1
done

# One that can't start leaves the server as it is.
before=$(main)
sudo cp /etc/safepit/server.env "$dir/server.env"
echo 'SAFEPIT_EXTRA_ARGS=--tls=nonsense' | sudo tee -a /etc/safepit/server.env > /dev/null
if sudo systemctl reload safepit-server 2> /dev/null; then reloaded=yes; else reloaded=no; fi
sudo cp "$dir/server.env" /etc/safepit/server.env
[ "$reloaded" = no ] || fail "a reload with a wrong flag worked"
[ "$(main)" = "$before" ] || fail "it has another main process"
sp exec "$id" -- true || fail "the server does not work after a reload that failed"
echo "reload: nothing was cut"
