#!/bin/sh
# Runs a part of the Go tests with the race detector: the parts together are all
# of them, and CI runs them side by side. Go skips a package whose code and files
# are those of a run that passed; a release tests everything again.
#
# Usage: sh scripts/ci-test.sh cli|guest|runtime

set -eu

# These run "go" or a script of the repository, whose files Go doesn't see: never cached.
runtime='internal/(runtime|e2e)|scripts(/.*)?|templates/.*'
guest='internal/(guest|node|store|snapshot|transport)'

all=$(go list ./...)
pick() { printf '%s\n' "$all" | grep "$@"; }
prefix='github\.com/Danutu89/safepit/'
fresh=""
case "${1:-}" in
  runtime) packages=$(pick -xE "$prefix($runtime)"); fresh=-count=1 ;;
  guest) packages=$(pick -xE "$prefix($guest)") ;;
  cli) packages=$(pick -vxE "$prefix($runtime|$guest)") ;;
  *) echo "usage: sh scripts/ci-test.sh cli|guest|runtime" >&2; exit 2 ;;
esac
[ "${GITHUB_REF_TYPE:-}" != tag ] || fresh=-count=1

# Go knows the files that a test reads by their size and time, and a checkout makes
# all of them new. Here the time of a file comes from its content instead.
if [ -n "${GITHUB_ACTIONS:-}" ] && [ -z "$fresh" ]; then
  git ls-files | while IFS= read -r f; do dirname "$f"; done | sort -u | tr '\n' '\0' | xargs -0 touch -d @1000000000
  git ls-files -s | awk '$1 != "120000" && $1 != "160000"' | while read -r _ sha _ f; do
    touch -d "@$((0x$(printf %.7s "$sha")))" "$f"
  done
fi

# internal/store alone takes 7 to 11 minutes with the race detector, by the runner:
# more than the 10 that go test gives a package.
# shellcheck disable=SC2086 # one package per word
go test -race -timeout 20m $fresh $packages

# What the run above skipped or did on SQLite: gateways on several hosts share a
# Postgres. The runners have its programs.
case "$1" in
  cli) packages="./internal/app ./internal/gateway ./cmd/sp" tests='Migrat|NetworkRelay|DBMaxConns|ADatabaseFailover' ;;
  runtime) packages=./internal/e2e tests='HANetwork|Relay|ReplacingReplicas' ;;
  *) exit 0 ;;
esac
if [ -z "${GITHUB_ACTIONS:-}" ] && ! ls /usr/lib/postgresql/*/bin/initdb > /dev/null 2>&1 && ! command -v initdb > /dev/null; then
  echo "ci-test: no Postgres server programs here: its tests are left out" >&2
  exit 0
fi
# shellcheck disable=SC2086
sh scripts/test-postgres.sh -- go test -race -count=1 -run "$tests" $packages
