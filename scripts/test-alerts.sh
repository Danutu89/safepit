#!/usr/bin/env bash
# Checks the alerts of deploy/prometheus with promtool: that of this machine, or
# else the one in the image of Prometheus (needs Docker).
set -euo pipefail
cd "$(dirname "$0")/../deploy/prometheus"
IMAGE="${PROMETHEUS_IMAGE:-prom/prometheus:v3.5.0}"
if command -v promtool > /dev/null; then
  tool() { promtool "$@"; }
else
  tool() { docker run --rm --network none -v "$PWD:/rules:ro" -w /rules --entrypoint promtool "$IMAGE" "$@"; }
fi
tool check config prometheus.yml
tool test rules safepit.rules_test.yml
