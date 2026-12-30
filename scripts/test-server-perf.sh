#!/bin/sh
# Real Firecracker on the machine that selfhost.sh installed: how long sandboxes
# take to start, the tests that need KVM, and cmd/safepit-bench against the branch
# that the change goes to. scripts/test-server-ssh.sh runs it last.
#
# Only a failing test or a scenario with errors fails it, never a slow number: the
# machines of CI are shared. The two builds of the bench take turns on the same
# machine, so their ratio means more than the times.
#
# It stops and starts safepit-server, so it is for a machine made for the test (CI).
#
# Usage: sh scripts/test-server-perf.sh     (from the repository, with Go)
#   PERF_ROUNDS   rounds of the bench for each build (default 4, what compare needs)
#   PERF_GROUPS   its groups (default life,warm,ready-off,ready,fork,hibernate)
#   PERF_BASE     what to compare with (default the base of the pull request; "" for nothing)

set -eu

[ -n "${CI:-}" ] || { echo "it stops the server of this machine: set CI=1 if that is fine" >&2; exit 2; }
DATA=/var/lib/safepit
ROUNDS=${PERF_ROUNDS:-4}
GROUPS_=${PERF_GROUPS:-life,warm,ready-off,ready,fork,hibernate}
BASE=${PERF_BASE-${GITHUB_BASE_REF:-}}
OUT=$(mktemp -d)
sp() { "$HOME/.safepit/bin/sp" "$@"; }

title() { printf '\n== %s\n' "$*"; }
# What a reader of the pull request looks for, also on the page of the run.
note() { printf '%s\n' "$*" | tee -a "$OUT/summary"; }

back() {
  # The wake ahead section ran the server with short idle times.
  if [ -f "$OUT/server.env" ]; then
    sudo cp "$OUT/server.env" /etc/safepit/server.env
    sudo systemctl restart safepit-server || true
  fi
  sudo systemctl start safepit-server || true
  sudo rm -rf "$DATA/pb"
  git worktree remove --force "$OUT/base" 2>/dev/null || true
  if [ -n "${GITHUB_STEP_SUMMARY:-}" ] && [ -f "$OUT/summary" ]; then
    { echo '```'; cat "$OUT/summary"; echo '```'; } >> "$GITHUB_STEP_SUMMARY"
  fi
}
trap back EXIT

ms() { echo $(($(date +%s%N) / 1000000)); }

title "Starting sandboxes on the installed server"
note "$(uname -m), kernel $(uname -r), $(nproc) CPUs, $(awk '/^MemTotal/ {print int($2 / 1024)}' /proc/meminfo) MiB, $DATA on $(stat -f -c %T "$DATA")"
# The first two of a size may boot; the last ones say what a sandbox costs.
for memory in 512 6144; do
  took=
  for i in 1 2 3 4; do
    from=$(ms)
    id=$(sp create --memory "$memory")
    to=$(ms)
    # When its kernel started init: a restored one says when its template's did.
    init=$(sp exec "$id" -- dmesg | sed -n 's/^\[ *\([0-9.]*\)\] Run \/sbin\/guest-agent.*/\1/p')
    kind=boot
    if sp exec "$id" -- cat /proc/cmdline | grep -q 'safepit\.template=1'; then kind=snapshot; fi
    sp rm "$id" > /dev/null
    took="$took $((to - from))($kind)"
    # A snapshot of the size is made in the background.
    [ "$i" != 2 ] || sleep 15
  done
  note "create, $memory MiB, ms:$took; kernel to init: ${init:-?} s"
done

title "The SSH connection of sp"
id=$(sp create)
# <what> [VARIABLE=value...]: ms of `sp exec true`, five times after a first one
# that may log in.
commands() {
  what=$1; shift
  took=
  for i in 0 1 2 3 4 5; do
    from=$(ms)
    env "$@" "$HOME/.safepit/bin/sp" exec "$id" -- true
    to=$(ms)
    [ "$i" = 0 ] || took="$took $((to - from))"
  done
  note "sp exec true, $what, ms:$took"
}
commands "a login each time" SAFEPIT_SSH_PERSIST=0
commands "one SSH connection" SAFEPIT_SSH_PERSIST=10m
SAFEPIT_URL="http://$(sudo sed -n 's/^SAFEPIT_LISTEN=//p' /etc/safepit/server.env)"
SAFEPIT_API_KEY=$(sudo cat /etc/safepit/api-key)
export SAFEPIT_URL SAFEPIT_API_KEY
commands "without SSH"
unset SAFEPIT_URL SAFEPIT_API_KEY
sp rm "$id" > /dev/null

title "Tests that need KVM"
for p in runtime node; do go test -c -o "$OUT/$p.test" "./internal/$p"; done
sudo systemctl stop safepit-server
# They take 5 to 8 minutes. The limit is for one that hangs: well above what a slow
# machine needs, and below that of the job, which would end without saying where.
for p in runtime node; do
  (cd "internal/$p" && sudo env SAFEPIT_TEST_FIRECRACKER_DATA="$DATA" "$OUT/$p.test" -test.run 'RealFirecracker|LoadMemory' -test.v -test.timeout 15m) > "$OUT/$p.log" 2>&1 ||
    { cat "$OUT/$p.log"; echo "FAIL: internal/$p on Firecracker" >&2; exit 1; }
  grep -E '^(---|    [a-z_]+\.go:|ok|PASS)' "$OUT/$p.log"
  # Skipped tests would look like passed ones.
  if grep -q '^--- SKIP: TestRealFirecracker' "$OUT/$p.log"; then echo "FAIL: internal/$p skipped a test here" >&2; exit 1; fi
  note "internal/$p: $(grep -c '^--- PASS: TestRealFirecracker' "$OUT/$p.log") tests on Firecracker passed"
done

title "safepit-bench"
go build -o "$OUT/new" ./cmd/safepit-bench
if [ -n "$BASE" ]; then
  git fetch -q --depth 1 https://github.com/Danutu89/safepit "$BASE"
  git worktree add -q --detach "$OUT/base" FETCH_HEAD
  (cd "$OUT/base" && go build -o "$OUT/old" ./cmd/safepit-bench)
fi
# On the disk where the sandboxes of a server are.
sudo mkdir -p "$DATA/pb"
known() { # <build>: the groups of $GROUPS_ that this build has; an older one may lack some
  usage=$("$OUT/$1" run -h 2>&1)
  for g in $(echo "$GROUPS_" | tr , ' '); do
    if echo "$usage" | grep 'comma-separated, of' | grep -qw -- "$g"; then echo "$g"; fi
  done | paste -sd, -
}
bench() { # <build> <file>
  sudo env SAFEPIT_BENCH_COMMIT="$1" "$OUT/$1" run -runtime firecracker -assets "$DATA" -dir "$DATA/pb" -rounds 1 -groups "$(known "$1")" -o "$2" > "$OUT/log" 2>&1 ||
    { cat "$OUT/log"; free -m; sudo dmesg | tail -n 40; echo "FAIL: safepit-bench ($1)" >&2; exit 1; }
}
i=0
while [ "$i" -lt "$ROUNDS" ]; do
  i=$((i + 1))
  [ -z "$BASE" ] || bench old "$OUT/old.$i.json"
  bench new "$OUT/new.$i.json"
  echo "round $i of $ROUNDS"
done
files() { ls "$OUT/$1".*.json | paste -sd, -; }
"$OUT/new" show "$(files new)" | tee "$OUT/table"
if grep -q ' errors, first: ' "$OUT/table"; then echo "FAIL: scenarios with errors" >&2; exit 1; fi
if [ -n "$BASE" ]; then
  note "against $BASE, what changed:"
  "$OUT/new" compare "$(files old)" "$(files new)" | tee -a "$OUT/summary"
fi

title "Wake ahead"
# The first command to a sandbox that sleeps, without a wake ahead and with
# POST /wake 500 ms before it, as a client sends it while the model writes the
# command. The server runs with short idle times, once without hibernation and
# once with it; back() puts its configuration back.
ENVFILE=/etc/safepit/server.env
sudo cp "$ENVFILE" "$OUT/server.env"
URL="http://$(sudo sed -n 's/^SAFEPIT_LISTEN=//p' "$ENVFILE")"
(umask 077 && printf 'Authorization: Bearer %s\n' "$(sudo cat /etc/safepit/api-key)" > "$OUT/auth")
api() { curl -fsS -H @"$OUT/auth" -X "$1" "$URL$2"; } # <method> <path>
serve() { # <sp server flags>
  sudo sed "s|^SAFEPIT_EXTRA_ARGS=\(.*\)\$|SAFEPIT_EXTRA_ARGS=\1 $*|" "$OUT/server.env" | sudo tee "$ENVFILE" > /dev/null
  sudo grep -q "^SAFEPIT_EXTRA_ARGS=.* $*\$" "$ENVFILE" || { echo "FAIL: $ENVFILE has no SAFEPIT_EXTRA_ARGS" >&2; exit 1; }
  sudo systemctl restart safepit-server
  n=0
  until curl -fsS -o /dev/null "$URL/healthz"; do
    n=$((n + 1)); [ "$n" -lt 120 ] || { echo "FAIL: the server did not come back with $*" >&2; exit 1; }
    sleep 0.5
  done
}
state() { api GET "/v1/sandboxes/$1" | sed -n 's/.*"state":"\([a-z]*\)".*/\1/p'; }
asleep() { # <id> <state>: waits until the node put it there, at most 10 min
  n=0
  until [ "$(state "$1")" = "$2" ]; do
    n=$((n + 1)); [ "$n" -lt 1200 ] || { echo "FAIL: $1 is not $2 after 10 min" >&2; exit 1; }
    sleep 0.5
  done
}
first() { # <id>: ms of `sp exec <id> -- true`
  from=$(ms)
  sp exec "$1" -- true || { echo "FAIL: sp exec $1" >&2; exit 1; }
  echo $(($(ms) - from))
}
median() { tr ' ' '\n' | sed '/^$/d' | sort -n | sed -n 2p; } # of 3
# No pipes below: an error in one would not stop the script.
rounds() { # <id> <state> <wake>: the first command, 3 times
  took=
  for _ in 1 2 3; do
    [ "$2" = running ] || asleep "$1" "$2" || exit 1
    if [ "$3" = wake ]; then api POST "/v1/sandboxes/$1/wake" > /dev/null || { echo "FAIL: POST /wake" >&2; exit 1; }; fi
    [ "$2" = running ] || sleep 0.5
    t=$(first "$1") || exit 1
    took="$took $t"
  done
  echo $took
}
# The gateway answers a moment before its node is ready for a sandbox.
created() {
  n=0
  until id=$(sp create); do
    n=$((n + 1)); [ "$n" -lt 60 ] || { echo "FAIL: sp create after a restart" >&2; exit 1; }
    sleep 0.5
  done
}
serve --idle-timeout=2s --hibernate-after=0
created
running=$(rounds "$id" running none)
paused=$(rounds "$id" paused none)
paused_wake=$(rounds "$id" paused wake)
sp rm "$id" > /dev/null
serve --idle-timeout=2s --hibernate-after=2s
created
hibernated=$(rounds "$id" hibernated none)
hibernated_wake=$(rounds "$id" hibernated wake)
sp rm "$id" > /dev/null
echo "running: $running; paused: $paused, after a wake: $paused_wake; hibernated: $hibernated, after a wake: $hibernated_wake"
note "first sp exec true, median of 3, ms: running $(echo "$running" | median); paused $(echo "$paused" | median), $(echo "$paused_wake" | median) with a wake 500 ms before; hibernated $(echo "$hibernated" | median), $(echo "$hibernated_wake" | median) with a wake 500 ms before"

echo "Firecracker on this machine: OK"
