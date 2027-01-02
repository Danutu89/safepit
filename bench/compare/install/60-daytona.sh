#!/usr/bin/env bash
# Daytona 0.187.0, x86-64 only: the compose stack of its repository at that tag,
# with an override (README.md, "Daytona") that
# - pins its own images to v0.187.0 (the file names them without a tag);
# - takes MinIO from cgr.dev/chainguard, as minio/minio is no longer published;
# - turns the runner's resource limits on, so that a sandbox gets what it asks,
#   with the runner's Docker on an XFS volume with project quotas;
# - sets an admin API key and quota for the SDK, and no PostHog key (no usage events);
# - publishes every port on 127.0.0.1 only.
set -euo pipefail
TAG=v0.187.0
cd ~/b
mkdir -p -m 700 state
mkdir -p daytona/docker && cd daytona/docker
for f in docker-compose.yaml dex/config.yaml otel/otel-collector-config.yaml pgadmin4/pgpass pgadmin4/servers.json; do
  mkdir -p "$(dirname "$f")"
  curl -fsSL -o "$f" "https://raw.githubusercontent.com/daytonaio/daytona/$TAG/docker/$f"
done
[ -s ~/b/state/daytona.env ] || (umask 077; echo "ADMIN_API_KEY=$(head -c 24 /dev/urandom | od -An -tx1 | tr -d ' \n')" >~/b/state/daytona.env)
cat >override.yaml <<Y
services:
  api:
    image: daytonaio/daytona-api:$TAG
    env_file: [$HOME/b/state/daytona.env]
    # The admin organization has no quota without these (0 = nothing allowed).
    environment: [POSTHOG_API_KEY=, ADMIN_TOTAL_CPU_QUOTA=40, ADMIN_TOTAL_MEMORY_QUOTA=40, ADMIN_TOTAL_DISK_QUOTA=200,
      ADMIN_MAX_CPU_PER_SANDBOX=4, ADMIN_MAX_MEMORY_PER_SANDBOX=8, ADMIN_MAX_DISK_PER_SANDBOX=10]
    ports: !override ["127.0.0.1:3000:3000"]
  proxy: {image: "daytonaio/daytona-proxy:$TAG", ports: !override ["127.0.0.1:4000:4000"]}
  runner:
    image: daytonaio/daytona-runner:$TAG
    environment: [RESOURCE_LIMITS_DISABLED=false]
    # Docker in the runner limits the disk of a sandbox only on XFS with project quotas.
    volumes: ["$HOME/b/mnt/daytona:/var/lib/docker"]
    ports: !override ["127.0.0.1:3003:3003"]
  ssh-gateway: {image: "daytonaio/daytona-ssh-gateway:$TAG", ports: !override ["127.0.0.1:2222:2222"]}
  dex: {ports: !override ["127.0.0.1:5556:5556"]}
  pgadmin: {ports: !override ["127.0.0.1:5050:80"]}
  registry-ui: {ports: !override ["127.0.0.1:5100:80"]}
  registry: {ports: !override ["127.0.0.1:6000:6000"]}
  maildev: {ports: !override ["127.0.0.1:1080:1080"]}
  minio: {image: "cgr.dev/chainguard/minio:latest", ports: !override ["127.0.0.1:9001:9001"]}
  jaeger: {ports: !override ["127.0.0.1:16686:16686"]}
Y
if ! mountpoint -q ~/b/mnt/daytona; then
  [ -e ~/b/daytona-xfs.img ] || { truncate -s 30G ~/b/daytona-xfs.img; mkfs.xfs -q ~/b/daytona-xfs.img; }
  sudo mkdir -p ~/b/mnt/daytona
  sudo mount -o loop,pquota ~/b/daytona-xfs.img ~/b/mnt/daytona
fi
dc() { docker compose -f docker-compose.yaml -f override.yaml "$@" </dev/null; }
dc config -q
dc up -d --quiet-pull
cd ~/b
for _ in $(seq 240); do curl -fsS -o /dev/null -m 2 http://localhost:3000/api/health && break; sleep 1; done
# The common image, in the registry of the stack, where the runner takes it from.
docker tag bench:1 localhost:6000/daytona/bench:1
docker push -q localhost:6000/daytona/bench:1
python3 -m venv venv/daytona
venv/daytona/bin/pip -q install daytona==0.187.0
(cd daytona/docker && dc stop)
