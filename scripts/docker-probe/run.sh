#!/bin/bash
# The init of the machine boot.sh boots: a node with Firecracker, one sandbox
# with Docker, and one line per check.
# shellcheck disable=SC2016 # the sandbox expands them
set -uo pipefail
export PATH=/probe:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin HOME=/root
trap 'sync; echo o > /proc/sysrq-trigger; sleep 60' EXIT
mount -t proc proc /proc; mount -t sysfs sysfs /sys
mountpoint -q /dev || mount -t devtmpfs devtmpfs /dev
mkdir -p /dev/pts /dev/shm; mount -t devpts devpts /dev/pts; mount -t tmpfs tmpfs /dev/shm
mount -t tmpfs tmpfs /run; mount -t cgroup2 cgroup2 /sys/fs/cgroup
# shellcheck source=/dev/null
. /probe/settings
modprobe virtio_net; ip link set lo up
nic="$(basename "$(ls -d /sys/class/net/e*)")"
ip link set "$nic" up; ip addr add 10.0.2.15/24 dev "$nic"; ip route add default via 10.0.2.2
echo nameserver 10.0.2.3 > /etc/resolv.conf
printf '127.0.0.1 localhost\n10.0.2.2 api.anthropic.com api.openai.com generativelanguage.googleapis.com\n' > /etc/hosts
[ -c /dev/kvm ] || { echo "no /dev/kvm"; exit 1; }

cat /etc/ssl/certs/ca-certificates.crt /probe/ca.pem > /tmp/roots.pem
SSL_CERT_FILE=/tmp/roots.pem sp server --runtime=firecracker --listen=127.0.0.1:8080 --tls=off \
  --data-dir=/var/lib/safepit --idle-timeout=0 -v > /tmp/server.log 2>&1 &
for _ in $(seq 150); do curl -fs http://127.0.0.1:8080/healthz >/dev/null && break; sleep 0.2; done
SAFEPIT_API_KEY="$(sp key create --name probe --data-dir=/var/lib/safepit 2>/dev/null | grep -o 'sp_[A-Za-z0-9_-]*' | head -1)"
export SAFEPIT_API_KEY SAFEPIT_URL=http://127.0.0.1:8080
printf REAL-anthropic | sp secret set anthropic --provider anthropic --data-dir=/var/lib/safepit

HUB=registry-1.docker.io,auth.docker.io,production.cloudflare.docker.com,production.cloudfront.docker.com
api() { curl -sS -H "Authorization: Bearer $SAFEPIT_API_KEY" "$SAFEPIT_URL/v1/sandboxes$1" "${@:2}"; }
failed=0
# ok NAME WANT SCRIPT [ID]: the script, run in the sandbox, prints WANT.
ok() {
  local out from=$SECONDS
  out="$(sp exec --user "${user:-root}" --timeout 240s --shell "$3" "${4:-$id}" < /dev/null 2>&1)"
  if grep -qE -- "$2" <<< "$out"; then echo "ok    $1 ($((SECONDS - from)) s)"
  else echo "FAIL  $1 ($((SECONDS - from)) s): want $2"; tail -n 25 <<< "$out" | cut -c1-400; failed=1; fi
}
id=
# Emulated, a boot sometimes takes longer than the node waits.
for _ in 1 2 3; do
  [ "$CASES" != go ] || break # they make their own
  id="$(api "" -d "{
    \"template\":\"$TEMPLATE\",\"vcpus\":2,\"memory_mib\":2048,\"timeout_sec\":3600,
    \"egress\":{\"allow_domains\":[\"${HUB//,/\",\"}\",\"cdn.alpinelinux.org\",\"api.anthropic.com\"],
    \"block_private\":false,\"credentials\":[{\"secret\":\"anthropic\"}]}}" | tee /tmp/create.json | jq -r '.id // empty')"
  [ -n "$id" ] && break
  cat /tmp/create.json
done
[ -n "$id" ] || [ "$CASES" = go ] || { grep ^time= /tmp/server.log | tail -30; exit 1; }
echo "sandbox after ${SECONDS} s"

for c in ${CASES:-disk direct start run build net compose port limit key fork stop}; do case $c in
  direct) # programs that don't know the proxy: no variables at all
    ok "without the proxy variables an allowed host answers" '^200$' 'env -i curl -s -o /dev/null -w "%{http_code}\n" https://cdn.alpinelinux.org/alpine/'
    ok "and no other" '^000 (35|56)$' 'env -i curl -s -o /dev/null -w "%{http_code} " https://example.com/; echo "$?"'
    ok "nor an address" '^000 (52|56)$' 'env -i curl -s -m 20 -o /dev/null -w "%{http_code} " http://1.1.1.1/; echo "$?"'
    ok "UDP and private addresses fail at once" '^7 .*Network is unreachable' 'env -i curl -s -m 5 http://10.9.9.9/; echo "$? $(bash -c "exec 3<>/dev/udp/1.1.1.1/443" 2>&1 | tr "\n" " ")"' ;;
  start)
    ok "nothing runs before it is asked" 'docker down' 'dev-docker status'
    ok "Docker starts" 'docker up' 'dev-docker start && dev-docker status'
    ok "with overlayfs and cgroup v2" '^overlayfs 2$' 'docker info -f "{{.Driver}} {{.CgroupVersion}}"'
    ok "only bridges beside loopback" '^docker0 lo $' 'ls /sys/class/net | tr "\n" " "' ;;
  run) ok "an image is pulled and runs" '^hello from 3\.' 'docker run --rm alpine:3 sh -c "echo hello from \$(cat /etc/alpine-release)"' ;;
  build) ok "an image is built, with packages" '^curl 8' 'mkdir -p /tmp/b && cd /tmp/b && printf "FROM alpine:3\nRUN apk add --no-cache curl busybox-extras\n" > Dockerfile &&
    docker build -t mine . && docker run --rm mine curl --version' ;;
  net) # the image of build: Alpine's own wget can't do HTTPS through a proxy
    ok "a container reaches an allowed host" '^200$' 'docker run --rm mine curl -s -o /dev/null -w "%{http_code}\n" https://cdn.alpinelinux.org/alpine/'
    ok "and no other" '^403 000$' 'docker run --rm mine curl -s -o /dev/null -w "%{http_connect} %{http_code}\n" https://example.com/'
    ok "nor without the proxy" 'exit=(52|56)' 'docker run --rm mine curl -s --noproxy "*" -m 20 http://1.1.1.1/; echo "exit=$?"'
    ok "a container without the proxy reaches an allowed host" '^200$' 'docker run --rm mine curl -s --noproxy "*" -m 60 -o /dev/null -w "%{http_code}\n" https://cdn.alpinelinux.org/alpine/' ;;
  compose) ok "Compose: services find each other by name" 'from web' 'mkdir -p /tmp/c && cd /tmp/c && cat > compose.yaml <<EOF
services:
  web:
    image: mine
    command: sh -c "echo from web > /tmp/index.html; httpd -f -h /tmp"
  client:
    image: mine
    depends_on: [web]
    command: sh -c "curl -s --retry 9 --retry-connrefused --retry-delay 1 http://web/; curl -s -o /dev/null -w \"outside %{http_code}\" https://cdn.alpinelinux.org/"
EOF
    docker compose up --abort-on-container-exit --exit-code-from client; docker compose down'
    ok "and still reach an allowed host" 'outside 200' 'cd /tmp/c && docker compose -f - run --rm client < compose.yaml; docker compose down' ;;
  port)
    ok "a published port answers in the sandbox" 'served' 'docker run -d --name srv -p 8000:80 mine sh -c "echo served > /tmp/index.html; httpd -f -h /tmp" && sleep 3 && curl -s http://127.0.0.1:8000/'
    ok "and not at an address outside" '^(52|56)$' 'env -i curl -s -m 20 http://1.1.1.1:8000/; echo "$?"'
    url="$(api "/$id/preview/8000" | jq -r .url)"
    got="$(curl -s -H "Host: $(cut -d/ -f3 <<< "$url")" http://127.0.0.1:8080/)"
    if [ "$got" = served ]; then echo "ok    and on its preview URL"; else echo "FAIL  preview: $got"; failed=1; fi ;;
  limit) ok "a memory limit is kept" 'code=137' 'docker run --rm -m 32m alpine:3 tail /dev/zero; echo "code=$?"' ;;
  key) ok "a container gets the key only on the way out" '^200$' 'docker run --rm -v /etc/safepit/ca.pem:/ca.pem:ro mine curl -s -o /dev/null -w "%{http_code}\n" --cacert /ca.pem -H "x-api-key: sp-proxy-managed" https://api.anthropic.com/v1/messages -d "{}"' ;;
  fork)
    f="$(api "/$id/fork" -X POST | jq -r '.id // empty')"
    ok "a fork has the containers, running" 'served' 'curl -s http://127.0.0.1:8000/' "$f"
    ok "and its Docker works" '^again' 'docker run --rm alpine:3 echo again' "$f"
    sp rm "$f" >/dev/null 2>&1 ;;
  stop) ok "Docker stops" 'docker down' 'dev-docker stop && dev-docker status' ;;
  disk) ok "the disk has the size of the template" '^(19|20)G$' 'df -BG --output=size / | tail -1 | tr -d " "' ;;
  user) # desktop only
    user=dev ok "a command runs as dev" '^dev /home/dev$' 'echo "$(id -un) $HOME"'
    user=dev ok "sudo works" '^root$' 'sudo -n id -un'
    user=dev ok "dev starts and uses Docker" '^hello$' 'dev-docker start && docker run --rm alpine:3 echo hello'
    user=dev # for the cases after this one
    ;;
  services) # desktop only
    user=dev ok "Postgres and Redis" '^1PONG$' 'dev-services start >&2 && echo "$(psql -h 127.0.0.1 -tAc "select 1" app)$(redis-cli ping)"' ;;
  desktop) # desktop only
    sp desktop "$id" > /tmp/link
    ok "the desktop is drawn" 'xfwm4' 'pgrep -l xfwm4'
    got="$(curl -sL -c /tmp/jar -b /tmp/jar -o /dev/null -w '%{http_code}' --resolve "*:8080:127.0.0.1" "$(cat /tmp/link)")"
    if [ "$got" = 200 ]; then echo "ok    and its link opens"; else echo "FAIL  link: $got"; failed=1; fi ;;
  api) # desktop only: the desktop API, with a real terminal
    # shellcheck source=../desktop-probe/api.sh
    . /probe/api.sh
    DESKTOP_WAIT=300 desktop_api "$id" || failed=1 ;;
  agents) # coding-agent or desktop: the CLIs with a placeholder, and the keys put on by the host
    for p in openai gemini; do printf 'REAL-%s' $p | sp secret set $p --provider $p --data-dir=/var/lib/safepit > /dev/null; done
    a="$(api "" -d "{\"template\":\"$TEMPLATE\",\"vcpus\":2,\"memory_mib\":2048,\"timeout_sec\":3600,\"egress\":{\"block_private\":false,
      \"allow_domains\":[\"api.anthropic.com\",\"api.openai.com\",\"generativelanguage.googleapis.com\"],
      \"credentials\":[{\"secret\":\"anthropic\"},{\"secret\":\"openai\"},{\"secret\":\"gemini\"}]}}" | jq -r '.id // .')"
    user=dev ok "Claude Code gets an answer" 'PROBE-OK' 'cd /workspace && claude -p "say hi"' "$a"
    user=dev ok "Codex gets an answer" 'PROBE-OK' 'cd /workspace && codex exec --skip-git-repo-check "say hi"' "$a"
    user=dev ok "Gemini CLI gets an answer" 'PROBE-OK' 'cd /workspace && gemini --skip-trust --yolo -p "say hi"' "$a"
    user=dev ok "OpenCode gets an answer" 'PROBE-OK' 'cd /workspace && opencode run -m anthropic/claude-sonnet-5 "say hi"' "$a"
    ok "and no key is inside" '^none$' 'grep -rls "REAL"- /proc/[0-9]*/environ /etc /root /home /tmp /workspace 2>/dev/null || echo none' "$a"
    sp rm "$a" >/dev/null 2>&1 ;;
  go) # the tests of internal/runtime that need Firecracker, with this template as base
    mkdir -p /var/tmp/go/templates; ln -s /var/lib/safepit/vmlinux /var/tmp/go/vmlinux
    ln -s "/var/lib/safepit/templates/$TEMPLATE" /var/tmp/go/templates/base
    if (cd /tmp && SAFEPIT_TEST_FIRECRACKER_DATA=/var/tmp/go runtime.test -test.run "$TESTS" -test.v > /tmp/go.log 2>&1); then
      echo "ok    go tests: $(grep -c '^--- PASS' /tmp/go.log) passed, $(grep -c '^--- SKIP' /tmp/go.log) skipped"
    else echo "FAIL  go tests"; grep -v '^=== ' /tmp/go.log | tail -40; failed=1; fi ;;
  ssh) # coding-agent or desktop: sshd as dev, on Firecracker's kernel
    ok "port 22 isn't open to dev before" '^1024$' 'cat /proc/sys/net/ipv4/ip_unprivileged_port_start'
    sp ssh-config --install > /dev/null 2>&1
    got="$(timeout 600 ssh -o BatchMode=yes "$id.safepit" 'echo "$(id -un) $SAFEPIT_SANDBOX_ID"' 2> /tmp/ssh.err)"
    if [ "$got" = "dev $id" ]; then echo "ok    ssh logs in as dev"; else echo "FAIL  ssh: '$got'"; tail -5 /tmp/ssh.err; failed=1; fi
    got="$(timeout 600 ssh -o BatchMode=yes -tt "$id.safepit" 'test -t 0 && test -t 1 && echo tty' < /dev/null 2> /tmp/ssh.err | tr -d '\r')"
    if [ "$got" = tty ]; then echo "ok    with a terminal"; else echo "FAIL  terminal: '$got'"; tail -5 /tmp/ssh.err; failed=1; fi
    ok "dev-ssh opened port 22 to dev" '^22$' 'cat /proc/sys/net/ipv4/ip_unprivileged_port_start' ;;
  log) sp exec --shell 'cat /var/log/dockerd.log' "$id" < /dev/null | cut -c1-300 ;;
esac; done
[ -z "$id" ] || sp rm "$id" >/dev/null 2>&1
if [ $failed = 0 ]; then echo "PROBE OK (${SECONDS} s)"; else grep ^time= /tmp/server.log | tail -15 | cut -c1-300; echo "PROBE FAILED"; fi
