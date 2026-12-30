#!/bin/bash
# What a job of GitHub Actions needs, tried in a sandbox of the template
# github-runner by the user of the jobs, with the environment that the runner
# gives them. One line for each check. scripts/test-server-runner.sh runs it.
#
# Usage: probe.sh        (as runner, while a runner waits for a job)
set -uo pipefail

if [ -z "${PROBE:-}" ]; then
  mapfile -d '' -t vars < "/proc/$(pgrep -x Runner.Listener | head -n 1)/environ" || exit 1
  mapfile -t more < /home/runner/actions-runner/.env
  exec env -i "${vars[@]}" "${more[@]}" PROBE=1 bash "$0"
fi
cd "$(mktemp -d)" || exit 1

failed=0
# ok <name> <pattern> <script>: what it prints has a line with the pattern.
ok() {
  local out from=$SECONDS
  out=$(timeout 180 bash -c "$3" < /dev/null 2>&1)
  if grep -qE -- "$2" <<< "$out"; then echo "ok    $1 ($((SECONDS - from)) s)"
  else echo "FAIL  $1 ($((SECONDS - from)) s): want $2"; tail -n 20 <<< "$out" | cut -c1-300; failed=1; fi
}
# reach <name> <URL>: any answer over HTTP will do, only not one of the egress proxy.
reach() { ok "$1" '^[1-5][0-9][0-9] $' "curl -sS -m 30 --retry 2 -o /dev/null -w '%{http_code} %header{x-safepit-egress}\n' '$2'"; }

ok "the user of the jobs, with sudo" '^runner 1001 root$' 'echo "$(id -un) $(id -u) $(sudo -n id -un)"'
ok "no proxy in the environment" '^none$' 'env | grep -i _proxy= || echo none'
ok "what actions/setup-* look at" '^ubuntu24 /opt/hostedtoolcache /opt/hostedtoolcache$' 'echo "$ImageOS $RUNNER_TOOL_CACHE $AGENT_TOOLSDIRECTORY"'
ok "a machine-id" '^[0-9a-f]{32}$' 'cat /etc/machine-id'
ok "the tools" '^all$' 'for t in git git-lfs gh jq curl wget zip unzip zstd gcc g++ make python3 pip3 pipx node npm npx docker rsync ssh shellcheck; do command -v $t > /dev/null || { echo "no $t"; exit 1; }; done; echo all'
ok "their versions" '^node v' 'python3 --version; echo "node $(node --version)"; gh --version | head -n 1; git --version'

ok "Docker, already up" '^overlayfs 2$' 'docker info -f "{{.Driver}} {{.CgroupVersion}}"'
ok "Buildx and Compose" 'Docker Compose version' 'docker buildx version && docker compose version'
ok "an image from Docker Hub" '^hello$' 'docker run --rm alpine:3 echo hello'
ok "a container installs packages and reaches GitHub" '^200$' 'docker run --rm alpine:3 sh -c "apk add -q --no-cache curl && curl -sS -o /dev/null -w \"%{http_code}\n\" https://github.com/"'
ok "a container's program that knows no proxy" 'SSH-2.0' 'docker run --rm alpine:3 sh -c "sleep 2 | timeout 10 nc github.com 22 | head -n 1; nslookup github.com | tail -n 3"'

# As the runner starts the services of a job: a network, an alias, a port.
docker network create github_network_probe > /dev/null
docker run -d --name svc --network github_network_probe --network-alias redis -p 6379:6379 redis:7-alpine > /dev/null
ok "a service on localhost:<port>" 'PONG' 'for i in $(seq 30); do (exec 3<>/dev/tcp/localhost/6379; echo PING >&3; head -n 1 <&3) 2>/dev/null && exit; sleep 1; done'
ok "a service by its name, from the job's container" 'PONG' 'docker run --rm --network github_network_probe redis:7-alpine redis-cli -h redis ping'
ok "and a name outside, on that network" 'SSH-2.0' 'docker run --rm --network github_network_probe alpine:3 sh -c "sleep 2 | timeout 10 nc github.com 22 | head -n 1; nslookup github.com | tail -n 3"'
docker rm -f svc > /dev/null; docker network rm github_network_probe > /dev/null

ok "a build with BuildKit in a container, as setup-buildx-action makes it" 'built' 'printf "FROM alpine:3\nRUN apk add --no-cache jq && echo built > /x\nCMD cat /x\n" > Dockerfile
  docker buildx create --name probe --driver docker-container --use > /dev/null && docker buildx build --load -t mine . && docker run --rm mine; docker buildx rm probe > /dev/null'
ok "Compose" 'from web' 'mkdir -p c && cd c && printf "services:\n  web:\n    image: python:3-alpine\n    command: sh -c \"echo from web > /srv/index.html; cd /srv && python3 -m http.server 80\"\n  client:\n    image: alpine:3\n    depends_on: [web]\n    command: sh -c \"for i in 1 2 3 4 5 6 7 8 9; do wget -qO- http://web/ && exit; sleep 1; done\"\n" > compose.yaml
  docker compose up --abort-on-container-exit --exit-code-from client; docker compose down'

# Nothing here signs in: an answer is enough.
reach "the runner's messages" https://broker.actions.githubusercontent.com/
reach "the runner's jobs" https://pipelines.actions.githubusercontent.com/
reach "logs and artifacts" https://results-receiver.actions.githubusercontent.com/
reach "their storage" https://productionresultssa0.blob.core.windows.net/
reach "the API" https://api.github.com/
reach "ghcr.io" https://ghcr.io/v2/
ok "git over HTTPS" '^ok$' 'git clone -q --depth 1 https://github.com/actions/checkout && echo ok'
ok "git over SSH" 'Permission denied \(publickey\)' 'ssh -T -o StrictHostKeyChecking=accept-new -o ConnectTimeout=15 git@github.com'
ok "apt" '^hello' 'sudo apt-get update -qq && sudo apt-get install -y -qq hello > /dev/null && hello -g hello'
ok "npm" '^[0-9]+\.' 'npm init -y > /dev/null && npm install --no-audit --no-fund left-pad > /dev/null && node -p "require(\"left-pad/package.json\").version"'
ok "pip" '^ok$' 'python3 -m venv v && v/bin/pip install -q six && v/bin/python -c "import six; print(\"ok\")"'

# The programs of the actions themselves, as the runner calls them: with the
# defaults of their action.yml. Their caches need GitHub's service, so not those.
action() { # <name> <tag> <INPUT_X=value ...> <what to run with its PATH>
  echo "set -e; git -c advice.detachedHead=false clone -q --depth 1 --branch $2 https://github.com/actions/$1; mkdir -p t; : > path; : > envs; : > out
    export GITHUB_ACTIONS=true GITHUB_WORKSPACE=\$PWD GITHUB_PATH=\$PWD/path GITHUB_ENV=\$PWD/envs GITHUB_OUTPUT=\$PWD/out GITHUB_STATE=\$PWD/out RUNNER_TEMP=\$PWD/t
    export RUNNER_OS=Linux RUNNER_ARCH=X64 GITHUB_SERVER_URL=https://github.com GITHUB_API_URL=https://api.github.com
    env $3 INPUT_CHECK-LATEST=false INPUT_TOKEN= INPUT_ARCHITECTURE= node $1/dist/setup/index.js
    PATH=\$(tac path | paste -sd:):\$PATH; $4"
}
ok "actions/setup-node" '^v22\.' "$(action setup-node v7.2.0 'INPUT_NODE-VERSION=22 INPUT_PACKAGE-MANAGER-CACHE=false INPUT_ALLOW-ALPHA=false' 'node --version')"
ok "actions/setup-python" '^Python 3\.13\.' "$(action setup-python v7.1.0 'INPUT_PYTHON-VERSION=3.13 INPUT_UPDATE-ENVIRONMENT=true INPUT_ALLOW-PRERELEASES=false INPUT_FREETHREADED=false INPUT_MIRROR=https://raw.githubusercontent.com/actions/python-versions/main' 'python --version')"
ok "actions/setup-go, with a module" '^ok$' "$(action setup-go v7.1.0 'INPUT_GO-VERSION=1.26 INPUT_CACHE=false' 'go version && mkdir -p g && cd g && go mod init x && go get rsc.io/quote && echo ok')"

ok "private addresses stay blocked" '^blocked$' 'for h in 169.254.169.254 10.0.0.1; do curl -s -m 5 -o /dev/null http://$h/ && { echo "$h answers"; exit; }; done; echo blocked'
# What it says is only told: it depends on the kernel of the guest.
echo "note  programs of other processors (setup-qemu-action): $(docker run --privileged --rm tonistiigi/binfmt --install arm64 2>&1 | grep -oE '"linux/arm64"|cannot.*|no such.*' | head -n 1)"

# What the README says does not work. If one does by now, it is out of date.
ok "UDP has no way out" '^none$' 'timeout 5 bash -c "exec 3<>/dev/udp/1.1.1.1/443 && echo x >&3" 2>/dev/null && echo udp || echo none'
ok "no /dev/kvm" '^none$' '[ -e /dev/kvm ] && echo kvm || echo none'

[ "$failed" = 0 ] && echo "PROBE OK"
exit "$failed"
