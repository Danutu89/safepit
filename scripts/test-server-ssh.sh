#!/bin/sh
# Checks a server that selfhost.sh --coding-agent installed on this machine: a
# coding-agent sandbox as an SSH host, the agents that editors start in it, and
# the download that T3 Code does there. It writes to ~/.ssh and to the
# configuration of sp, so it is for a machine made for the test (CI).
#
# Usage: sh scripts/test-server-ssh.sh

set -eu

[ -n "${CI:-}" ] || { echo "it changes ~/.ssh of this machine: set CI=1 if that is fine" >&2; exit 2; }

fail() { echo "FAIL: $*" >&2; exit 1; }

sudo cat /etc/safepit/api-key | sp login --url http://localhost:8080
sp ssh-config --install
id=$(sp create --template coding-agent --preset coding \
  --allow github.com,release-assets.githubusercontent.com --timeout 20m)
trap 'sp rm "$id" >/dev/null 2>&1 || true' EXIT
echo "sandbox $id"

on() { ssh -o BatchMode=yes -o ConnectTimeout=60 "$id.safepit" "$@"; }

[ "$(on id -un)" = dev ] || fail "the SSH session is not dev's"
[ "$(on uname -m)" = "$(uname -m)" ] || fail "another architecture"
for a in claude codex gemini opencode agy; do
  got=$(on "sh -lc '$a --version'" 2>&1 | tail -n 1) || fail "$a does not run: $got"
  echo "$a: $got"
done
on 'echo ok > /workspace/f && cat /workspace/f' | grep -qx ok || fail "/workspace is not dev's"

# T3 Code unpacks its runtime from a file of its releases.
size=$(on "curl -fsSL -o /tmp/t3 https://github.com/pingdotgg/t3code/releases/latest/download/latest-linux.yml && wc -c < /tmp/t3") ||
  fail "a file of a GitHub release can't be downloaded in the sandbox"
[ "$size" -gt 0 ] || fail "an empty download"
if on 'curl -fsS -m 10 https://example.com' >/dev/null 2>&1; then
  fail "the sandbox reaches a host that is not on its list"
fi
echo "coding-agent over SSH: OK"
