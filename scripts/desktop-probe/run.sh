#!/bin/bash
# Runs inside the node container of probe.sh: a real `sp server` on gVisor and
# one desktop sandbox for all the cases.
set -uo pipefail

CG=/sys/fs/cgroup
if [ -z "${IN_NS:-}" ]; then
  mkdir $CG/node && echo $$ > $CG/node/cgroup.procs && echo '+cpu +memory +pids' > $CG/cgroup.subtree_control || exit 1
  IN_NS=1 exec unshare --user --map-users 0,0,65536 --map-groups 0,0,65536 --mount --pid --fork --mount-proc bash "$0"
fi

mkdir -p /tmp/bin
printf '#!/bin/sh\nexec /usr/local/bin/runsc --device-cgroup=best-effort "$@"\n' > /tmp/bin/runsc
chmod +x /tmp/bin/runsc
export PATH=/tmp/bin:/probe/bin:$PATH

# What a node's template directory holds, without a copy of the image: the image
# below, and the two files Docker doesn't export over it.
root=/var/lib/safepit/templates/desktop/rootfs
mkdir -p $root /tmp/ov && mount -t tmpfs tmpfs /tmp/ov && mkdir -p /tmp/ov/up/etc /tmp/ov/work
printf '127.0.0.1 localhost\n::1 localhost\n' > /tmp/ov/up/etc/hosts
: > /tmp/ov/up/etc/resolv.conf
mount -t overlay overlay -o lowerdir=/template,upperdir=/tmp/ov/up,workdir=/tmp/ov/work $root || exit 1

for _ in $(seq 100); do [ -s /shared/ca.pem ] && break; sleep 0.1; done
cat /etc/ssl/certs/ca-certificates.crt /shared/ca.pem > /tmp/roots.pem
# The provider has a private address here. Pausing after 10 s is for idle().
SSL_CERT_FILE=/tmp/roots.pem sp server --runtime=gvisor --listen=0.0.0.0:8080 --tls=off --public-url="http://localhost:${HOLD:-8080}" \
  --egress-allow-private --data-dir=/var/lib/safepit --idle-timeout=10s -v > /tmp/server.log 2>&1 &
for _ in $(seq 100); do curl -fsS http://127.0.0.1:8080/healthz >/dev/null 2>&1 && break; sleep 0.2; done
SAFEPIT_API_KEY="$(sp key create --name probe --data-dir=/var/lib/safepit 2>/dev/null | grep -o 'sp_[A-Za-z0-9_-]*' | head -1)"
export SAFEPIT_API_KEY SAFEPIT_URL=http://127.0.0.1:8080
printf 'REAL-anthropic' | sp secret set anthropic --provider anthropic --data-dir=/var/lib/safepit

id="$(sp create --template desktop --vcpus 4 --memory 4G --disk 20G --timeout 1h --secret anthropic)" || { tail -20 /tmp/server.log; exit 1; }
as_dev() { sp exec --user dev --timeout 90s --shell "$1" "${2:-$id}" < /dev/null; }
api() { curl -sS -X "$1" -H "Authorization: Bearer $SAFEPIT_API_KEY" "$SAFEPIT_URL/v1/sandboxes/$2"; }
state() { api GET "$1" | jq -r .state; }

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

# desk: what a browser gets from the desktop's page. Usage: desk PATH CURL_ARGS...
desk() {
  local path="$1" host; shift
  host="$(sed -E 's#^http://([^/]+)/.*#\1#' /tmp/link)"
  curl -sS -o /dev/null -w '%{http_code}' -H "Host: $host" "$@" "http://127.0.0.1:8080$path" 2>/dev/null
}
ws=(-H 'Connection: Upgrade' -H 'Upgrade: websocket' -H 'Sec-WebSocket-Version: 13' -H 'Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==')
open_desktop() {
  sp desktop "$id" > /tmp/link || return 1
  origin="$(sed -E 's#^(http://[^/]+)/.*#\1#' /tmp/link)"
  desk "/$(sed -E 's#^http://[^/]+/##' /tmp/link)" -c /tmp/cookies >/dev/null
  cookie="$(awk '$6 ~ /safepit/ {print $6 "=" $7}' /tmp/cookies)"
}

page() {
  is "no token, no page" 401 "$(desk /)"
  is "the link opens the page" 200 "$(desk / -H "Cookie: $cookie")"
  is "the page gets the screen" 101 "$(desk /websockify -m 2 -H "Cookie: $cookie" "${ws[@]}" -H "Origin: $origin")"
  is "another page doesn't" 403 "$(desk /websockify -m 2 -H "Cookie: $cookie" "${ws[@]}" -H 'Origin: http://evil.example')"
  is "started twice, still one" 1 "$(as_dev 'desktop start; pgrep -c -x Xvnc')"
}

chrome() {
  as_dev 'DISPLAY=:1 setsid -f google-chrome https://api.anthropic.com/chrome >/tmp/chrome.log 2>&1'
  reached "Chrome trusts the CA, the host adds the key" /chrome
  is "Chrome's own sandbox is on" "2 separate" "$(as_dev 'p=$(pgrep -f type=renderer | head -1)
    [ "$(readlink /proc/$p/ns/user)" = "$(readlink /proc/self/ns/user)" ] && ns=shared || ns=separate
    echo "$(awk "/^Seccomp:/ {print \$2}" /proc/$p/status) $ns"')"
}

start_code='DISPLAY=:1 setsid -f code --remote-debugging-port=9333 --disable-workspace-trust --extensionDevelopmentPath=/tmp/probe /workspace >/tmp/code.log 2>&1'
# window PATH [ID]: the answer the window gets, once it is up. A request made in
# its first second may fail, so a failure counts only when it lasts.
window() {
  as_dev "failed=0; for i in \$(seq 60); do
    out=\$(node /tmp/window.mjs 9333 https://api.anthropic.com/$1 2>&1) && failed=\$((failed + 1))
    [ \"\$out\" = answered ] || [ \$failed = 5 ] && break; sleep 0.5; done; echo \"\$out\" | tail -n 1" "${2:-$id}"
}

code() {
  sp cp /probe/window.mjs "$id:/tmp/window.mjs"
  # An extension's requests are made by Node, not by the window.
  as_dev 'mkdir -p /tmp/probe && cd /tmp/probe &&
    echo "{\"name\":\"probe\",\"publisher\":\"probe\",\"version\":\"1.0.0\",\"engines\":{\"vscode\":\"^1.100.0\"},\"main\":\"./x.js\",\"activationEvents\":[\"*\"]}" > package.json &&
    echo "exports.activate = () => { fetch(\"https://api.anthropic.com/extension-fetch\"); require(\"https\").get(\"https://api.anthropic.com/extension-https\").on(\"error\", console.error); };" > x.js
    '"$start_code"
  is "VS Code's window trusts the CA" answered "$(window code-window)"
  reached "the host adds the key for the window" /code-window
  reached "and for an extension, with fetch" /extension-fetch
  reached "and with https" /extension-https
}

agent() {
  is "every agent starts as dev" "claude codex gemini opencode agy" \
    "$(as_dev 'for a in claude codex gemini opencode agy; do $a --version >/dev/null 2>&1 && echo $a; done' | xargs)"
  is "Claude Code skips its prompts as dev" PROBE-OK "$(as_dev 'cd /workspace && claude --dangerously-skip-permissions -p hi 2>&1 | tail -n 1')"
}

databases() {
  is "Postgres and Redis run as dev" "1 PONG" "$(as_dev 'dev-services start >/dev/null 2>&1; echo "$(psql -h 127.0.0.1 -d app -Atc "select 1") $(redis-cli ping)"; dev-services stop >/dev/null 2>&1')"
  is "Docker says that it needs Firecracker" "1 dev-docker: Docker needs a Firecracker sandbox" "$(as_dev 'out="$(dev-docker start 2>&1)"; echo "$? $out"' | cut -c1-48)"
}

api_actions() {
  # shellcheck source=api.sh
  . /probe/api.sh
  desktop_api "$id" || fails=$((fails + 1))
  open_desktop # it was stopped
}

fork() {
  local copy
  copy="$(api POST "$id/fork" | jq -r '.id // .sandboxes[0].id')"
  is "the fork has the desktop" "desktop up" "$(as_dev 'desktop status' "$copy")"
  is "and a CA of its own" different "$(if [ "$(as_dev 'cksum < /etc/safepit/ca.pem')" = "$(as_dev 'cksum < /etc/safepit/ca.pem' "$copy")" ]; then echo same; else echo different; fi)"
  if as_dev 'pgrep -x chrome >/dev/null'; then
    # It reads its policies again a few seconds after they change.
    as_dev 'for i in $(seq 10); do DISPLAY=:1 google-chrome https://api.anthropic.com/chrome-fork >/dev/null 2>&1; sleep 1; done' "$copy"
    reached "Chrome, still open in it, trusts that one" /chrome-fork
  fi
  if as_dev 'pgrep -x code >/dev/null'; then
    is "VS Code, still open in it, doesn't yet" "failed: TypeError: Failed to fetch" "$(window code-fork "$copy")"
    as_dev 'pkill -x code; for i in $(seq 50); do pgrep -x code >/dev/null || break; sleep 0.1; done
      '"$start_code" "$copy"
    is "VS Code trusts it once restarted" answered "$(window code-restarted "$copy")"
  fi
  sp rm "$copy" >/dev/null
}

idle() {
  desk /websockify -m 18 -H "Cookie: $cookie" "${ws[@]}" -H "Origin: $origin" >/dev/null
  is "an open page keeps it running" running "$(state "$id")"
  for _ in $(seq 80); do [ "$(state "$id")" = paused ] && break; sleep 0.5; done
  is "it pauses once the page is closed" paused "$(state "$id")"
  is "opening the page wakes it" 200 "$(desk / -H "Cookie: $cookie")"
  is "with the desktop still there" "desktop up" "$(as_dev 'desktop status')"
}

open_desktop || { tail -20 /tmp/server.log; exit 1; }
cases="${CASES:-page api_actions chrome code agent databases fork idle}"
for c in $cases; do s=$(date +%s); echo "=== $c"; "$c"; echo "      $(($(date +%s) - s)) s"; done
if [ -n "${HOLD:-}" ]; then
  printf '%s' "$SAFEPIT_API_KEY" > /tmp/key; echo "$id" > /tmp/id
  echo "holding"; sleep infinity
fi
[ "$fails" = 0 ]
