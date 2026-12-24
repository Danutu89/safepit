#!/usr/bin/env bash
# Safepit from the source in ~/b/sandbox, as docs/INSTALL.md says: Firecracker with
# its jailer, runsc, the kernel of Firecracker's own CI and the base template.
set -euo pipefail
FC=v1.19.0
RUNSC=20261221
KERNEL=firecracker-ci/v1.15/aarch64/vmlinux-6.1.155
DATA=/var/lib/safepit
cd ~/b
mkdir -p dl && cd dl
URL=https://github.com/firecracker-microvm/firecracker/releases/download/$FC
curl -fsSLO "$URL/firecracker-$FC-aarch64.tgz"
curl -fsSLO "$URL/firecracker-$FC-aarch64.tgz.sha256.txt"
sha256sum -c "firecracker-$FC-aarch64.tgz.sha256.txt"
tar -xzf "firecracker-$FC-aarch64.tgz"
sudo install -m 0755 "release-$FC-aarch64/firecracker-$FC-aarch64" /usr/local/bin/firecracker
sudo install -m 0755 "release-$FC-aarch64/jailer-$FC-aarch64" /usr/local/bin/jailer
URL=https://storage.googleapis.com/gvisor/releases/release/$RUNSC/aarch64
curl -fsSLO "$URL/gvisor.tar.zstd"
curl -fsSLO "$URL/gvisor.tar.zstd.sha512"
sha512sum -c gvisor.tar.zstd.sha512
sudo tar --zstd -xf gvisor.tar.zstd -C /usr/local/bin
curl -fsSL "http://spec.ccfc.min.s3.amazonaws.com/$KERNEL" -o vmlinux
sha256sum vmlinux
cd ~/b/sandbox
make build-linux ARCH=arm64
sudo install -m 0755 bin/safepit-linux-arm64 /usr/local/bin/sp
# The base template plus python3, so it holds what bench/compare/image has.
grep -q python3 templates/base/Dockerfile || sed -i 's/^      iproute2 /      iproute2 python3 /' templates/base/Dockerfile
make rootfs ARCH=arm64
T=$DATA/templates/base
sudo mkdir -p $T/rootfs
sudo install -m 0644 ~/b/dl/vmlinux $DATA/vmlinux
sudo cp --sparse=always bin/base-rootfs-arm64.ext4 $T/rootfs.ext4
c=$(docker create safepit-base:arm64)
docker export "$c" | sudo tar -xf - -C $T/rootfs
docker rm "$c" >/dev/null
sudo sp doctor --data-dir $DATA || true
# The key and the SDK of the benchmark's client.
cd ~/b
mkdir -p -m 700 state
(umask 077; sudo sp key create --data-dir=$DATA --name bench | grep -o 'sp_[A-Za-z0-9_-]*' | head -1 >state/safepit.key)
python3 -m venv venv/safepit
venv/safepit/bin/pip -q install ./sandbox/sdk/python
# safepit-fc-xfs: the same data directory on a file system with reflinks.
truncate -s 12G safepit-xfs.img
mkfs.xfs -q -m reflink=1 safepit-xfs.img
sudo mkdir -p /mnt/safepit-xfs
sudo mount -o loop safepit-xfs.img /mnt/safepit-xfs
sudo cp -a --sparse=always $DATA /mnt/safepit-xfs/safepit
sudo umount /mnt/safepit-xfs
