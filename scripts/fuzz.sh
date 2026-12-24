#!/usr/bin/env bash
# Runs every Fuzz* test of the repo for FUZZTIME each, one after another.
# FUZZ is a regular expression that picks some of them. Exits with 1 if any
# target failed. See docs/TESTING.md.
set -euo pipefail
cd "$(dirname "$0")/.."
GO=${GO:-go}
FUZZTIME=${FUZZTIME:-30s}
FUZZPARALLEL=${FUZZPARALLEL:-4}

# "go test -list" prints the names of a package's tests, then "ok <package>".
targets=$("$GO" test -list '^Fuzz' ./... | awk '
  /^Fuzz/ { names[n++] = $1 }
  $1 == "ok" { for (i = 0; i < n; i++) print $2, names[i]; n = 0 }')
targets=$(grep -E "${FUZZ:-.}" <<<"$targets" || true)
if [ -z "$targets" ]; then
  echo "no fuzz test matches FUZZ=${FUZZ:-}" >&2
  exit 1
fi

failed=()
while read -r pkg name; do
  echo "== $name ($pkg) for $FUZZTIME"
  # Some targets run whole sequences per input: without a limit, making one
  # input smaller could take a minute.
  "$GO" test -run '^$' -fuzz "^$name\$" -fuzztime "$FUZZTIME" -fuzzminimizetime 100x \
    -parallel "$FUZZPARALLEL" "$pkg" </dev/null || failed+=("$pkg $name")
done <<<"$targets"

if [ ${#failed[@]} -gt 0 ]; then
  echo "FAILED:" >&2
  printf '  %s\n' "${failed[@]}" >&2
  exit 1
fi
