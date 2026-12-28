#!/bin/sh
# A restart of the server, clean or kill -9, on a machine set up by selfhost.sh
# with Firecracker and its jailer: the sandboxes that run and those paused stay,
# with their processes, files, egress and policy. Called by test-server-ssh.sh
# with a sandbox of the coding-agent template, which reaches claude.ai and
# not example.com.
#
# Usage: sh scripts/test-server-restart.sh <sandbox id>

set -eu

id=$1
fail() { echo "FAIL: $*" >&2; sudo journalctl -u safepit-server -n 60 --no-pager >&2 || true; exit 1; }
sp() { "$HOME/.safepit/bin/sp" "$@"; }
on() { ssh -o BatchMode=yes -o ConnectTimeout=10 "$id.safepit" "$@"; }
now_ms() { echo $(($(date +%s%N) / 1000000)); }

# vmm <sandbox>: the PID of its Firecracker.
vmm() {
  for p in $(pgrep -f -- "--id $1 " || true); do
    [ "$(cat "/proc/$p/comm" 2>/dev/null)" = firecracker ] && echo "$p"
  done | head -n 1
}

paused=$(sp create --template base --timeout 20m) || fail "sp create"
trap 'sp rm "$paused" >/dev/null 2>&1 || true' EXIT
sp exec "$paused" -- sh -c 'echo before > /root/paused-note' || fail "exec in $paused"
key=$(sudo cat /etc/safepit/api-key)
curl -fsS -o /dev/null -X POST -H "Authorization: Bearer $key" "http://localhost:8080/v1/sandboxes/$paused/pause" ||
  fail "pause $paused"
unset key

on 'echo kept > /workspace/restart-note; nohup sleep 4343 < /dev/null > /dev/null 2>&1 &'
bg=$(on 'pgrep -x -f "sleep 4343"') || fail "the background process did not start"
running_vmm=$(vmm "$id")
paused_vmm=$(vmm "$paused")
[ -n "$running_vmm" ] && [ -n "$paused_vmm" ] || fail "no VMM found: $running_vmm $paused_vmm"

# restart <how> <command...>: the server goes away and comes back.
restart() {
  how=$1
  shift
  since=$(date '+%Y-%m-%d %H:%M:%S')
  start=$(now_ms)
  "$@"
  until sp exec "$id" -- true > /dev/null 2>&1; do
    [ $(($(now_ms) - start)) -lt 120000 ] || fail "$how: the sandbox does not answer 2 minutes after the restart"
    sleep 0.2
  done
  echo "$how: the sandbox answers $(($(now_ms) - start)) ms after the restart began"
  sudo journalctl -u safepit-server --since "$since" --no-pager |
    grep -E "left running by the previous run are back|sandbox lost" || fail "$how: the node says nothing about the sandboxes it took back"
  if sudo journalctl -u safepit-server --since "$since" --no-pager | grep -q "sandbox lost"; then
    fail "$how: a sandbox was lost"
  fi

  [ "$(vmm "$id")" = "$running_vmm" ] || fail "$how: the running sandbox has another VMM"
  [ "$(vmm "$paused")" = "$paused_vmm" ] || fail "$how: the paused sandbox has another VMM"
  [ "$(on 'pgrep -x -f "sleep 4343"')" = "$bg" ] || fail "$how: the background process is gone"
  [ "$(on 'cat /workspace/restart-note')" = kept ] || fail "$how: the file is gone"
  on "curl -sS -m 20 -o /dev/null https://claude.ai/" || fail "$how: no egress after the restart"
  if on 'curl -fsS -m 10 https://example.com' > /dev/null 2>&1; then
    fail "$how: after the restart the sandbox reaches a host that is not on its list"
  fi
  if on 'env -i PATH=/usr/bin:/bin curl -fsS -m 10 https://example.com' > /dev/null 2>&1; then
    fail "$how: after the restart, without the proxy variables, the sandbox reaches a host that is not on its list"
  fi
  # What nobody reads while the node is away only fails for the VMM.
  sp exec "$id" -- sh -c 'echo console > /dev/ttyS0' || fail "$how: exec as root"
  [ "$(vmm "$id")" = "$running_vmm" ] || fail "$how: the VMM ended after a write to its console"
  sp ls | grep -E "^$paused[[:space:]]+paused" > /dev/null || fail "$how: $paused is not paused: $(sp ls)"
}

restart "systemctl restart" sudo systemctl restart safepit-server
# systemd starts it again by itself (Restart=on-failure).
restart "kill -9" sudo systemctl kill --signal=SIGKILL --kill-whom=main safepit-server

# A client paused it, so only a resume wakes it, also after the restarts.
if sp exec "$paused" -- true > /dev/null 2>&1; then fail "an exec woke $paused, which a client had paused"; fi
sp resume "$paused" > /dev/null || fail "sp resume $paused"
[ "$(sp exec "$paused" -- cat /root/paused-note)" = before ] || fail "the paused sandbox lost its file"
echo "restarts: OK"
