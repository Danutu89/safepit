#!/bin/bash
# The template github-runner on a server that selfhost.sh installed on this
# machine: the real runner of GitHub, started by `run` of a create as a service
# would start it, against a stand-in for GitHub (runner-probe/github.py). It
# measures the time from the request until the runner waits for a job, looks for
# its key where it must not be, compares two sandboxes, and tries in one what jobs
# need (runner-probe/probe.sh). Nothing is registered at GitHub and no job runs.
#
# It writes to /etc/hosts and to the configuration of sp, so it is for a machine
# made for the test (CI).
#
# Usage: bash scripts/test-server-runner.sh <github-runner-rootfs-amd64.ext4>
set -euo pipefail

[ -n "${CI:-}" ] || { echo "it changes /etc/hosts of this machine: set CI=1 if that is fine" >&2; exit 2; }
IMAGE=$1
HERE=$(cd "$(dirname "$0")" && pwd)
OUT=$(mktemp -d)
FAKE=http://github.test:8099

fail() {
  echo "FAIL: $*" >&2
  docker logs --tail 20 fake-github >&2 || true
  exit 1
}
note() { echo "$*" | tee -a "$OUT/summary"; }
ms() { echo $(($(date +%s%N) / 1000000)); }

sudo install -D -m 0644 "$IMAGE" /var/lib/safepit/templates/github-runner/rootfs.ext4
# The stand-in has an address of its own: a sandbox never reaches those of its node.
docker run -d --name fake-github -v "$HERE/runner-probe:/probe:ro" python:3-alpine python3 /probe/github.py serve 8099 > /dev/null
echo "$(docker inspect -f '{{.NetworkSettings.Networks.bridge.IPAddress}}' fake-github) github.test" | sudo tee -a /etc/hosts
# Two sandboxes of 8 GiB run at once below, on a runner with 16 GiB: a node gives out
# only what it has unless told otherwise, and these touch a fraction of their memory.
sudo sed -i 's|^SAFEPIT_EXTRA_ARGS=\(.*\)$|SAFEPIT_EXTRA_ARGS=\1 --memory-overcommit=2|' /etc/safepit/server.env
sudo grep -q -- '--memory-overcommit=2' /etc/safepit/server.env || fail "server.env has no SAFEPIT_EXTRA_ARGS"
sudo systemctl restart safepit-server
for _ in $(seq 100); do curl -fsS http://127.0.0.1:8080/healthz > /dev/null 2>&1 && break; sleep 0.3; done
sudo cat /etc/safepit/api-key | sp login --url http://127.0.0.1:8080
(umask 077 && printf 'Authorization: Bearer %s\n' "$(sudo cat /etc/safepit/api-key)" > "$OUT/auth")
api() { curl -sS -H @"$OUT/auth" -X "$1" "http://127.0.0.1:8080/v1/sandboxes$2" "${@:3}"; }

polls() { docker logs fake-github 2>/dev/null | grep -c 'GET /message' || true; }
# start <more JSON of the create>: a sandbox whose runner waits for a job, in $id,
# and how long that took, in $took. The configuration is made before the clock runs.
start() {
  python3 "$HERE/runner-probe/github.py" config "$FAKE" > "$OUT/config"
  jq -n --rawfile stdin "$OUT/config" --argjson more "$1" '{template: "github-runner", timeout_sec: 1800,
    egress: {allow_domains: ["*"], block_private: false},
    run: {cmd: ["github-runner"], stdin: $stdin, on_exit: {delete_after_sec: 0}}} * $more' > "$OUT/create"
  local before from first
  before=$(polls)
  from=$(ms)
  id=$(api POST "" -d @"$OUT/create" | tee "$OUT/answer" | jq -r '.id // empty')
  [ -n "$id" ] || return 1
  for _ in $(seq 1200); do [ "$(polls)" -gt "$before" ] && break; sleep 0.05; done
  first=$(docker logs fake-github 2>/dev/null | grep 'GET /message' | sed -n "$((before + 1))p")
  [ -n "$first" ] || fail "the runner of $id does not listen: $(sp exec "$id" -- sh -c 'tail -n 40 /home/runner/actions-runner/_diag/*.log' 2>&1)"
  grep -q 'disableUpdate=true' <<< "$first" || fail "it lets itself be updated: $first"
  took=$(($(awk '{printf "%d", $1 * 1000}' <<< "$first") - from))
}

# /healthz answers a moment before the node of the server is there.
n=0
until start '{}'; do
  n=$((n + 1))
  grep -q 'no ready node' "$OUT/answer" && [ "$n" -lt 40 ] || fail "create: $(cat "$OUT/answer")"
  sleep 0.5
done
trap 'for i in $(sp ls -q); do sp rm "$i" > /dev/null || true; done
  [ -z "${GITHUB_STEP_SUMMARY:-}" ] || { echo "\`\`\`"; cat "$OUT/summary"; echo "\`\`\`"; } >> "$GITHUB_STEP_SUMMARY"' EXIT
note "$(uname -m), $(nproc) CPUs ($(sed -n 's/^model name.*: //p' /proc/cpuinfo | head -n 1)), 2 vCPUs and 8 GiB for the sandbox"
kind() { if sp exec "$1" -- cat /proc/cmdline | grep -q 'safepit\.template=1'; then echo snapshot; else echo boot; fi; }
note "from the request to a runner that listens, the first of its size: $took ms ($(kind "$id"))"
sp rm "$id" > /dev/null

# The snapshot is made in the background after the first one.
made() { sudo journalctl -u safepit-server --no-pager | grep 'template snapshot .*template=github-runner' | tail -n 1; }
for _ in $(seq 120); do [ -z "$(made)" ] || break; sleep 1; done
case "$(made)" in *"snapshot ready"*) note "$(made | sed 's/.*INFO //')" ;; *) fail "no snapshot of the template after 2 minutes: $(made)" ;; esac
times=
for _ in 1 2 3 4 5; do
  start '{}' || fail "create: $(cat "$OUT/answer")"
  [ "$(kind "$id")" = snapshot ] || fail "it booted: there is no snapshot of the template. $(sudo journalctl -u safepit-server -n 30 --no-pager | grep -i template)"
  times="$times $took"
  sp rm "$id" > /dev/null
done
note "then, from the snapshot with Docker running, ms:$times"

# Two at once are copies of one machine and must not look like it.
unique='cat /etc/machine-id; head -c 16 /dev/urandom | od -An -tx1; docker create alpine:3 2>/dev/null; hostname; date +%s'
start '{}' || fail "create: $(cat "$OUT/answer")"; a=$id
start '{}' || fail "create: $(cat "$OUT/answer")"; b=$id
for i in "$a" "$b"; do sp exec "$i" -- docker pull -q alpine:3 > /dev/null; sp exec --shell "$unique" "$i" > "$OUT/$i"; done
[ "$(wc -l < "$OUT/$a")" = 5 ] || fail "what makes $a unique: $(cat "$OUT/$a")"
if [ "$(head -n 4 "$OUT/$a" "$OUT/$b" | grep -v '^==>\|^$' | sort | uniq -d | wc -l)" != 0 ]; then paste "$OUT/$a" "$OUT/$b"; fail "two sandboxes share something"; fi
drift=$(($(date +%s) - $(tail -n 1 "$OUT/$b"))); [ "${drift#-}" -le 5 ] || fail "the clock is $drift s off"
note "two sandboxes: machine-id, random numbers, containers and names of their own"

# The key is in the files of the runner, and in no list of processes, no
# environment and nothing that the server keeps.
key=$(base64 -d < "$OUT/config" | jq -r '.[".credentials_rsaparams"]' | base64 -d | jq -r .d)
printf '%s\n%s\n' "$key" "$(head -c 60 "$OUT/config")" > "$OUT/key"
sp cp "$OUT/key" "$b:/root/key"
sp exec "$b" -- grep -qFf /root/key /home/runner/actions-runner/.credentials_rsaparams || fail "the runner has another key"
# Of grep itself the list has only the name of the file.
if sp exec --shell 'cat /proc/[0-9]*/cmdline /proc/[0-9]*/environ 2>/dev/null | tr "\0" "\n" | grep -cFf /root/key' "$b" | grep -qv '^0$'; then fail "the key is among the processes"; fi
sp exec "$b" -- rm /root/key
if sudo grep -rqFf "$OUT/key" --exclude-dir=vms --exclude-dir=templates /var/lib/safepit; then fail "the server keeps the key"; fi
if sudo journalctl -u safepit-server --no-pager | grep -qFf "$OUT/key"; then fail "the server logs the key"; fi

sp cp "$HERE/runner-probe/probe.sh" "$a:/tmp/probe.sh"
sp exec --user runner --timeout 20m "$a" -- bash /tmp/probe.sh | tee "$OUT/probe" || true # said at the end, with what comes next
[ "$(docker logs fake-github 2>/dev/null | grep -c 'GET /message')" -gt 8 ] || fail "no long poll came to its end"

sp rm "$b" > /dev/null

# How it ends: 2 without a configuration, 0 when the runner is done.
ended() { # <id>: the exit code of its command, once that has ended
  for _ in $(seq 120); do
    code=$(api GET "/$1" | jq -r '.run | select(.state != "running") | .exit_code')
    [ -z "$code" ] || { echo "$code"; return; }
    sleep 0.5
  done
}
id=$(api POST "" -d '{"template":"github-runner","timeout_sec":600,"run":{"cmd":["github-runner"],"stdin":"nothing","on_exit":{"delete_after_sec":300}}}' | jq -r '.id // empty')
[ -n "$id" ] || fail "no sandbox for a wrong configuration"
code=$(ended "$id")
[ "$code" = 2 ] || fail "a wrong configuration ends with ${code:-nothing}, not 2"
sp rm "$id" > /dev/null
start '{"run":{"on_exit":{"delete_after_sec":300}}}' || fail "create: $(cat "$OUT/answer")"
pid=$(api GET "/$id" | jq -r .run.pid)
curl -sS -H @"$OUT/auth" "http://127.0.0.1:8080/v1/sandboxes/$id/procs/$pid/log" > "$OUT/runner.log"
grep -q 'Listening for Jobs' "$OUT/runner.log" || fail "the runner does not say that it listens"
sp exec "$id" -- pkill -INT -x Runner.Listener
code=$(ended "$id")
[ "$code" = 0 ] || fail "a runner that is done ends with ${code:-nothing}, not 0"
sp rm "$id" > /dev/null
note "exit codes: 2 without a configuration, 0 when the runner is done"

# With delete_after_sec 0 the sandbox ends with the runner.
sp exec "$a" -- pkill -INT -x Runner.Listener || true # it may be gone before it answers
for _ in $(seq 120); do [ "$(api GET "/$a" -o /dev/null -w '%{http_code}')" = 404 ] && break; sleep 0.5; done
[ "$(api GET "/$a" -o /dev/null -w '%{http_code}')" = 404 ] || fail "the sandbox outlives its runner: $(api GET "/$a")"
grep -q '^PROBE OK' "$OUT/probe" || fail "the probe: $(grep '^FAIL' "$OUT/probe")"
note "what jobs need: $(grep -c '^ok' "$OUT/probe") checks passed"
echo "github-runner: OK"
