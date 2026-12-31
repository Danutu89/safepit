#!/bin/bash
# Runs where the nodes are: as the init of the machine that boot.sh boots
# (Firecracker), or in the container of probe.sh (gVisor). Prints a line per check.
# shellcheck disable=SC2016 # the sandbox expands them
set -uo pipefail
export PATH=/probe/bin:/probe:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin HOME=/root
D1=/var/lib/safepit D2=/var/lib/safepit2
if [ $$ = 1 ] && [ -f /probe/settings ]; then
  RUNTIME=firecracker
  trap 'sync; echo o > /proc/sysrq-trigger; sleep 60' EXIT
  mount -t proc proc /proc; mount -t sysfs sysfs /sys
  mountpoint -q /dev || mount -t devtmpfs devtmpfs /dev
  mkdir -p /dev/pts /dev/shm; mount -t devpts devpts /dev/pts; mount -t tmpfs tmpfs /dev/shm
  mount -t tmpfs tmpfs /run; mount -t cgroup2 cgroup2 /sys/fs/cgroup
  # shellcheck source=/dev/null
  . /probe/settings
  S3_KEY=$TESTS HOST=10.0.2.2
  modprobe virtio_net; ip link set lo up
  nic="$(basename "$(ls -d /sys/class/net/e*)")"
  ip link set "$nic" up; ip addr add 10.0.2.15/24 dev "$nic"; ip route add default via "$HOST"
  echo nameserver 10.0.2.3 > /etc/resolv.conf
  printf '127.0.0.1 localhost\n%s api.anthropic.com\n' "$HOST" > /etc/hosts
  [ -c /dev/kvm ] || { echo "no /dev/kvm"; exit 1; }
  ca=/probe/ca.pem
  mkdir -p $D2/templates; cp -a --reflink=auto $D1/vmlinux $D2/; cp -a --reflink=auto $D1/templates/base $D2/templates/
elif [ -z "${IN_NS:-}" ]; then
  # A cgroup with children has no processes of its own.
  CG=/sys/fs/cgroup
  mkdir $CG/node && echo $$ > $CG/node/cgroup.procs && echo '+cpu +memory +pids' > $CG/cgroup.subtree_control || exit 1
  HOST=127.0.0.1
  for d in $D1 $D2; do
    mkdir -p "$d/templates/base" && cp -a /template "$d/templates/base/rootfs"
    printf '127.0.0.1 localhost\n::1 localhost\n' > /tmp/h; cp --remove-destination /tmp/h "$d/templates/base/rootfs/etc/hosts"
    : > /tmp/e; cp --remove-destination /tmp/e "$d/templates/base/rootfs/etc/resolv.conf"
  done
  export IN_NS=1 HOST
  unshare --user --map-users 0,0,65536 --map-groups 0,0,65536 --mount --pid --fork --mount-proc bash "$0"
  exit
else
  # The device filter needs privileges on the host; a real node keeps it.
  mkdir -p /tmp/bin
  printf '#!/bin/sh\nexec /usr/local/bin/runsc --device-cgroup=best-effort "$@"\n' > /tmp/bin/runsc
  chmod +x /tmp/bin/runsc; PATH=/tmp/bin:$PATH ca=/shared/ca.pem
fi

export AWS_ACCESS_KEY_ID=probe AWS_SECRET_ACCESS_KEY="$S3_KEY"
S3="http://$HOST:9000"
s3() { curl -sS -K /tmp/s3.conf "$@"; }
(umask 077; printf 'user = "probe:%s"\naws-sigv4 = "aws:amz:us-east-1:s3"\n' "$S3_KEY" > /tmp/s3.conf)
for _ in $(seq 60); do curl -fs "$S3/minio/health/live" >/dev/null && break; sleep 0.5; done
s3 -X PUT "$S3/probe"
objects() { s3 "$S3/probe?list-type=2" | grep -o '<Key>' | wc -l; }
SNAPS="s3://probe/x?endpoint=$S3&region=us-east-1"

cat /etc/ssl/certs/ca-certificates.crt "$ca" > /tmp/roots.pem
export SSL_CERT_FILE=/tmp/roots.pem
common=(--runtime="$RUNTIME" --snapshots="$SNAPS" --egress-allow-private --idle-timeout=0 --hibernate-after=2s --boot-timeout=3m -v)
serve() {
  sp server "${common[@]}" --id=n1 --capacity=3 --listen=127.0.0.1:8080 --tls=off --data-dir=$D1 >> /tmp/n1.log 2>&1 &
  server=$!
  for _ in $(seq 300); do curl -fs http://127.0.0.1:8080/healthz >/dev/null && break; sleep 0.2; done
}
serve
export SAFEPIT_URL=http://127.0.0.1:8080
newkey() { sp key create --data-dir=$D1 "$@" 2>/dev/null | grep -o 'sp_[A-Za-z0-9_-]*' | head -1; }
printf REAL-anthropic | sp secret set anthropic --provider anthropic --data-dir=$D1 >/dev/null
SAFEPIT_API_KEY="$(newkey --name probe)"; export SAFEPIT_API_KEY
main_key=$SAFEPIT_API_KEY
# api METHOD PATH [curl arguments]
api() { curl -sS -H @<(printf 'Authorization: Bearer %s\n' "$SAFEPIT_API_KEY") -X "$1" "$SAFEPIT_URL/v1$2" "${@:3}"; }

failed=0
bad() { echo "FAIL  $1: want $2"; tail -n 12 <<< "$3" | cut -c1-400; failed=1; }
is() { if grep -qE -- "$2" <<< "$3"; then echo "ok    $1"; else bad "$1" "$2" "$3"; fi; }
# ok NAME WANT SCRIPT [ID]: the script, run in the sandbox, prints WANT.
ok() { is "$1" "$2" "$(sp exec --timeout 120s --shell "$3" "${4:-$id}" < /dev/null 2>&1)"; }
state() { api GET "/sandboxes/${1:-$id}" | jq -r .state; }
until_state() { # STATE [ID] [SECONDS]
  local end=$((SECONDS + ${3:-120}))
  until [ "$(state "${2:-$id}")" = "$1" ]; do [ $SECONDS -lt $end ] || return 1; sleep 0.5; done
}
node_of() { api GET "/sandboxes/$1" | jq -r .node_id; }
# Emulated, a boot sometimes takes longer than the node waits.
create() { local out; for _ in 1 2 3; do out="$(sp create "$@" 2>/tmp/err)" && { echo "$out"; return; }; done; cat /tmp/err >&2; return 1; }

id="$(create)" || { grep ^time= /tmp/n1.log | tail -20; exit 1; }
echo "sandbox after ${SECONDS} s"

for c in ${CASES:-user pty jobs oom setup history lease policy secret lost rebuild resize s3 restart fork snapshot}; do echo "--- $c (${SECONDS} s)"; case $c in
  user)
    is "a command runs as another user" '^65534 /$' "$(sp exec --user nobody --cwd / --shell 'echo "$(id -u) $PWD"' "$id" 2>&1)"
    is "who can't write root's files" 'Permission denied' "$(sp exec --user nobody --cwd / --shell 'echo x > /root/x' "$id" 2>&1)"
    is "a user that isn't there is refused" 'exit=[^0]' "$(sp exec --user nosuch "$id" -- true 2>&1; echo "exit=$?")" ;;
  pty)
    got="$(script -qec "stty rows 41 cols 133; sp exec -it $id sh -c 'tty; stty size; exit 7'" /dev/null < /dev/null; echo "exit=$?")"
    is "a terminal" '/dev/pts/' "$got"
    is "of the size of the user's" '^41 133' "$got"
    is "with the exit code of the command" 'exit=7' "$got"
    is "and as another user" 'uid=65534' "$(script -qec "sp exec -it --user nobody --cwd / $id id" /dev/null < /dev/null)" ;;
  jobs)
    sp exec --background --shell 'echo begun; sleep 1000 & sleep 1000' "$id" > /tmp/job 2>&1
    job="$(grep -oE '[0-9]+' /tmp/job | head -1)"; sleep 1
    is "a job is listed" "$job" "$(sp jobs ls "$id" 2>&1)"
    is "with its output" 'begun' "$(sp jobs logs "$id" "$job" 2>&1)"
    sp jobs kill "$id" "$job" >/dev/null 2>&1; sleep 1
    ok "and ends with its children" '^0$' 'pgrep -xc sleep' ;;
  oom)
    # Of a sandbox of its own: on gVisor the kernel may end all of it.
    o="$(create)"
    got="$(sp exec --json "$o" -- tail /dev/zero 2>&1)"
    if [ "$RUNTIME" = gvisor ]; then is "running out of memory is told" 'was lost: it ran out of memory' "$got"
    else
      is "running out of memory is told" '"oom_killed": ?true' "$got"
      ok "and the sandbox still answers" '^alive$' 'echo alive' "$o"
    fi
    sp rm "$o" >/dev/null 2>&1 ;;
  setup)
    printf '#!/bin/sh\nset -e\necho made > /made\n' > /tmp/good.sh; printf '#!/bin/sh\nexit 3\n' > /tmp/bad.sh
    s="$(create --setup-file /tmp/good.sh)"; ok "a setup file has run" '^made$' 'cat /made' "$s"; sp rm "$s" >/dev/null 2>&1
    before="$(sp ls -q | sort)"
    is "one that fails fails the create" 'exit=[^0]' "$(sp create --setup-file /tmp/bad.sh 2>&1; echo "exit=$?")"
    if [ "$before" = "$(sp ls -q | sort)" ]; then echo "ok    and leaves no sandbox"; else bad "and leaves no sandbox" "$before" "$(sp ls)"; fi
    mkdir -p /tmp/dc && printf '{"remoteUser":"root","containerEnv":{"FROM_DC":"yes"},"postCreateCommand":"echo $FROM_DC > /dc"}' > /tmp/dc/devcontainer.json
    s="$(create --template base --devcontainer /tmp/dc/devcontainer.json)"; ok "a devcontainer.json has run" '^yes$' 'cat /dc' "$s"; sp rm "$s" >/dev/null 2>&1 ;;
  history)
    sp exec --shell 'echo remembered; exit 4' "$id" >/dev/null 2>&1
    sp pause "$id" >/dev/null; until_state hibernated || bad "the sandbox sleeps" hibernated "$(state)"
    is "the history of a sandbox that sleeps" 'echo remembered' "$(sp history --json "$id" 2>&1)"
    ex="$(sp history --json "$id" | jq -r 'map(select((.shell // "") | test("remembered")))[0].id')"
    is "and what it printed" '^remembered$' "$(sp output "$id" "$ex" 2>&1)"
    is "don't wake it" '^hibernated$' "$(state)"
    sp resume "$id" >/dev/null 2>&1; until_state running ;;
  lease)
    SAFEPIT_API_KEY="$(newkey --name idle --allow '' --idle-pause 5s)"
    l="$(create)"; api PUT "/sandboxes/$l/leases/turn" -d '{"ttl_sec":60}' >/dev/null
    sleep 15; is "a lease keeps an idle sandbox running" '^running$' "$(state "$l")"
    api DELETE "/sandboxes/$l/leases/turn" >/dev/null
    for _ in $(seq 60); do s="$(state "$l")"; [ "$s" = running ] || break; sleep 1; done
    is "and it sleeps without it" '^(paused|hibernated)$' "$s"
    ok "until it is used" '^used$' 'echo used' "$l"
    sp rm "$l" >/dev/null 2>&1; SAFEPIT_API_KEY=$main_key ;;
  policy)
    SAFEPIT_API_KEY="$(newkey --name small --allow api.anthropic.com --max-concurrent 1)"
    p="$(create)"
    is "a key has its number of sandboxes" 'exit=[^0]' "$(sp create 2>&1; echo "exit=$?")"
    is "and can't open more hosts than its own" 'exit=[^0]' "$(sp firewall set --add example.com "$p" 2>&1; echo "exit=$?")"
    ok "which the sandbox can't reach either" '^000$' 'curl -s -o /dev/null -w "%{http_code}\n" https://example.com/' "$p"
    ok "but its own hosts" '^404$' 'curl -sk -o /dev/null -w "%{http_code}\n" https://api.anthropic.com/' "$p"
    sp firewall set --allow '' "$p" >/dev/null 2>&1
    ok "until they are closed, at once" '^000$' 'curl -sk -o /dev/null -w "%{http_code}\n" https://api.anthropic.com/' "$p"
    sp rm "$p" >/dev/null 2>&1; SAFEPIT_API_KEY=$main_key ;;
  secret)
    k="$(create --secret anthropic)"
    ok "the sandbox has a placeholder" '^sp-proxy-managed$' 'echo "$ANTHROPIC_API_KEY"' "$k"
    ok "the key goes on behind its own TLS" 'PROBE-OK' 'curl -sS -H "x-api-key: $ANTHROPIC_API_KEY" https://api.anthropic.com/v1/messages -d "{}"' "$k"
    ok "and is nowhere inside" '^none$' 'grep -rls "REAL"-anthropic /proc/[0-9]*/environ /etc /root /tmp /run /var 2>/dev/null || echo none' "$k"
    sp pause "$k" >/dev/null; until_state hibernated "$k" || bad "it sleeps" hibernated "$(state "$k")"; sp resume "$k" >/dev/null 2>&1
    ok "also after it slept" 'PROBE-OK' 'curl -sS -H "x-api-key: $ANTHROPIC_API_KEY" https://api.anthropic.com/v1/messages -d "{}"' "$k"
    sp rm "$k" >/dev/null 2>&1 ;;
  lost)
    o="$(create)"
    if [ "$RUNTIME" = gvisor ]; then
      for p in /proc/[0-9]*; do grep -qza "^runsc-sandbox" "$p/cmdline" 2>/dev/null && grep -qza "$o" "$p/cmdline" && kill -9 "${p#/proc/}"; done
    else sp exec --shell 'echo o > /proc/sysrq-trigger' "$o" >/dev/null 2>&1; fi
    until_state lost "$o" 60
    is "a sandbox that ended by itself is lost" '^lost it ' "$(api GET "/sandboxes/$o" | jq -r '"\(.state) \(.state_reason)"')"
    is "a command in it says so" 'was lost' "$(sp exec "$o" -- true 2>&1)"
    more=; for _ in 1 2; do more="$more $(create)"; done
    is "and it takes no place on the node" '^2$' "$(wc -w <<< "$more" | tr -d ' ')"
    ok "the others go on" '^alive$' 'echo alive'
    for f in $o $more; do sp rm "$f" >/dev/null 2>&1; done ;;
  rebuild)
    r="$(create)"
    sp exec --shell 'echo mine > /root/mine; mkdir -p /workspace /srv; echo work > /workspace/w; echo gone > /srv/gone; rm /usr/bin/env; echo kept > /srv/kept' "$r"
    is "a rebuild ends well" 'exit=0' "$(sp rebuild -y --keep /srv/kept "$r" 2>&1; echo "exit=$?")"
    ok "it keeps the files of its user, and those named" '^mine work kept$' 'echo "$(cat /root/mine) $(cat /workspace/w) $(cat /srv/kept)"' "$r"
    ok "and has the system of the template" '^/usr/bin/env fresh$' '[ -e /srv/gone ] || echo "$(ls /usr/bin/env) fresh"' "$r"
    ok "with the same id" "^$r\$" 'echo "$SAFEPIT_SANDBOX_ID"' "$r"
    sp rm "$r" >/dev/null 2>&1 ;;
  resize) # Firecracker only: says so on gVisor
    if [ "$RUNTIME" = gvisor ]; then is "a resize is refused" 'exit=[^0]' "$(sp resize --disk 6G "$id" 2>&1; echo "exit=$?")"
    else
      r="$(create)"; sp exec --shell 'echo stays > /dev/shm/s; echo file > /root/f' "$r"
      is "the disk grows" 'exit=0' "$(sp resize --disk 6G "$r" 2>&1; echo "exit=$?")"
      ok "while the sandbox runs" '^stays [56]G$' 'echo "$(cat /dev/shm/s) $(df -BG --output=size / | tail -1 | tr -d " ")"' "$r"
      is "CPUs and memory change with a restart" 'exit=0' "$(sp resize --vcpus 2 --memory 768M --restart "$r" 2>&1; echo "exit=$?")"
      ok "which keeps the files" '^file 2 yes$' 'm=$(awk "/MemTotal/ {print int(\$2/1024)}" /proc/meminfo); echo "$(cat /root/f) $(nproc) $([ $m -gt 600 ] && [ $m -le 768 ] && echo yes || echo $m)"' "$r"
      sp rm "$r" >/dev/null 2>&1
    fi ;;
  s3)
    sp exec --shell 'head -c 40000000 /dev/urandom > /dev/shm/m; head -c 60000000 /dev/urandom > /root/f; sha256sum /dev/shm/m /root/f > /root/sums' "$id"
    sp exec --background --shell 'i=0; while :; do i=$((i+1)); echo $i > /dev/shm/n; sleep 0.2; done' "$id" >/dev/null 2>&1; sleep 2
    for round in 1 2; do
      n="$(sp exec "$id" -- cat /dev/shm/n)"
      sp pause "$id" >/dev/null; until_state hibernated "$id" 300 || bad "round $round: it sleeps on S3" hibernated "$(state)"
      if [ "$(objects)" -gt 0 ]; then echo "ok    round $round: $(objects) objects on S3"; else bad "round $round: objects on S3" "some" "$(s3 "$S3/probe?list-type=2")"; fi
      # Nothing of the node's own disk helps the wake.
      rm -rf $D1/snapshot-cache $D1/snapshots
      sp resume "$id" >/dev/null 2>&1; until_state running
      ok "round $round: memory and files are the same" '^same$' 'sha256sum -c --quiet /root/sums && echo same'
      ok "round $round: the program goes on" '^on$' "sleep 1; [ \$(cat /dev/shm/n) -gt $n ] && echo on"
    done
    sp exec --shell 'pkill -f "while :"; rm /dev/shm/m' "$id" ;;
  restart)
    sp exec --shell 'echo kept > /dev/shm/k' "$id"
    sp pause "$id" >/dev/null; until_state hibernated || bad "it sleeps" hibernated "$(state)"
    kill -9 "$server"; wait "$server" 2>/dev/null; serve
    for _ in $(seq 60); do sp resume "$id" >/dev/null 2>&1 && break; sleep 1; done
    ok "a sandbox that slept wakes on a node that was killed" '^kept$' 'cat /dev/shm/k' ;;
  fork | snapshot) # n1 gets full, and the copies go to n2
    if [ -z "${n2:-}" ]; then
      while [ "$(sp ls -q | wc -l)" -lt 3 ]; do create > /dev/null || break; done
      SAFEPIT_JOIN_TOKEN="$(sp token create --data-dir=$D1 | grep -o 'spj_[A-Za-z0-9_]*')" \
        sp join "${common[@]}" --id=n2 --data-dir=$D2 "$SAFEPIT_URL" > /tmp/n2.log 2>&1 &
      n2=$!
      sleep 5
    fi
    sp exec --shell 'echo "$RANDOM$(date +%N)" | tee /dev/shm/x > /root/x' "$id"; want="$(sp exec "$id" -- cat /dev/shm/x)"
    if [ "$c" = fork ]; then
      copies="$(sp fork "$id" --count 2 --elsewhere 2>/tmp/err)" || bad "a fork elsewhere" "ids" "$(cat /tmp/err)"
      is "two forks" '^2$' "$(wc -w <<< "$copies" | tr -d ' ')"
    else
      sp snapshot save "$id" --name probe >/dev/null 2>/tmp/err || bad "a named snapshot" saved "$(cat /tmp/err)"
      copies="$(create --snapshot probe)"
    fi
    for f in $copies; do
      is "$c: on the other node" '^n2$' "$(node_of "$f")"
      ok "$c: with the memory and the files" "^$want $want\$" 'echo "$(cat /dev/shm/x) $(cat /root/x)"' "$f"
      ok "$c: with its own id" "^$f\$" 'echo "$SAFEPIT_SANDBOX_ID"' "$f"
      sp rm "$f" >/dev/null 2>&1
    done
    ok "$c: the source goes on" "^$want\$" 'cat /dev/shm/x' ;;
esac; done
for f in $(sp ls -q); do sp rm "$f" >/dev/null 2>&1; done
if [ $failed = 0 ]; then echo "PROBE OK (${SECONDS} s)"
else for f in /tmp/n1.log /tmp/n2.log; do [ ! -f $f ] || { echo "== $f"; grep -E 'level=(WARN|ERROR)' $f | tail -25 | cut -c1-400; }; done; echo "PROBE FAILED"; fi
