#!/bin/bash
# Runs inside the node container of probe.sh: a real `sp server` on gVisor, a
# sandbox per case, and `sp` as its client.
set -uo pipefail

CG=/sys/fs/cgroup
if [ -z "${IN_NS:-}" ]; then
  mkdir $CG/node && echo $$ > $CG/node/cgroup.procs && echo '+cpu +memory +pids' > $CG/cgroup.subtree_control || exit 1
  IN_NS=1 exec unshare --user --map-users 0,0,65536 --map-groups 0,0,65536 --mount --pid --fork --mount-proc bash "$0"
fi

mkdir -p /tmp/bin
printf '#!/bin/sh\nexec /usr/local/bin/runsc --device-cgroup=best-effort "$@"\n' > /tmp/bin/runsc
chmod +x /tmp/bin/runsc
export PATH=/tmp/bin:/probe/bin:$PATH HOME=/root
data=/var/lib/safepit
root=$data/templates/base/rootfs
mkdir -p "$root" /tmp/ov && mount -t tmpfs tmpfs /tmp/ov && mkdir -p /tmp/ov/up/etc /tmp/ov/work
printf '127.0.0.1 localhost\n::1 localhost\n' > /tmp/ov/up/etc/hosts
: > /tmp/ov/up/etc/resolv.conf
mount -t overlay overlay -o lowerdir=/template,upperdir=/tmp/ov/up,workdir=/tmp/ov/work "$root" || exit 1

sp server --runtime=gvisor --listen=127.0.0.1:8080 --tls=off --data-dir=$data --idle-timeout=10s -v > /tmp/server.log 2>&1 &
for _ in $(seq 100); do curl -fsS http://127.0.0.1:8080/healthz >/dev/null 2>&1 && break; sleep 0.2; done
SAFEPIT_API_KEY="$(sp key create --name probe --data-dir=$data 2>/dev/null | grep -o 'sp_[A-Za-z0-9_-]*' | head -1)"
export SAFEPIT_API_KEY SAFEPIT_URL=http://127.0.0.1:8080
api() { curl -sS -X "$1" -H "Authorization: Bearer $SAFEPIT_API_KEY" "$SAFEPIT_URL/v1/sandboxes/$2"; }
state() { api GET "$1" | jq -r .state; }
in_sandbox() { sp exec --timeout 60s --shell "$2" "$1" < /dev/null; }

fails=0
ok() { echo "ok    $1"; }
bad() { echo "FAIL  $1"; fails=$((fails + 1)); }
# is NAME WANT GOT
is() { if [ "$2" = "$3" ]; then ok "$1"; else bad "$1: want '$2', got '$3'"; fi; }

# in_flight asks the guest-agent on its socket: through the API the question
# itself would keep the sandbox awake.
in_flight() {
  curl -s --max-time 2 --unix-socket "$(find $data -path "*$1*" -name agent.sock 2>/dev/null | head -1)" http://guest/v1/status | jq -r .in_flight 2>/dev/null
}
# look ID: its state and, while it runs, how many requests it is serving.
look() {
  local s
  s="$(state "$1")"
  if [ "$s" = running ]; then echo "running/$(in_flight "$1")"; else echo "$s"; fi
}
alive() { if kill -0 "$1" 2>/dev/null; then echo open; else echo closed; fi; }

# client KIND ID starts one, with its output in /tmp/client.log and its exit
# code in /tmp/client.exit. What a shell is to be typed goes to fd 9.
client() {
  rm -f /tmp/client.* /tmp/keys
  mkfifo /tmp/keys && exec 9<> /tmp/keys
  case "$1" in
    shell) (script -qec "sp shell $2" /dev/null < /tmp/keys > /tmp/client.log 2>&1; echo $? > /tmp/client.exit) & ;;
    quiet) (sp exec --timeout 20m "$2" -- sleep 1111 > /tmp/client.log 2>&1 < /dev/null; echo $? > /tmp/client.exit) & ;;
    writes) (sp exec --timeout 20m --shell 'while :; do echo tick; sleep 1; done' "$2" > /tmp/client.log 2>&1 < /dev/null; echo $? > /tmp/client.exit) & ;;
    none) sleep 600 & ;;
  esac
  pid=$!
}
# left ID: what is left in it of the command of a client.
left() { in_sandbox "$1" 'ps -eo args= | grep -E "^(sleep 1111|/bin/bash -l|/bin/sh -c while)" | sort | uniq -c | xargs'; }

# forked KIND: a fork while the client is connected.
forked() {
  local id copy t0 a b at_source="" at_copy="" want=1
  id="$(sp create --template base --timeout 1h)" || { bad "create"; return; }
  client "$1" "$id"
  sleep 4
  [ "$1" = none ] && want=0
  is "$1: requests in flight before the fork" "running/$want" "$(look "$id")"
  copy="$(api POST "$id/fork" | jq -r '.id // .sandboxes[0].id')"
  t0=$(date +%s)
  while [ $(($(date +%s) - t0)) -lt "${WATCH:-90}" ]; do
    a="$(look "$id")" b="$(look "$copy")"
    printf '      %3d s  source %-12s copy %-12s client %s\n' $(($(date +%s) - t0)) "$a" "$b" "$(alive $pid)"
    [ "$a" = paused ] && [ "$b" = paused ] && break
    sleep 4
  done
  if [ "$1" != none ]; then
    echo "      the client: exit code $(cat /tmp/client.exit 2>/dev/null || echo none, still open), last line: $(tail -n 1 /tmp/client.log | tr -d '\r')"
  fi
  is "$1: the source pauses by itself" paused "$(state "$id")"
  is "$1: the copy pauses by itself" paused "$(state "$copy")"
  is "$1: nothing of it is left in the source" "" "$(left "$id")"
  is "$1: nothing of it is left in the copy" "" "$(left "$copy")"
  kill $pid 2>/dev/null
  exec 9>&-
  sp rm "$id" > /dev/null
  sp rm "$copy" > /dev/null
}
none() { forked none; }
shell() { forked shell; }
quiet() { forked quiet; }
writes() { forked writes; }

# open: without a fork, quiet for more than 3 pings.
open() {
  local id raw shell_pid
  id="$(sp create --template base --timeout 1h)" || { bad "create"; return; }
  client shell "$id"
  shell_pid=$pid
  (sp exec --shell 'sleep 75; echo after; exit 7' "$id" > /tmp/exec.log 2>&1 < /dev/null; echo $? > /tmp/exec.exit) &
  local exec_pid=$!
  curl -sN -H "Authorization: Bearer $SAFEPIT_API_KEY" -H 'Accept: text/event-stream' -H 'Content-Type: application/json' \
    -d '{"shell":"sleep 75; echo after; exit 7"}' "$SAFEPIT_URL/v1/sandboxes/$id/exec" > /tmp/raw.log &
  raw=$!
  sleep 70
  is "open: all three are still there" "running/3 open open open" "$(look "$id") $(alive $shell_pid) $(alive $exec_pid) $(alive $raw)"
  wait $exec_pid $raw
  is "open: the quiet exec's output and exit code" "after 7" "$(cat /tmp/exec.log /tmp/exec.exit | xargs)"
  echo "      the same on the wire: $(jq -Rsc . < /tmp/raw.log)"
  is "open: pings in it" 3 "$(grep -c '^: ping$' /tmp/raw.log)"
  # shellcheck disable=SC2016 # the sandbox's to expand
  echo 'echo "a$((40+2))b"; exit 5' >&9
  wait $shell_pid
  is "open: the shell answers" a42b "$(grep -o a42b /tmp/client.log)"
  is "open: and exits" 5 "$(cat /tmp/client.exit)"
  exec 9>&-
  sp rm "$id" > /dev/null
}

agent="$(sp create --template base --timeout 1h)" || { tail -20 /tmp/server.log; exit 1; }
is "the sandbox runs the guest-agent just built" "$GUEST_SHA" "$(in_sandbox "$agent" 'sha256sum < /proc/1/exe' | cut -d' ' -f1)"
sp rm "$agent" > /dev/null
for c in ${CASES:-none shell quiet writes open}; do s=$(date +%s); echo "=== $c"; "$c"; echo "      $(($(date +%s) - s)) s"; done
[ "$fails" = 0 ] || { echo "--- server log"; grep -iE 'warn|error' /tmp/server.log | tail -20; }
[ "$fails" = 0 ]
