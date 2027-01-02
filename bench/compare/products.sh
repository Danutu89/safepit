#!/usr/bin/env bash
# Start or stop one product, inside the VM: products.sh up|down VARIANT.
# Only one runs at a time; "down" leaves nothing of it in memory.
# ~/b/state/host.env, when there, says where Safepit's files are (README.md,
# "Another machine"); without it, those of the arm64 VM.
set -euo pipefail
B=$HOME/b
[ ! -f "$B/state/host.env" ] || . "$B/state/host.env"
SP_BIN=${SP_BIN_DIR:-/usr/local/bin}
SP_LISTEN=${SP_LISTEN:-127.0.0.1:8080}
SP_DATA=${SP_EXT4_MNT:+$SP_EXT4_MNT/safepit}
SP_DATA=${SP_DATA:-/var/lib/safepit}
XFS_IMG=${SP_XFS_IMG:-$B/safepit-xfs.img}
XFS_MNT=${SP_XFS_MNT:-/mnt/safepit-xfs}
sp_up() { # runtime, data dir
  sudo systemd-run -q --collect --unit=bench-safepit -p LimitNOFILE=65536 -E "PATH=$SP_BIN:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin" \
    "$SP_BIN/sp" server --listen "$SP_LISTEN" --runtime="$1" --data-dir "$2"
}
# Image, where, more options. Direct I/O on the loop device, as Safepit's installers
# set it, and the same for every volume: data is cached once, not for the image too.
# BENCH_LOOP_DIO=off leaves it out, for the x86-extra- runs that show what it does.
mount_img() {
  mountpoint -q "$2" && return
  sudo mount -o "loop${3:+,$3}" "$1" "$2"
  sudo losetup --direct-io="${BENCH_LOOP_DIO:-on}" "$(findmnt -n -o SOURCE --mountpoint "$(readlink -f "$2")")"
}
umount_img() { if mountpoint -q "$1"; then sudo fstrim "$1"; sudo umount "$1"; fi; }
ext4_up() { [ -z "${SP_EXT4_IMG:-}" ] || mount_img "$SP_EXT4_IMG" "$SP_EXT4_MNT"; }
osb_up() { # config file; a system unit of this user, so that it outlives the ssh session
  sudo systemd-run -q --collect --unit=bench-osb --uid="$(id -u)" --gid="$(id -g)" -E HOME="$HOME" -E OPENSANDBOX_INSECURE_SERVER=YES \
    "$B/venv/osb/bin/opensandbox-server" --config "$1"
}
# Not part of the rounds, x86-64 only: see README.md.
daytona() { docker compose --project-directory "$B/daytona/docker" -f "$B/daytona/docker/docker-compose.yaml" -f "$B/daytona/docker/override.yaml" "$@" </dev/null; }
e2b() { (cd "$B/e2b" && docker compose "$@" </dev/null); }
until_ok() { for _ in $(seq 240); do curl -fsS -o /dev/null -m 2 "$1" 2>/dev/null && return; sleep 0.5; done; echo "no answer from $1" >&2; return 1; }

case "$1 $2" in
  "up safepit-fc") ext4_up; sp_up firecracker "$SP_DATA"; until_ok "http://$SP_LISTEN/healthz" ;;
  "up safepit-fc-xfs") mount_img "$XFS_IMG" "$XFS_MNT"; sp_up firecracker "$XFS_MNT/safepit"; until_ok "http://$SP_LISTEN/healthz" ;;
  "up safepit-gvisor") ext4_up; sp_up gvisor "$SP_DATA"; until_ok "http://$SP_LISTEN/healthz" ;;
  "down safepit-"*) sudo systemctl stop bench-safepit; umount_img "$XFS_MNT"; [ -z "${SP_EXT4_IMG:-}" ] || umount_img "$SP_EXT4_MNT" ;;
  "up opensandbox" | "up opensandbox-pool") osb_up "$B/state/osb.toml"; until_ok http://127.0.0.1:8080/health ;;
  "up opensandbox-gvisor") osb_up "$B/state/osb-gvisor.toml"; until_ok http://127.0.0.1:8080/health ;;
  "down opensandbox"*) sudo systemctl stop bench-osb
    docker ps -aq --filter label=opensandbox.io/id | xargs -r docker rm -f >/dev/null
    docker images -q opensandbox-snapshots | xargs -r docker rmi -f >/dev/null ;; # what the snapshots left
  "up daytona") mount_img "$B/daytona-xfs.img" "$B/mnt/daytona" pquota; daytona up -d --quiet-pull; until_ok http://localhost:3000/api/health
    # Until its runner takes sandboxes. -P: the adapter has the name of the SDK it imports.
    "$B/venv/daytona/bin/python" -P "$(dirname "$0")/adapters/daytona.py" ;;
  # The runner's container goes too (its data is on the volume): a second start of it
  # finds the PID file of its old containerd, and gives up if that PID is in use.
  "down daytona") daytona stop; daytona rm -f runner; umount_img "$B/mnt/daytona" ;;
  # It reserves 5.5 GiB of huge pages; after hours of other products the free memory is in pieces.
  "up e2b") sync; echo 3 | sudo tee /proc/sys/vm/drop_caches >/dev/null; echo 1 | sudo tee /proc/sys/vm/compact_memory >/dev/null
    e2b up -d --wait --quiet-pull ;;
  # The pool of huge pages outlives the containers.
  "down e2b") e2b stop; echo 0 | sudo tee /proc/sys/vm/nr_hugepages >/dev/null ;;
  "up microsandbox" | "up docker-"* | "down microsandbox" | "down docker-"*) ;; # no server of its own
  *) echo "usage: products.sh up|down VARIANT" >&2; exit 2 ;;
esac
