#!/usr/bin/env bash
# OpenSandbox release-1.3.1 (server 1.3.0) with its Docker runtime, and a second
# config with gVisor as its secure runtime.
set -euo pipefail
cd ~/b
mkdir -p -m 700 state
python3 -m venv venv/osb
venv/osb/bin/pip -q install opensandbox==1.3.1 opensandbox-server==1.3.0
docker pull -q opensandbox/execd:v1.1.0
docker pull -q opensandbox/egress:v1.1.7
venv/osb/bin/opensandbox-server init-config ~/b/state/osb.toml --example docker
cp state/osb.toml state/osb-gvisor.toml
printf '\n[secure_runtime]\ntype = "gvisor"\ndocker_runtime = "runsc-osb"\n' >>state/osb-gvisor.toml
chmod 600 state/*.toml
