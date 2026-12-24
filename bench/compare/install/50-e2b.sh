#!/usr/bin/env bash
# E2B Embed v0.32.0: E2B's own compose stack for one machine. Needs Linux 6.10+
# on arm64 (05-kernel.sh), /dev/kvm and huge pages. The usage report is off.
set -euo pipefail
RUNTIME=304090c7c45ed3076af8276a95a363ced9c078e5
cd ~/b
mkdir -p -m 700 state
mkdir -p e2b && cd e2b
curl -fsSL --remote-name-all "https://raw.githubusercontent.com/e2b-dev/runtime/$RUNTIME/embed/compose/{compose.yaml,.env}"
echo "370d08088c2bf137260261bcf804bf4506f2105a58769453e7a6909132aac70a  compose.yaml" | sha256sum -c
sed -i 's/^#E2B_USAGE_REPORT=off/E2B_USAGE_REPORT=off/' .env
grep -qx E2B_USAGE_REPORT=off .env
echo HUGEPAGES=2816 >>.env # 5.5 GiB: ten sandboxes of 512 MiB and a little more
docker compose up -d --wait </dev/null
(umask 077; docker compose exec -T ready cat /run/e2b/sdk.env </dev/null >../state/e2b.env)
cd ..
python3 -m venv venv/e2b
venv/e2b/bin/pip -q install e2b==2.46.0
# The template is built from image/Dockerfile by the adapter, the first time.
(cd e2b && docker compose stop </dev/null)
echo 0 | sudo tee /proc/sys/vm/nr_hugepages >/dev/null
