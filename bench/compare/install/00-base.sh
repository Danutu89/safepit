#!/usr/bin/env bash
# Tools everything else needs: Docker (official apt repository), build tools and,
# with GO_VERSION, Go (only a source build of Safepit needs it). Works on arm64
# and amd64.
#   BENCH_DISK=DIR: the data of Docker, containerd and E2B goes to DIR, through
#   bind mounts made before Docker is installed (for a machine whose root disk is
#   small; E2B's orchestrator keeps its sandboxes in /orchestrator and /fc-vm).
#   They last until the next restart of the machine.
set -euo pipefail
ARCH=$(dpkg --print-architecture)
export DEBIAN_FRONTEND=noninteractive
if [ -n "${BENCH_DISK:-}" ]; then
  for d in /var/lib/docker /var/lib/containerd /var/lib/e2b /orchestrator /fc-vm; do
    from=$BENCH_DISK/host$(echo "$d" | tr / -)
    sudo mkdir -p "$from" "$d"
    mountpoint -q "$d" || sudo mount --bind "$from" "$d"
  done
fi
sudo apt-get update -q
sudo apt-get install -yq ca-certificates curl jq zstd git make fakeroot e2fsprogs xfsprogs python3-venv sysstat
sudo install -m 0755 -d /etc/apt/keyrings
sudo curl -fsSL https://download.docker.com/linux/ubuntu/gpg -o /etc/apt/keyrings/docker.asc
echo "deb [arch=$ARCH signed-by=/etc/apt/keyrings/docker.asc] https://download.docker.com/linux/ubuntu noble stable" |
  sudo tee /etc/apt/sources.list.d/docker.list >/dev/null
sudo apt-get update -q
sudo apt-get install -yq docker-ce docker-ce-cli containerd.io docker-buildx-plugin docker-compose-plugin
sudo usermod -aG docker,kvm "$USER"
if [ -n "${GO_VERSION:-}" ]; then
  f=go$GO_VERSION.linux-$ARCH.tar.gz
  curl -fsSLO "https://go.dev/dl/$f"
  want=$(curl -fsSL 'https://go.dev/dl/?mode=json&include=all' | jq -r --arg f "$f" '.[].files[]|select(.filename==$f).sha256')
  echo "$want  $f" | sha256sum -c
  sudo rm -rf /usr/local/go && sudo tar -C /usr/local -xzf "$f"
  rm "$f"
  sudo ln -sf /usr/local/go/bin/go /usr/local/bin/go
  go version
fi
docker --version
