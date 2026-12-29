#!/bin/sh
# Puts another version of actions/runner in the template github-runner, if it is
# newer. It reads the release as the API of GitHub describes it:
#
#   gh api repos/actions/runner/releases/latest | sh scripts/update-runner.sh
#
# Usage: sh scripts/update-runner.sh [Dockerfile]
# Prints the version when it changed something.
set -eu
file=${1:-$(dirname "$0")/../templates/github-runner/Dockerfile}

new=$(jq -er '
  (.tag_name // "" | ltrimstr("v")) as $v
  | def sum($arch): first(.assets[]? | select(.name == "actions-runner-linux-\($arch)-\($v).tar.gz") | .digest // "" | ltrimstr("sha256:")) // "";
  [$v, sum("x64"), sum("arm64")]
  | select((.[0] | test("^[0-9]+\\.[0-9]+\\.[0-9]+$")) and all(.[1:][]; test("^[0-9a-f]{64}$")))
  | join(" ")') || { echo "update-runner: this is no release of actions/runner with checksums" >&2; exit 1; }
set -- $new
version=$1 amd64=$2 arm64=$3

old=$(sed -n 's/^ARG RUNNER_VERSION=//p' "$file")
[ -n "$old" ] || { echo "update-runner: $file has no RUNNER_VERSION" >&2; exit 1; }
# Never back: the newest of both, compared number by number.
newest=$(printf '%s\n%s\n' "$old" "$version" | sort -t. -k1,1n -k2,2n -k3,3n | tail -n 1)
if [ "$version" = "$old" ] || [ "$newest" = "$old" ]; then exit 0; fi

tmp=$(mktemp)
sed -e "s/^ARG RUNNER_VERSION=.*/ARG RUNNER_VERSION=$version/" \
  -e "s/^ARG RUNNER_SHA256_AMD64=.*/ARG RUNNER_SHA256_AMD64=$amd64/" \
  -e "s/^ARG RUNNER_SHA256_ARM64=.*/ARG RUNNER_SHA256_ARM64=$arm64/" "$file" >"$tmp"
cat "$tmp" >"$file" # keeps its mode
rm -f "$tmp"
echo "$version"
