#!/bin/bash
# Runs inside the node container of probe.sh: a real `sp server` on gVisor, one
# sandbox of $TEMPLATE for most cases, and this container as the user's
# machine, with ssh.
# shellcheck disable=SC2016 # what is in single quotes is the sandbox's to expand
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

# The node's template directory: the image below, and the two files Docker
# doesn't export over it.
root=/var/lib/safepit/templates/$TEMPLATE/rootfs
mkdir -p "$root" /tmp/ov && mount -t tmpfs tmpfs /tmp/ov && mkdir -p /tmp/ov/up/etc /tmp/ov/work
printf '127.0.0.1 localhost\n::1 localhost\n' > /tmp/ov/up/etc/hosts
: > /tmp/ov/up/etc/resolv.conf
mount -t overlay overlay -o lowerdir=/template,upperdir=/tmp/ov/up,workdir=/tmp/ov/work "$root" || exit 1

for _ in $(seq 100); do [ -s /shared/ca.pem ] && break; sleep 0.1; done
cat /etc/ssl/certs/ca-certificates.crt /shared/ca.pem > /tmp/roots.pem
# The provider has a private address here. Pausing after 10 s is for idle().
SSL_CERT_FILE=/tmp/roots.pem sp server --runtime=gvisor --listen=127.0.0.1:8080 --tls=off --public-url=http://127.0.0.1:8080 \
  --egress-allow-private --data-dir=/var/lib/safepit --idle-timeout=10s -v > /tmp/server.log 2>&1 &
for _ in $(seq 100); do curl -fsS http://127.0.0.1:8080/healthz >/dev/null 2>&1 && break; sleep 0.2; done
key="$(sp key create --name probe --data-dir=/var/lib/safepit 2>/dev/null | grep -o 'sp_[A-Za-z0-9_-]*' | head -1)"
export SAFEPIT_API_KEY="$key" SAFEPIT_URL=http://127.0.0.1:8080
printf 'REAL-anthropic' | sp secret set anthropic --provider anthropic --data-dir=/var/lib/safepit

size=()
[ "$TEMPLATE" = desktop ] || [ "$TEMPLATE" = t3os ] && size=(--vcpus 2 --memory 4G --disk 20G)
id="$(sp create --template "$TEMPLATE" "${size[@]}" --timeout 1h --secret anthropic)" || { tail -20 /tmp/server.log; exit 1; }
api() { curl -sS -X "$1" -H "Authorization: Bearer $key" "$SAFEPIT_URL/v1/sandboxes/$2"; }
state() { api GET "$1" | jq -r .state; }
as_root() { sp exec --timeout 90s --shell "$1" "${2:-$id}" < /dev/null; }
# sshx is ssh as an editor runs it: without the shell's variables, so the key
# and the URL come from `sp login`.
sshx() { env -u SAFEPIT_API_KEY -u SAFEPIT_URL timeout 180 ssh -o BatchMode=yes "$@"; }

fails=0
ok() { echo "ok    $1"; }
bad() { echo "FAIL  $1"; fails=$((fails + 1)); }
# is NAME WANT GOT
is() { if [ "$2" = "$3" ]; then ok "$1"; else bad "$1: want '$2', got '$3'"; fi; }
# reached NAME PATH: the provider was asked for PATH, with the key of the host.
reached() {
  for _ in $(seq 100); do
    if grep -q "\"X-Api-Key\":\"from-host\".*\"path\":\"$2\"" /shared/requests.log; then ok "$1"; return; fi
    sleep 0.2
  done
  bad "$1: the provider never got $2 with the host's key"
}

config() {
  printf '%s\n' "$key" | sp login --url "$SAFEPIT_URL" > /dev/null 2>&1
  sp ssh-config --install 2> /tmp/ssh-config.err
  is "the block is in ~/.ssh/config" 1 "$(grep -c '^# safepit start$' ~/.ssh/config)"
  is "with the key, 0600" 600 "$(stat -c %a ~/.ssh/safepit_ed25519)"
  sp ssh-config --install 2> /tmp/ssh-config.err
  is "a second run changes nothing" "already up to date" "$(grep -o 'already up to date' /tmp/ssh-config.err)"
}

connect() {
  is "ssh logs in as dev, in its home" "dev /home/dev $id" "$(sshx "$id.safepit" 'echo "$(id -un) $HOME $SAFEPIT_SANDBOX_ID"')"
  # Debian's ssh hashes the names in known_hosts.
  is "the sandbox's host key is kept" 1 "$(ssh-keygen -F "$id.safepit" -f ~/.ssh/safepit_known_hosts | grep -vc '^#')"
  is "root may not log in" denied "$(sshx "root@$id.safepit" true > /dev/null 2>&1 && echo allowed || echo denied)"
}

terminal() {
  is "a terminal" "tty /dev/pts" "$(sshx -tt "$id.safepit" 'test -t 0 && test -t 1 && echo tty $(tty | cut -d/ -f1-3)' < /dev/null | tr -d '\r')"
}

copy() {
  head -c 5000000 /dev/urandom > /tmp/blob
  sum="$(sha256sum < /tmp/blob)"
  scp -q -o BatchMode=yes /tmp/blob "$id.safepit:/workspace/blob" 2>&1
  is "scp" "$sum" "$(sshx "$id.safepit" 'sha256sum < /workspace/blob')"
  printf 'put /tmp/blob /tmp/blob2\nget /tmp/blob2 /tmp/back\n' | sftp -q -o BatchMode=yes -b - "$id.safepit" > /dev/null 2>&1
  is "sftp, both ways" "$sum" "$(sha256sum < /tmp/back)"
}

forward() {
  sshx "$id.safepit" 'setsid -f python3 -m http.server 8000 --bind 127.0.0.1 --directory /workspace > /tmp/http.log 2>&1'
  # A job, not -f: this shell is PID 1 here, and would get the orphan.
  env -u SAFEPIT_API_KEY -u SAFEPIT_URL ssh -o BatchMode=yes -N -o ExitOnForwardFailure=yes -L 127.0.0.1:18000:127.0.0.1:8000 "$id.safepit" &
  local fwd=$! code
  for _ in $(seq 50); do
    code="$(curl -s -o /dev/null -w '%{http_code}' http://127.0.0.1:18000/blob)"
    [ "$code" = 200 ] && break
    sleep 0.2
  done
  is "-L to a server in the sandbox" 200 "$code"
  kill "$fwd" 2>/dev/null
  wait "$fwd" 2>/dev/null
}

many() {
  local pids=()
  for i in 1 2 3 4 5 6 7 8; do
    sshx "$id.safepit" "echo c$i" > "/tmp/c$i" 2>&1 &
    pids+=($!)
  done
  wait "${pids[@]}" # not a bare wait: sp server is a job of this shell too
  is "8 connections at once" "c1 c2 c3 c4 c5 c6 c7 c8" "$(cat /tmp/c1 /tmp/c2 /tmp/c3 /tmp/c4 /tmp/c5 /tmp/c6 /tmp/c7 /tmp/c8 | xargs)"
  is "the key is let in once" 1 "$(as_root 'grep -c safepit /home/dev/.ssh/authorized_keys')"
  is "one sshd" 1 "$(as_root 'pgrep -c -x -u dev sshd')"
}

# sshd since OpenSSH 9.8 (coding-agent has 10.0, desktop 9.6) refuses an
# address for a while after some 20 connections that end without
# authentication, and here every client has the same one: what dev-ssh does
# before each connection must not be one of them. The starts alone come first:
# they are quicker than ssh through the tunnel, and a penalty decays.
burst() {
  local i n pids good
  sshx "$id.safepit" true
  is "dev-ssh start, 40 times in a row" 40 \
    "$(as_root 'cat /home/dev/.ssh/authorized_keys > /tmp/key.pub; for i in $(seq 40); do dev-ssh start < /tmp/key.pub && echo ok; done | grep -c ok; rm /tmp/key.pub')"
  is "ssh right after them" dev "$(sshx "$id.safepit" 'id -un' 2>&1 | tail -n 1)"
  good=0
  for i in $(seq 40); do [ "$(sshx "$id.safepit" "echo c$i" 2>/dev/null)" = "c$i" ] && good=$((good + 1)); done
  is "40 connections, one at a time" 40 "$good"
  good=0
  for n in 0 1 2 3 4; do
    pids=()
    for i in 1 2 3 4 5 6 7 8; do sshx "$id.safepit" "echo b$n$i" > "/tmp/b$i" 2>/dev/null & pids+=($!); done
    wait "${pids[@]}"
    for i in 1 2 3 4 5 6 7 8; do [ "$(cat "/tmp/b$i")" = "b$n$i" ] && good=$((good + 1)); done
  done
  is "40 connections, 8 at a time" 40 "$good"
  is "sshd penalised nobody" 0 "$(as_root 'grep -c penalty /run/dev-ssh/sshd.log')"
}

agents() {
  local all="claude codex gemini opencode agy"
  [ "$TEMPLATE" = t3os ] && all="claude codex opencode t3"
  is "every agent starts in sh -lc" "$all" \
    "$(sshx "$id.safepit" 'sh -lc "for a in '"$all"'; do \$a --version >/dev/null 2>&1 && echo \$a; done"' | xargs)"
}

env_() {
  is "the session has exec's proxy and placeholder" \
    "$(sp exec --user dev --shell 'echo "$HTTPS_PROXY $ANTHROPIC_API_KEY"' "$id" < /dev/null)" \
    "$(sshx "$id.safepit" 'echo "$HTTPS_PROXY $ANTHROPIC_API_KEY"')"
  is "a request of the session goes through the proxy" 200 "$(sshx "$id.safepit" 'curl -s -o /dev/null -w "%{http_code}" -d "{}" https://api.anthropic.com/ssh-session/messages')"
  reached "with the host's key put on it" /ssh-session/messages
  is "~/.ssh/environment is 0600" 600 "$(as_root 'stat -c %a /home/dev/.ssh/environment')"
}

oauth() {
  printf 'sk-ant-oat01-PROBE-NOT-REAL\n' | sp agent login claude --setup-token > /dev/null 2>&1
  local other
  other="$(sp create --template "$TEMPLATE" "${size[@]}" --timeout 1h --agent-auth claude)" || { bad "create with --agent-auth claude"; return; }
  is "exec has the token" yes "$(as_root '[ -n "${CLAUDE_CODE_OAUTH_TOKEN:-}" ] && echo yes' "$other")"
  is "an SSH session doesn't" "[]" "$(sshx "$other.safepit" 'echo "[${CLAUDE_CODE_OAUTH_TOKEN:-}]"')"
  is "nor the disk" "" "$(as_root 'grep -rIl PROBE-NOT-REAL /home /etc /tmp /var/tmp /workspace /run/dev-ssh /root 2>/dev/null' "$other")"
  # Nor an argument: with SHELLOPTS=xtrace every bash of dev-ssh start, the
  # one setpriv runs as dev too, prints each command it runs as it runs it.
  # The pattern is written so that grep's own argv doesn't match it.
  as_root 'cat /home/dev/.ssh/authorized_keys > /tmp/key.pub' "$other"
  is "nor the arguments of dev-ssh start" "traced 0" \
    "$(as_root 'SHELLOPTS=xtrace dev-ssh start < /tmp/key.pub 2> /tmp/trace > /dev/null
      grep -q "setpriv .*start-as-dev" /tmp/trace && grep -q "^++* *running" /tmp/trace && echo -n "traced "
      grep -c "PROBE-NOT[-]REAL" /tmp/trace; rm /tmp/trace' "$other")"
  is "nor those of a process" "" "$(as_root 'grep -l "PROBE-NOT[-]REAL" /proc/[0-9]*/cmdline 2>/dev/null' "$other")"
  sp rm "$other" > /dev/null
}

fork() {
  local copy
  copy="$(api POST "$id/fork" | jq -r '.id // .sandboxes[0].id')"
  is "a fork's session has the fork's id" "$copy" "$(sshx "$copy.safepit" 'echo $SAFEPIT_SANDBOX_ID')"
  is "and its files" "$(sha256sum < /tmp/blob)" "$(sshx "$copy.safepit" 'sha256sum < /workspace/blob')"
  sp rm "$copy" > /dev/null
}

# A fork on gVisor breaks the open connections of its source without a word;
# the guest finds out through its pings, and the source pauses again.
# forkduring WHAT COMMAND: with an SSH session that runs COMMAND.
forkduring() {
  env -u SAFEPIT_API_KEY -u SAFEPIT_URL ssh -o BatchMode=yes "$id.safepit" "$2" > /dev/null 2>&1 &
  local open=$! copy
  sleep 5
  is "$1 runs before the fork" open "$(kill -0 "$open" 2>/dev/null && echo open || echo closed)"
  copy="$(api POST "$id/fork" | jq -r '.id // .sandboxes[0].id')"
  sp rm "$copy" > /dev/null
  sleep 5
  is "$1 is closed by it" closed "$(kill -0 "$open" 2>/dev/null && echo open || echo closed)"
  kill "$open" 2> /dev/null
  wait "$open" 2> /dev/null
  for _ in $(seq 120); do [ "$(state "$id")" = paused ] && break; sleep 1; done
  is "and the source pauses after it" paused "$(state "$id")"
}
forkopen() { forkduring "an idle session" 'sleep 300'; }
# A download that the fork cuts: the guest writes to the dead connection. On
# gVisor the guest finds out at once, so this passes with the guest-agent of
# c3df2f9 too (forkopen doesn't); a write that blocks is covered by
# TestTCPDeadClientIsDroppedWhileSending.
forkbusy() { forkduring "a download" 'cat /dev/zero'; }

# What dev plants under its home and in dev-ssh's directories doesn't make root
# touch a file or a process of root's. Each plant is checked to be in place
# first, and dev-ssh start to work without one: a start that fails for another
# reason would prove nothing. Needs config (the key).
planted() {
  local before pid key=/root/.ssh/safepit_ed25519.pub
  local look='stat -c "%U:%G %a %n" /run/victim /run/victim/*; cat /run/victim/*'
  as_dev() { sp exec --timeout 60s --user dev --shell "$1" "$id" < /dev/null; }
  start() { sp exec -i --timeout 60s --shell 'dev-ssh start' "$id" < "$key" 2>&1 | tail -n 1; }
  # victim: a fresh directory of root's, with two files of root's.
  victim() {
    as_root 'rm -rf /run/victim && mkdir -m 755 /run/victim && cd /run/victim &&
      for f in authorized_keys environment; do echo "of root" > $f; chmod 644 $f; done'
    before="$(as_root "$look")"
  }
  is "dev can't replace dev-ssh's directories" "" "$(as_dev 'for d in /etc /etc/ssh /run /usr/local/bin; do [ ! -w $d ] || echo $d; done')"
  is "dev-ssh start, with nothing planted" "" "$(start)"
  is "sshd runs, with its pid file and the key" yes "$(as_dev '[ -s /run/dev-ssh/sshd.pid ] && grep -q safepit ~/.ssh/authorized_keys && echo yes')"
  victim
  is "planted: ~/.ssh, to a directory of root's" yes "$(as_dev 'cd && mv .ssh .ssh.own && ln -s /run/victim .ssh && echo yes')"
  echo "      start: $(start)"
  is "a planted ~/.ssh" "$before" "$(as_root "$look")"
  victim
  is "planted: authorized_keys, to a file of root's" yes \
    "$(as_dev 'cd && rm .ssh && mv .ssh.own .ssh && mv .ssh/authorized_keys .ssh/own && ln -s /run/victim/authorized_keys .ssh/authorized_keys && echo yes')"
  echo "      start: $(start)"
  is "a planted authorized_keys" "$before" "$(as_root "$look")"
  victim
  is "planted: environment, to a file of root's" yes "$(as_dev 'cd ~/.ssh && rm authorized_keys && mv own authorized_keys && ln -sf /run/victim/environment environment && echo yes')"
  echo "      start: $(start)"
  is "a planted environment" "$before" "$(as_root "$look")"
  victim
  is "planted: environment, to a directory of root's" yes "$(as_dev 'ln -sfn /run/victim ~/.ssh/environment && [ -L ~/.ssh/environment ] && echo yes')"
  echo "      start: $(start)"
  is "a planted environment, to a directory" "$before" "$(as_root "$look")"
  pid="$(as_root 'setsid sleep 600 > /dev/null 2>&1 & echo $!')"
  is "planted: a pid of root's in sshd.pid" yes "$(as_dev "cp /run/dev-ssh/sshd.pid /tmp/own.pid && echo $pid > /run/dev-ssh/sshd.pid && echo yes")"
  as_root 'dev-ssh stop'
  is "stop doesn't end root's process" alive "$(as_root "kill -0 $pid && echo alive")"
  as_root "kill $pid; rm -r /run/victim"
  as_dev 'cat /tmp/own.pid > /run/dev-ssh/sshd.pid'
  as_root 'dev-ssh stop; sleep 1; dev-ssh status'
  is "and ends sshd" "" "$(as_root 'pgrep -x -u dev sshd')"
  as_dev 'setsid -f python3 -m http.server 22 --bind 127.0.0.1 > /dev/null 2>&1; sleep 2'
  is "a server of dev's on port 22 isn't taken for sshd" "dev-ssh: start: something else listens on 127.0.0.1:22" "$(start)"
  as_dev 'pkill -f "[h]ttp.server 22"; sleep 1'
  is "ssh works again" dev "$(sshx "$id.safepit" 'id -un')"
}

idle() {
  sshx "$id.safepit" 'sleep 25' &
  local open=$!
  sleep 18
  is "an open SSH session keeps it running" running "$(state "$id")"
  wait "$open"
  for _ in $(seq 80); do [ "$(state "$id")" = paused ] && break; sleep 0.5; done
  is "it pauses once nobody is connected" paused "$(state "$id")"
  is "ssh wakes it" "dev" "$(sshx "$id.safepit" 'id -un')"
}

# The server that T3 Code runs in the sandbox, from the image: nothing here
# reaches the releases of T3 Code. It needs a login shell for its PATH, as T3 Code
# gives it, and T3 Code reaches it with -L.
t3code() {
  sshx "$id.safepit" 'exec bash -l -c "setsid -f t3 serve --host 127.0.0.1 --port 3773 --base-dir ~/.t3 > /tmp/t3.log 2>&1 < /dev/null"'
  env -u SAFEPIT_API_KEY -u SAFEPIT_URL ssh -o BatchMode=yes -N -o ExitOnForwardFailure=yes -L 127.0.0.1:13773:127.0.0.1:3773 "$id.safepit" &
  local fwd=$! code
  for _ in $(seq 100); do
    code="$(curl -s -o /dev/null -w '%{http_code}' http://127.0.0.1:13773/)"
    [ "$code" = 200 ] && break
    sleep 0.3
  done
  is "the server of T3 Code answers through -L" 200 "$code"
  kill "$fwd" 2>/dev/null
  wait "$fwd" 2>/dev/null
  as_root 'pkill -u dev -f "[t]3 serve"'
}

# The screen of t3os: through its MCP server, and the page that `sp desktop` opens.
screen() {
  sp cp /probe/mcp.py "$id:/tmp/mcp.py"
  is "an agent starts the screen, opens Chrome and sees it" "True True image" "$(as_root 'python3 /tmp/mcp.py https://api.anthropic.com/screen' | xargs)"
  reached "Chrome trusts the CA, the host adds the key" /screen
  local link
  link="$(sp desktop "$id")"
  is "sp desktop prints the link of the same screen" "http 1" "${link%%:*} $(as_root 'pgrep -c -x Xvnc')"
  as_root 'setpriv --reuid dev --regid dev --init-groups env HOME=/home/dev desktop stop'
}

[ "$TEMPLATE" = t3os ] && more="t3code screen"
cases="${CASES:-config connect terminal copy forward many burst agents env_ ${more:-} oauth planted fork idle forkopen forkbusy}"
for c in $cases; do s=$(date +%s); echo "=== $c"; "$c"; echo "      $(($(date +%s) - s)) s"; done
if [ "$fails" != 0 ]; then
  echo "--- sshd log"; as_root 'tail -n 20 /run/dev-ssh/sshd.log' 2>&1
  echo "--- server log"; grep -iE 'warn|error' /tmp/server.log | tail -20
fi
[ "$fails" = 0 ]
