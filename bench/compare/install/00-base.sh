#!/usr/bin/env bash
# Tools everything else needs: Docker (official apt repository), Go, build tools.
set -euo pipefail
GO_VERSION=${GO_VERSION:?}
export DEBIAN_FRONTEND=noninteractive
sudo apt-get update -q
sudo apt-get install -yq ca-certificates curl jq zstd git make fakeroot e2fsprogs xfsprogs python3-venv sysstat
sudo install -m 0755 -d /etc/apt/keyrings
sudo curl -fsSL https://download.docker.com/linux/ubuntu/gpg -o /etc/apt/keyrings/docker.asc
echo "deb [arch=arm64 signed-by=/etc/apt/keyrings/docker.asc] https://download.docker.com/linux/ubuntu noble stable" |
  sudo tee /etc/apt/sources.list.d/docker.list >/dev/null
sudo apt-get update -q
sudo apt-get install -yq docker-ce docker-ce-cli containerd.io docker-buildx-plugin docker-compose-plugin
sudo usermod -aG docker,kvm "$USER"
curl -fsSLO "https://go.dev/dl/go$GO_VERSION.linux-arm64.tar.gz"
want=$(curl -fsSL 'https://go.dev/dl/?mode=json&include=all' |
  jq -r --arg f "go$GO_VERSION.linux-arm64.tar.gz" '.[].files[]|select(.filename==$f).sha256')
echo "$want  go$GO_VERSION.linux-arm64.tar.gz" | sha256sum -c
sudo rm -rf /usr/local/go && sudo tar -C /usr/local -xzf "go$GO_VERSION.linux-arm64.tar.gz"
rm "go$GO_VERSION.linux-arm64.tar.gz"
sudo ln -sf /usr/local/go/bin/go /usr/local/bin/go
docker --version; go version
