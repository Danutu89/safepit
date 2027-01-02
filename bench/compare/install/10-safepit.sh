#!/usr/bin/env bash
# Safepit as docs/INSTALL.md says: Firecracker with its jailer, runsc, the kernel
# of Firecracker's own CI and the base template plus python3, so it holds what
# bench/compare/image has. Two ways, on arm64 or amd64:
#   default                      built from the source in ~/b/sandbox, with stock
#                                Firecracker (the arm64 run of 22 Dec 2026)
#   SAFEPIT_RELEASE=v0.1.0       the binary and base template of that GitHub
#                                release, with the Firecracker build that its
#                                selfhost.sh pins (the x86-64 run of 2 Jan 2027)
# Where it all goes comes from ~/b/state/host.env, which products.sh reads too
# (README.md, "Another machine"); without it, /usr/local/bin and /var/lib/safepit.
set -euo pipefail
B=$HOME/b
[ ! -f "$B/state/host.env" ] || . "$B/state/host.env"
ARCH=$(dpkg --print-architecture) # amd64 | arm64
M=$(uname -m)                     # x86_64 | aarch64
BIN=${SP_BIN_DIR:-/usr/local/bin}
DATA=${SP_EXT4_MNT:+$SP_EXT4_MNT/safepit}
DATA=${DATA:-/var/lib/safepit}
XFS_IMG=${SP_XFS_IMG:-$B/safepit-xfs.img}
XFS_MNT=${SP_XFS_MNT:-/mnt/safepit-xfs}
RUNSC=20261221
KERNEL=firecracker-ci/v1.15/$M/vmlinux-6.1.155
KERNEL_SHA256=
FC_SHA256=
if [ -n "${SAFEPIT_RELEASE:-}" ]; then
  FC=v1.19.0-safepit1
  FC_URL=https://github.com/Danutu89/firecracker/releases/download/$FC
  case $M in # the pins of scripts/selfhost.sh in that release
    x86_64) FC_SHA256=55aed5da07fdbaf9a27826f22e71e0dfda4757e4a246c1cd7689a4544b8ac200
      KERNEL_SHA256=e20e46d0c36c55c0d1014eb20576171b3f3d922260d9f792017aeff53af3d4f2 ;;
    aarch64) FC_SHA256=a566f86bb562d6cb2fe4dc1e3dbdc9fd6b624e38c856aa0f16c420f4ef53820b
      KERNEL_SHA256=e3544b10603acbf3db492cb52e000d22ba202cb4b63b9add027565683e11c591 ;;
  esac
else
  FC=v1.19.0
  FC_URL=https://github.com/firecracker-microvm/firecracker/releases/download/$FC
fi

mkdir -p "$B/dl" && cd "$B/dl"
curl -fsSLO "$FC_URL/firecracker-$FC-$M.tgz"
if [ -n "$FC_SHA256" ]; then
  echo "$FC_SHA256  firecracker-$FC-$M.tgz" | sha256sum -c
else
  curl -fsSLO "$FC_URL/firecracker-$FC-$M.tgz.sha256.txt"
  sha256sum -c "firecracker-$FC-$M.tgz.sha256.txt"
fi
tar -xzf "firecracker-$FC-$M.tgz"
sudo mkdir -p "$BIN"
sudo install -m 0755 "release-$FC-$M/firecracker-$FC-$M" "$BIN/firecracker"
sudo install -m 0755 "release-$FC-$M/jailer-$FC-$M" "$BIN/jailer"
URL=https://storage.googleapis.com/gvisor/releases/release/$RUNSC/$M
curl -fsSLO "$URL/gvisor.tar.zstd"
curl -fsSLO "$URL/gvisor.tar.zstd.sha512"
sha512sum -c gvisor.tar.zstd.sha512
sudo tar --zstd -xf gvisor.tar.zstd -C "$BIN"
curl -fsSL "http://spec.ccfc.min.s3.amazonaws.com/$KERNEL" -o vmlinux
if [ -n "$KERNEL_SHA256" ]; then echo "$KERNEL_SHA256  vmlinux" | sha256sum -c; else sha256sum vmlinux; fi

# sp, and the image safepit-base:$ARCH: the base template plus python3.
if [ -n "${SAFEPIT_RELEASE:-}" ]; then
  R=https://github.com/Danutu89/safepit/releases/download/$SAFEPIT_RELEASE
  curl -fsSL --remote-name-all "$R/SHA256SUMS" "$R/safepit-linux-$ARCH" "$R/base-rootfs-$ARCH.tar.gz"
  grep -E "  (safepit-linux-$ARCH|base-rootfs-$ARCH\.tar\.gz)\$" SHA256SUMS | sha256sum -c
  sudo install -m 0755 "safepit-linux-$ARCH" "$BIN/sp"
  docker import "base-rootfs-$ARCH.tar.gz" "safepit-base-release:$ARCH" >/dev/null
  printf 'FROM safepit-base-release:%s\nRUN apt-get update && apt-get install -y --no-install-recommends python3 && rm -rf /var/lib/apt/lists/*\n' "$ARCH" |
    docker build -q -t "safepit-base:$ARCH" -
  SDK="safepit-sdk==${SAFEPIT_RELEASE#v}"
else
  cd ~/b/sandbox
  make build-linux "ARCH=$ARCH"
  sudo install -m 0755 "bin/safepit-linux-$ARCH" "$BIN/sp"
  grep -q python3 templates/base/Dockerfile || sed -i 's/^      iproute2 /      iproute2 python3 /' templates/base/Dockerfile
  make rootfs "ARCH=$ARCH"
  SDK=./sandbox/sdk/python
fi
# One tree of the template, for gVisor, and its ext4 image, for Firecracker.
TREE=$B/dl/base-rootfs
sudo rm -rf "$TREE" && sudo mkdir -p "$TREE" # owned by root: it is the / of the guest
c=$(docker create "safepit-base:$ARCH" /bin/true)
docker export "$c" | sudo tar --numeric-owner -xpf - -C "$TREE"
docker rm "$c" >/dev/null
if [ -n "${SAFEPIT_RELEASE:-}" ]; then
  # docker export brings its own of these; the release has Safepit's.
  sudo tar --numeric-owner -xzpf "$B/dl/base-rootfs-$ARCH.tar.gz" -C "$TREE" etc/hosts etc/hostname etc/resolv.conf
  sudo rm -f "$TREE/.dockerenv"
  EXT4=$B/dl/base-rootfs.ext4
  rm -f "$EXT4" && truncate -s 2G "$EXT4" # as build-rootfs.sh: sparse, 2 GiB
  sudo mkfs.ext4 -q -F -L safepit-base -d "$TREE" "$EXT4"
else
  EXT4=$HOME/b/sandbox/bin/base-rootfs-$ARCH.ext4
fi

if [ -n "${SP_EXT4_IMG:-}" ]; then # the data on an ext4 volume of its own
  [ -e "$SP_EXT4_IMG" ] || { truncate -s "${SP_EXT4_SIZE:-40G}" "$SP_EXT4_IMG"; mkfs.ext4 -q "$SP_EXT4_IMG"; }
  sudo mkdir -p "$SP_EXT4_MNT"
  mountpoint -q "$SP_EXT4_MNT" || sudo mount -o loop "$SP_EXT4_IMG" "$SP_EXT4_MNT"
fi
T=$DATA/templates/base
sudo mkdir -p "$T"
sudo install -m 0644 "$B/dl/vmlinux" "$DATA/vmlinux"
sudo cp --sparse=always "$EXT4" "$T/rootfs.ext4"
sudo rm -rf "$T/rootfs" && sudo cp -a "$TREE" "$T/rootfs"
sudo env "PATH=$BIN:$PATH" "$BIN/sp" doctor --data-dir "$DATA" || true
# The key and the SDK of the benchmark's client.
cd ~/b
mkdir -p -m 700 state
(umask 077; sudo "$BIN/sp" key create --data-dir="$DATA" --name bench | grep -o 'sp_[A-Za-z0-9_-]*' | head -1 >state/safepit.key)
python3 -m venv venv/safepit
venv/safepit/bin/pip -q install "$SDK"
# safepit-fc-xfs: the same data directory on a file system with reflinks.
truncate -s "${SP_XFS_SIZE:-12G}" "$XFS_IMG"
mkfs.xfs -q -m reflink=1 "$XFS_IMG"
sudo mkdir -p "$XFS_MNT"
sudo mount -o loop "$XFS_IMG" "$XFS_MNT"
sudo cp -a --sparse=always "$DATA" "$XFS_MNT/safepit"
sudo umount "$XFS_MNT"
if [ -n "${SP_EXT4_IMG:-}" ]; then sudo umount "$SP_EXT4_MNT"; fi
