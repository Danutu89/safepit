#!/bin/bash
# Runs inside the node container of probe.sh: a real `sp server` on gVisor and
# one sandbox per CLI, each with a placeholder key inside and a (fake) real one
# on the host. Prints one block per case.
set -uo pipefail

CG=/sys/fs/cgroup
if [ -z "${IN_NS:-}" ]; then
  # A cgroup with children has no processes of its own.
  mkdir $CG/node && echo $$ > $CG/node/cgroup.procs && echo '+cpu +memory +pids' > $CG/cgroup.subtree_control || exit 1
  IN_NS=1 exec unshare --user --map-users 0,0,65536 --map-groups 0,0,65536 --mount --pid --fork --mount-proc bash "$0"
fi

# The device filter is an eBPF program, which needs privileges on the host; the
# CPU and memory limits don't. A real node keeps runsc's default (enforce).
mkdir -p /tmp/bin
printf '#!/bin/sh\nexec /usr/local/bin/runsc --device-cgroup=best-effort "$@"\n' > /tmp/bin/runsc
chmod +x /tmp/bin/runsc
export PATH=/tmp/bin:$PATH

for _ in $(seq 100); do [ -s /shared/ca.pem ] && break; sleep 0.1; done
cat /etc/ssl/certs/ca-certificates.crt /shared/ca.pem > /tmp/roots.pem

SSL_CERT_FILE=/tmp/roots.pem sp server --runtime=gvisor --listen=127.0.0.1:8080 --tls=off \
  --data-dir=/var/lib/safepit --idle-timeout=0 -v > /tmp/server.log 2>&1 &
for _ in $(seq 100); do curl -fsS http://127.0.0.1:8080/healthz >/dev/null 2>&1 && break; sleep 0.2; done
SAFEPIT_API_KEY="$(sp key create --name probe --data-dir=/var/lib/safepit 2>/dev/null | grep -o 'sp_[A-Za-z0-9_-]*' | head -1)"
export SAFEPIT_API_KEY SAFEPIT_URL=http://127.0.0.1:8080

HOSTS='"api.anthropic.com","api.openai.com","generativelanguage.googleapis.com","openrouter.ai"'
for p in anthropic openai gemini openrouter; do
  printf 'REAL-%s' "$p" | sp secret set "$p" --provider "$p" --data-dir=/var/lib/safepit
done

# try NAME SECRET SCRIPT: the sandbox has the secret, and from it the variables
# with the placeholder.
try() {
  echo "=== $1"
  local id
  id="$(curl -sS -H "Authorization: Bearer $SAFEPIT_API_KEY" -H 'Content-Type: application/json' "$SAFEPIT_URL/v1/sandboxes" -d "{
    \"template\":\"coding-agent\",\"timeout_sec\":600,
    \"egress\":{\"allow_domains\":[$HOSTS],\"block_private\":false,\"credentials\":[{\"secret\":\"$2\"}]}}" | tee /tmp/create.json | jq -r .id)"
  if [ -z "$id" ] || [ "$id" = null ]; then cat /tmp/create.json; tail -20 /tmp/server.log; return; fi
  local from logfrom; from=$(wc -l < /shared/requests.log)
  logfrom=$(wc -l < /tmp/server.log)
  timeout 150 sp exec --timeout 120s --cwd /workspace --shell "$3" "$id" < /dev/null > /tmp/out 2>&1
  echo "exit=$? answer=$(grep -c PROBE-OK /tmp/out)"
  tail -n 15 /tmp/out | cut -c1-400
  tail -n +$((from + 1)) /shared/requests.log > /tmp/seen
  echo "keys: from-host=$(grep -c from-host /tmp/seen) placeholder=$(grep -c '"placeholder"' /tmp/seen)"
  echo "--- upstream saw"; cut -c1-500 /tmp/seen | sort | uniq -c
  echo "--- refused"; tail -n +$((logfrom + 1)) /tmp/server.log | grep -i egress | grep -io 'host=[^ ]*\|reason=.*' | paste -d' ' - - | sort | uniq -c
  sp rm "$id" >/dev/null 2>&1
}

# The same through the CLI, with no agent: what the sandbox has of the key.
cli() {
  echo "=== cli"
  local id
  id="$(sp create --template coding-agent --timeout 10m --secret openai)" || return
  sp exec --shell 'echo "OPENAI_API_KEY=$OPENAI_API_KEY CODEX_API_KEY=$CODEX_API_KEY"
    ! grep -rls REAL- /proc/[0-9]*/environ /etc /root /home /tmp /workspace' "$id" < /dev/null
  echo "exit=$? (0: no real key inside)"
  sp rm "$id" >/dev/null 2>&1
}

# The toolchains and the databases of the template.
tools() {
  echo "=== tools"
  local id
  id="$(sp create --template coding-agent --timeout 10m)" || return
  sp exec --timeout 120s --shell 'set -e
    node --version; python3 --version; go version; git --version; rg --version | head -1; gcc --version | head -1
    claude --version; codex --version; gemini --version; opencode --version; agy --version
    git init -q /tmp/src && git -C /tmp/src -c user.name=p -c user.email=p@p commit -q --allow-empty -m one
    cd /workspace && git clone -q /tmp/src . && git status --short && git log --oneline && rm -rf .git && echo "git in /workspace ok" || { echo "FAIL  git as root in /workspace"; exit 1; }
    mkdir -p /workspace/t && cd /workspace/t
    printf "package main\nfunc main() { println(\"go ok\") }\n" > main.go && go run main.go
    python3 -m venv v && v/bin/python -c "print(\"venv ok\")"
    dev-services status || true
    a=$(date +%s%N); dev-services start; echo "started in $((($(date +%s%N) - a) / 1000000)) ms"
    dev-services status
    psql postgres://root@127.0.0.1:5432/app -Atc "create table t(n int); insert into t select generate_series(1,1000); select sum(n), version() from t"
    redis-cli -h 127.0.0.1 set k v; redis-cli -h 127.0.0.1 get k
    dev-services stop; dev-services status || true' "$id" < /dev/null
  echo "exit=$?"
  sp rm "$id" >/dev/null 2>&1
}

# limits ARGS...: what a sandbox made with ARGS sees, what its cgroup says, how
# much CPU four busy loops get, and what happens to a process that writes 1 GiB.
limits() {
  echo "--- sp create --template coding-agent $*"
  local id cg a b
  id="$(sp create --template coding-agent --timeout 10m "$@")" || return
  cg="$(find $CG -type d -name "*$id*" | head -1)"
  echo "cgroup: cpu.max=$(cat "$cg/cpu.max") memory.max=$(($(cat "$cg/memory.max") >> 20)) MiB swap.max=$(cat "$cg/memory.swap.max")"
  sp exec --shell 'echo "inside: nproc=$(nproc) $(grep MemTotal /proc/meminfo)"' "$id" < /dev/null
  sp exec --shell 'for i in 1 2 3 4; do timeout 7 sh -c "while :; do :; done" & done; wait' "$id" < /dev/null > /dev/null 2>&1 &
  sleep 1.5
  a=$(awk '/^usage_usec/ {print $2}' "$cg/cpu.stat"); sleep 4; b=$(awk '/^usage_usec/ {print $2}' "$cg/cpu.stat")
  echo "4 busy loops used $(awk "BEGIN {printf \"%.2f\", ($b - $a) / 4e6}") CPUs"
  wait $!
  sp exec --timeout 30s --shell 'python3 -c "b = b\"x\" * (1 << 30); print(\"1 GiB: allocated\")"' "$id" < /dev/null 2>&1 | tail -2
  echo "exit=${PIPESTATUS[0]}"
  sp exec --shell 'echo "still alive"' "$id" < /dev/null
  echo "exit=$?"
  sleep 3 # for the state to reach the gateway
  sp ls --json | grep -A20 "\"$id\"" | grep -E '"state(_reason)?"' | head -2
  [ ! -d "$cg" ] || echo "swap: max=$(cat "$cg/memory.swap.max") peak=$(($(cat "$cg/memory.swap.peak") >> 20)) MiB"
  sp rm "$id" >/dev/null 2>&1
}

# What Claude Code draws first in a terminal, with the template's ~/.claude.json
# and, to show that the check can fail, without it. The welcome screens come only
# after a connection check, which also needs platform.claude.com. The proxy has no
# key for that host and passes its TLS through, so the sandbox needs the probe's CA.
first_screen='(cat "$NODE_EXTRA_CA_CERTS"; echo "'"$(cat /shared/ca.pem)"'") > /tmp/cas.pem
export NODE_EXTRA_CA_CERTS=/tmp/cas.pem
first() {
  sleep 12 | timeout 12 script -qec "stty cols 100 rows 40; claude" /dev/null 2>/dev/null | tr -d " \r" |
    sed "s/\x1b\[[0-9;?]*[a-zA-Z]//g" | grep -aoiE "trustthisfolder|darkmode|lightmode|textstyle|unabletoconnect" | tr A-Z a-z | sort -u | xargs
}
echo "first screen: $(first)"
rm ~/.claude.json
echo "without ~/.claude.json: $(first)"'

cases="${CASES:-tools limits cli claude-start claude claude-auto codex codex-openai-key codex-https gemini opencode opencode-openai openrouter}"
for c in $cases; do case $c in
  cli) cli ;;
  tools) tools ;;
  limits) echo "=== limits"; limits; limits --vcpus 1 --memory 512M ;;
  claude-start) HOSTS="$HOSTS,\"platform.claude.com\"" try "$c" anthropic "$first_screen" ;;
  claude) try "$c" anthropic 'claude -p "say hi"' ;;
  claude-auto) try "$c" anthropic 'claude --dangerously-skip-permissions -p "say hi"' ;;
  codex) try "$c" openai 'codex exec --skip-git-repo-check "say hi"' ;;
  codex-openai-key) try "$c" openai 'env -u CODEX_API_KEY codex exec --skip-git-repo-check "say hi"' ;;
  codex-https) try "$c" openai 'codex exec --skip-git-repo-check -c model_provider=safepit -c "model_providers.safepit={name=\"OpenAI\",base_url=\"https://api.openai.com/v1\",env_key=\"OPENAI_API_KEY\",wire_api=\"responses\",supports_websockets=false}" "say hi"' ;;
  gemini) try "$c" gemini 'gemini --skip-trust --yolo -p "say hi"' ;;
  opencode) try "$c" anthropic 'opencode run -m anthropic/claude-sonnet-5 "say hi"' ;;
  opencode-openai) try "$c" openai 'opencode run -m openai/gpt-5 "say hi"' ;;
  openrouter) try "$c" openrouter 'opencode run -m openrouter/anthropic/claude-sonnet-5 "say hi"' ;;
esac; done
[ -z "${KEEP_LOG:-}" ] || tail -40 /tmp/server.log
