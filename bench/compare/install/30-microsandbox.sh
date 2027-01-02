#!/usr/bin/env bash
# microsandbox 0.8.6, the newest on PyPI (the GitHub release was 0.8.7). The
# wheel holds the runtime and the CLI; there is no server.
set -euo pipefail
cd ~/b
python3 -m venv venv/msb
venv/msb/bin/pip -q install microsandbox==0.8.6
[ ! -f ~/b/state/host.env ] || . ~/b/state/host.env
if [ -n "${BENCH_DISK:-}" ] && [ ! -e ~/.microsandbox ]; then # its images and sandboxes, off the root disk
  mkdir -p -m 700 "$BENCH_DISK/microsandbox"
  ln -s "$BENCH_DISK/microsandbox" ~/.microsandbox
fi
mkdir -p -m 700 ~/.microsandbox # it refuses a directory others can read
tmp=$(mktemp)
docker save bench:1 -o "$tmp"
venv/msb/bin/msb load --input "$tmp"
rm "$tmp"
