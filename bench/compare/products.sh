#!/usr/bin/env bash
# Start or stop one product, inside the VM: products.sh up|down VARIANT.
# Only one runs at a time; "down" leaves nothing of it in memory.
set -euo pipefail
B=$HOME/b
sp_up() { # runtime, data dir
  sudo systemd-run -q --collect --unit=bench-safepit -p LimitNOFILE=65536 \
    /usr/local/bin/sp server --listen 127.0.0.1:8080 --runtime="$1" --data-dir "$2"
}
osb_up() { # config file
  systemd-run -q --user --collect --unit=bench-osb -E OPENSANDBOX_INSECURE_SERVER=YES \
    "$B/venv/osb/bin/opensandbox-server" --config "$1"
}
# Not part of the rounds, x86-64 only: see README.md.
daytona() { docker compose --project-directory "$B/daytona/docker" -f "$B/daytona/docker/docker-compose.yaml" -f "$B/daytona/docker/override.yaml" "$@" </dev/null; }
e2b() { (cd "$B/e2b" && docker compose "$@" </dev/null); }
until_ok() { for _ in $(seq 240); do curl -fsS -o /dev/null -m 2 "$1" 2>/dev/null && return; sleep 0.5; done; echo "no answer from $1" >&2; return 1; }

case "$1 $2" in
  "up safepit-fc") sp_up firecracker /var/lib/safepit; until_ok http://127.0.0.1:8080/healthz ;;
  "up safepit-fc-xfs") mountpoint -q /mnt/safepit-xfs || sudo mount -o loop "$B/safepit-xfs.img" /mnt/safepit-xfs
    sp_up firecracker /mnt/safepit-xfs/safepit; until_ok http://127.0.0.1:8080/healthz ;;
  "up safepit-gvisor") sp_up gvisor /var/lib/safepit; until_ok http://127.0.0.1:8080/healthz ;;
  "down safepit-"*) sudo systemctl stop bench-safepit; if mountpoint -q /mnt/safepit-xfs; then sudo fstrim /mnt/safepit-xfs; sudo umount /mnt/safepit-xfs; fi ;;
  "up opensandbox" | "up opensandbox-pool") osb_up "$B/state/osb.toml"; until_ok http://127.0.0.1:8080/health ;;
  "up opensandbox-gvisor") osb_up "$B/state/osb-gvisor.toml"; until_ok http://127.0.0.1:8080/health ;;
  "down opensandbox"*) systemctl --user stop bench-osb
    docker ps -aq --filter label=opensandbox.io/id | xargs -r docker rm -f >/dev/null
    docker images -q opensandbox-snapshots | xargs -r docker rmi -f >/dev/null ;; # what the snapshots left
  "up daytona") daytona up -d --quiet-pull; until_ok http://localhost:3000/api/health ;;
  "down daytona") daytona stop ;;
  # It reserves 5.5 GiB of huge pages; after hours of other products the free memory is in pieces.
  "up e2b") sync; echo 3 | sudo tee /proc/sys/vm/drop_caches >/dev/null; echo 1 | sudo tee /proc/sys/vm/compact_memory >/dev/null
    e2b up -d --wait --quiet-pull ;;
  # The pool of huge pages outlives the containers.
  "down e2b") e2b stop; echo 0 | sudo tee /proc/sys/vm/nr_hugepages >/dev/null ;;
  "up microsandbox" | "up docker-"* | "down microsandbox" | "down docker-"*) ;; # no server of its own
  *) echo "usage: products.sh up|down VARIANT" >&2; exit 2 ;;
esac
