#!/bin/sh
# Prints which parts of the CI a change needs, one "<area>=true|false" per line.
#
# Usage: sh scripts/ci-changes.sh [<base> <head>]     (commits on GitHub)
#        sh scripts/ci-changes.sh --files < names     (a list, for the test)
# Without a base, or when the list can't be had in full, everything is needed.

set -eu

REPO=${GITHUB_REPOSITORY:-Danutu89/safepit}
files=""
all=true

if [ "${1:-}" = --files ]; then
  files=$(cat)
  all=false
elif [ -n "${1:-}" ] && [ -n "${1##0000000*}" ]; then
  # Against the commit where the branch left its base. GitHub lists 300 files at most.
  if files=$(gh api "repos/$REPO/compare/$1...$2" --jq '
      if (.files | length) >= 300 or (.status != "ahead" and .status != "diverged") then error("too many") else . end
      | .files[] | .filename, (.previous_filename // empty)'); then
    all=false
  fi
fi

# What the checks themselves are made of.
ci='\.github/(workflows/ci\.yml|actions/.*)|scripts/ci-[a-z]*\.sh'
go='(cmd|internal)/.*|go\.(mod|sum)'

area() { # <name> <extended regular expression of whole paths>
  need=$all
  # Documentation in these directories is not part of any check.
  if printf '%s\n' "$files" | grep -v '\.md$' | grep -qxE "$ci|$2"; then need=true; fi
  echo "$1=$need"
}

area go "$go|(scripts|templates|deploy|sdk/testdata)/.*|Makefile|THIRD_PARTY_NOTICES"
area store "internal/store/.*|go\.(mod|sum)"
area snapshots "internal/snapshot/.*|go\.(mod|sum)"
area root "$go|templates/base/.*|scripts/(build-init|build-rootfs|selfhost)\.sh|Makefile"
area installer "scripts/(test-)?(install|install-cli|selfhost|node-install)\.sh|deploy/systemd/.*|internal/egress/presets\.go"
area typescript "$go|sdk/(typescript|testdata)/.*"
area python "$go|sdk/(python|testdata)/.*"
area packages "sdk/.*|scripts/(pack-sdks|test-packages)\.sh|scripts/(test_)?release\.py|LICENSE"
area image "deploy/docker/.*|scripts/test-image\.sh|Makefile"
area t3os "templates/t3os/.*|templates/coding-agent/(dev-ssh|dev-sshd_config|codex\.toml|claude-settings\.json)|templates/desktop/rootfs/.*|scripts/(build-rootfs|test-server-t3os)\.sh|scripts/ssh-probe/mcp\.py"
area navi "templates/(navi|coding-agent|docker)/.*|templates/desktop/rootfs/etc/.*|scripts/(build-rootfs|test-server-navi)\.sh|scripts/navi-probe/.*"
area runner "templates/(github-runner|docker)/.*|scripts/(build-rootfs|test-server-runner)\.sh|scripts/runner-probe/.*|internal/guest/template_.*"
area server "$go|Makefile|LICENSE|deploy/systemd/.*|templates/(base|coding-agent)/.*|scripts/(install|install-cli|selfhost|node-install|build-init|build-rootfs|test-server-ssh|test-server-node|test-server-restart|test-server-handover|test-server-upgrade|test-server-ha|test-server-memory|test-server-admin|test-server-perf)\.sh|scripts/admin-probe/.*"
