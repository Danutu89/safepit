#!/usr/bin/env bash
# The image every product runs, plain Docker's SDK, and gVisor as a Docker
# runtime: "runsc" with its defaults (docker-runsc), and "runsc-osb" with the
# flag OpenSandbox's docs/secure-container.md asks for.
set -euo pipefail
[ ! -f ~/b/state/host.env ] || . ~/b/state/host.env
RUNSC=${SP_BIN_DIR:-/usr/local/bin}/runsc # from 10-safepit.sh
cd ~/b
docker build -q -t bench:1 compare/image
python3 -m venv venv/docker
venv/docker/bin/pip -q install docker==7.2.0
sudo tee /etc/docker/daemon.json >/dev/null <<J
{"runtimes": {
  "runsc": {"path": "$RUNSC"},
  "runsc-osb": {"path": "$RUNSC", "runtimeArgs": ["--overlay2=none"]}
}}
J
sudo systemctl restart docker
docker run --rm --runtime=runsc bench:1 uname -r
