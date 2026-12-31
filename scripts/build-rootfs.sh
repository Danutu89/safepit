#!/usr/bin/env bash
# Build the rootfs of a template: ext4 for Firecracker, tar for gVisor.
#
# Pipeline:
#   1. make build-guest ARCH=$ARCH  -> bin/guest-agent-linux-$ARCH and
#      bin/safepit-init-linux-$ARCH (static)
#   2. docker build templates/$TEMPLATE/Dockerfile (context: repository root)
#   3. docker create + docker export -> rootfs tar
#   4. ext4: unpack + truncate + mkfs.ext4 -d -> bin/$TEMPLATE-rootfs-$ARCH.ext4
#      tar: bin/$TEMPLATE-rootfs-$ARCH.tar, to unpack as root on the node:
#        mkdir -p <data-dir>/templates/$TEMPLATE/rootfs
#        tar --numeric-owner -xpf <tar> -C <data-dir>/templates/$TEMPLATE/rootfs
#
# BUILDER=chroot does steps 2 and 3 without Docker, for the CI: as root on Linux
# it unpacks the image named in FROM (crane, run with Go) and runs the RUN lines
# in a chroot. Only a Dockerfile as simple as the one of base works, and anything
# else in it is an error. A non-host ARCH needs qemu-user, and binfmt_misc or an
# amd64 host (proot is downloaded there). A RUN has RUN_TIMEOUT seconds (default
# 600): arm64 on amd64 takes about 2 minutes. The init is C, which then needs the
# compiler of scripts/build-init.sh on the machine.
#
# Requirements: Go, Docker (buildx/qemu for a non-host ARCH) and, for ext4,
# e2fsprogs (mkfs.ext4), truncate, and fakeroot when running as a non-root user
# (root is handled directly).
#
# Kernel boot args for the Firecracker VM:
#   console=ttyS0 reboot=k panic=1 init=/sbin/safepit-init
# Optional kernel arg: safepit.hostname=<name> (read from /proc/cmdline by the
# init; defaults to "sandbox").
#
# Usage:
#   scripts/build-rootfs.sh [--template base] [--format ext4|tar]
#                           [--arch amd64|arm64] [--size 2G]
# Environment: TEMPLATE, FORMAT, ARCH (default amd64), SIZE (of the ext4; default
# 2G, coding-agent 8G, navi 16G, desktop and t3os 12G, github-runner 8G, docker 4G), IMAGE, KEEP_TMP=1, BUILDER
# (docker or chroot; default docker, or chroot for root on a Linux without docker)
set -euo pipefail

usage() {
  sed -n '2,36p' "$0" | sed 's/^# \{0,1\}//'
}

ARCH="${ARCH:-amd64}"
SIZE="${SIZE:-}"
TEMPLATE="${TEMPLATE:-base}"
FORMAT="${FORMAT:-ext4}"

while [[ $# -gt 0 ]]; do
  case "$1" in
    --template|--format|--arch|--size)
      [[ $# -ge 2 ]] || { echo "error: $1 needs a value" >&2; exit 2; }
      case "$1" in
        --template) TEMPLATE="$2" ;;
        --format) FORMAT="$2" ;;
        --arch) ARCH="$2" ;;
        --size) SIZE="$2" ;;
      esac
      shift 2
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    *)
      echo "error: unknown argument: $1" >&2
      usage >&2
      exit 2
      ;;
  esac
done

case "$ARCH" in
  amd64|arm64) ;;
  *)
    echo "error: unsupported arch '$ARCH' (want amd64 or arm64)" >&2
    exit 2
    ;;
esac

if [[ -z "${BUILDER:-}" ]]; then
  BUILDER=docker
  if [[ "$(uname -s)" == Linux && "$EUID" -eq 0 ]] && ! command -v docker >/dev/null 2>&1; then
    BUILDER=chroot
  fi
fi
case "$BUILDER" in
  docker) tools="docker" ;;
  chroot)
    if [[ "$(uname -s)" != Linux || "$EUID" -ne 0 ]]; then
      echo "error: BUILDER=chroot needs root on Linux" >&2
      exit 2
    fi
    tools="chroot mknod curl sha256sum timeout"
    ;;
  *)
    echo "error: unknown BUILDER '$BUILDER' (want docker or chroot)" >&2
    exit 2
    ;;
esac

case "$FORMAT" in
  ext4) tools="$tools mkfs.ext4 truncate" ;;
  tar) ;;
  *)
    echo "error: unsupported format '$FORMAT' (want ext4 or tar)" >&2
    exit 2
    ;;
esac

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
DOCKERFILE="${ROOT}/templates/${TEMPLATE}/Dockerfile"
if [[ ! "$TEMPLATE" =~ ^[a-z0-9][a-z0-9-]*$ || ! -f "$DOCKERFILE" ]]; then
  echo "error: template '$TEMPLATE' can't be built: no templates/<name>/Dockerfile" >&2
  exit 2
fi
if [[ -z "$SIZE" ]]; then
  case "$TEMPLATE" in
    coding-agent|github-runner) SIZE=8G ;;
    navi) SIZE=16G ;;
    desktop|t3os) SIZE=12G ;;
    docker) SIZE=4G ;;
    *) SIZE=2G ;;
  esac
fi

IMAGE="${IMAGE:-safepit-${TEMPLATE}:${ARCH}}"
AGENT="${ROOT}/bin/guest-agent-linux-${ARCH}"
INIT="${ROOT}/bin/safepit-init-linux-${ARCH}"
OUT="${ROOT}/bin/${TEMPLATE}-rootfs-${ARCH}.${FORMAT}"

for tool in $tools; do
  if ! command -v "$tool" >/dev/null 2>&1; then
    echo "error: '$tool' not found in PATH" >&2
    exit 1
  fi
done

if [[ "$FORMAT" == ext4 && "$EUID" -ne 0 ]] && ! command -v fakeroot >/dev/null 2>&1; then
  echo "error: building the rootfs as a non-root user needs 'fakeroot' (or run as root) so tar restores ownership/setuid and mkfs.ext4 -d keeps them" >&2
  exit 1
fi

mkdir -p "${ROOT}/bin"

echo "==> building static guest-agent and init for linux/${ARCH}"
make -C "${ROOT}" build-guest ARCH="${ARCH}"
for program in "$AGENT" "$INIT"; do
  if [[ ! -f "$program" ]]; then
    echo "error: missing binary: $program" >&2
    exit 1
  fi
done

TMP="$(mktemp -d "${TMPDIR:-/tmp}/safepit-rootfs.XXXXXX")"
CID=""
cleanup() {
  if [[ -n "$CID" ]]; then
    docker rm -f "$CID" >/dev/null 2>&1 || true
  fi
  if [[ "${KEEP_TMP:-0}" != "1" ]]; then
    rm -rf "$TMP"
  fi
}
trap cleanup EXIT

ROOT_DIR="$TMP/root"
ROOTFS_TAR="$TMP/rootfs.tar"

build_with_docker() {
  local args=(--build-arg "GUEST_ARCH=${ARCH}")
  # VENDOR_AGENTS=0: the coding-agent and navi images of a release, without
  # the agents that only their makers may distribute.
  if [[ ( "$TEMPLATE" == coding-agent || "$TEMPLATE" == navi ) && -n "${VENDOR_AGENTS:-}" ]]; then
    args+=(--build-arg "VENDOR_AGENTS=${VENDOR_AGENTS}")
  fi
  if [[ "$TEMPLATE" == navi && -n "${NAVI_RUNNER_BASE:-}" ]]; then
    args+=(--build-arg "NAVI_RUNNER_BASE=${NAVI_RUNNER_BASE}")
  fi
  echo "==> docker build ${IMAGE} (linux/${ARCH})"
  docker build \
    --platform "linux/${ARCH}" \
    "${args[@]}" \
    -f "$DOCKERFILE" \
    -t "$IMAGE" \
    "$ROOT"

  echo "==> exporting container filesystem"
  CID="$(docker create --platform "linux/${ARCH}" "$IMAGE" /bin/true)"
  docker export "$CID" > "$ROOTFS_TAR"
  docker rm -f "$CID" >/dev/null
  CID=""
}

# --- without Docker -----------------------------------------------------

CRANE=github.com/google/go-containerregistry/cmd/crane@v0.22.1
# Debian 13 has a proot from 2014, which does not know the system calls of today.
PROOT_URL=https://github.com/proot-me/proot/releases/download/v5.5.0/proot
PROOT_SHA256=db185300a9daabbce86aca7632d8c7fdc4249f6f153171954013b70c5f491ec0

# export_image <image> <tar>: from Docker Hub, or from the mirror when the Hub
# has had enough anonymous downloads from this address.
export_image() {
  local ref
  case "$1" in
    */*) echo "error: BUILDER=chroot takes only official images of Docker Hub, not $1" >&2; return 1 ;;
  esac
  for ref in "docker.io/library/$1" "mirror.gcr.io/library/$1"; do
    if GOFLAGS='' GOOS='' GOARCH='' "${GO:-go}" run "$CRANE" export --platform "linux/${ARCH}" "$ref" "$2"; then
      return 0
    fi
    echo "warning: could not get $ref" >&2
  done
  return 1
}

# In the root only while the image is built.
APT_CONF=/etc/apt/apt.conf.d/zz-safepit-build

# choose_runner <root>: how programs of ARCH run in it.
choose_runner() {
  local cpu qemu
  if chroot "$1" /bin/true 2>/dev/null; then
    RUNNER=(chroot "$1")
    return 0
  fi
  case "$ARCH" in
    amd64) cpu=x86_64 ;;
    arm64) cpu=aarch64 ;;
  esac
  qemu="$(command -v "qemu-$cpu-static" || command -v "qemu-$cpu")" || {
    echo "error: linux/${ARCH} programs do not run here; install qemu-user" >&2
    return 1
  }
  if [[ "$(uname -m)" != x86_64 ]]; then
    echo "error: linux/${ARCH} on $(uname -m) needs binfmt_misc; BUILDER=chroot has a proot only for x86_64" >&2
    return 1
  fi
  curl -fsSL --proto '=https' --proto-redir '=https' --retry 3 -o "$TMP/proot" "$PROOT_URL"
  echo "$PROOT_SHA256  $TMP/proot" | sha256sum -c - >/dev/null
  chmod 0755 "$TMP/proot"
  RUNNER=("$TMP/proot" --kill-on-exit -q "$qemu" -r "$1" -b /proc -w /)
  timeout -k 5 30 "${RUNNER[@]}" /bin/true || {
    echo "error: linux/${ARCH} programs do not run with proot and $qemu" >&2
    return 1
  }
  # apt hangs there when it changes to the user _apt for downloads.
  echo 'APT::Sandbox::User "root";' > "$1$APT_CONF"
}

build_in_chroot() {
  local root="$TMP/chroot" line rest src dst d rc
  mkdir -p "$root"
  # Comments out, continued lines joined.
  sed -e '/^[[:space:]]*#/d' "$DOCKERFILE" | sed -e ':a' -e '/\\$/{N;s/\\\n//;ba' -e '}' > "$TMP/steps"
  while IFS= read -r line <&3; do
    [[ -n "$line" ]] || continue
    rest="${line#* }"
    echo "==> $line"
    case "$line" in
      "FROM "*)
        export_image "$rest" "$TMP/image.tar"
        tar --numeric-owner -xpf "$TMP/image.tar" -C "$root"
        rm -f "$TMP/image.tar"
        # What apt needs, only while the image is built.
        cp -L /etc/resolv.conf "$root/etc/resolv.conf"
        mkdir -p "$root/dev"
        for d in "null 3" "zero 5" "full 7" "random 8" "urandom 9"; do
          rm -f "$root/dev/${d% *}"
          mknod -m 0666 "$root/dev/${d% *}" c 1 "${d#* }"
        done
        choose_runner "$root"
        ;;
      "ARG GUEST_ARCH="*|"USER root") ;;
      "RUN "*)
        rc=0
        timeout -k 10 "${RUN_TIMEOUT:-600}" \
          env -i PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin HOME=/root \
          "${RUNNER[@]}" /bin/sh -c "$rest" < /dev/null || rc=$?
        case "$rc" in
          0) ;;
          124|137) echo "error: not done in ${RUN_TIMEOUT:-600} seconds: $line" >&2; return 1 ;;
          *) return "$rc" ;;
        esac
        ;;
      "COPY "*)
        read -r src dst <<< "${rest//'${GUEST_ARCH}'/$ARCH}"
        [[ "$src" != -* && "$dst" == /* && "$dst" != *" "* && -f "$ROOT/$src" ]] ||
          { echo "error: BUILDER=chroot can't do: $line" >&2; return 1; }
        cp "$ROOT/$src" "$root$dst"
        chown 0:0 "$root$dst"
        ;;
      "WORKDIR /"*) mkdir -p "$root$rest" ;;
      *) echo "error: BUILDER=chroot can't do: $line" >&2; return 1 ;;
    esac
  done 3< "$TMP/steps"
  rm -f "$root$APT_CONF"
  rm -rf "$root/dev"
  mkdir -p "$root/dev"
  # Names without ./, as docker export writes them.
  (cd "$root" && shopt -s dotglob && tar --numeric-owner -cf "$ROOTFS_TAR" -- *)
}

case "$BUILDER" in
  docker) build_with_docker ;;
  chroot) build_in_chroot ;;
esac

# docker export leaves /etc/hosts and /etc/resolv.conf empty (Docker
# bind-mounts them at runtime). A sandbox has no NIC: localhost and loopback
# names must come from /etc/hosts, and DNS names are resolved by the host
# egress proxy (CONNECT by hostname), so resolv.conf has no nameservers. In a VM
# the guest agent adds its own at boot (internal/guest/transparent.go).
mkdir -p "$TMP/files/etc"
cat > "$TMP/files/etc/hosts" <<'EOF'
127.0.0.1 localhost
::1 localhost ip6-localhost ip6-loopback
EOF
printf 'sandbox\n' > "$TMP/files/etc/hostname"
cat > "$TMP/files/etc/resolv.conf" <<'EOF'
# No nameserver: the sandbox has no NIC, and the host egress proxy resolves names
# (CONNECT by hostname). In a VM the guest agent writes its own here.
EOF
chmod 0644 "$TMP"/files/etc/*
# Appended: the last copy of a file in a tar is the one that stays.
COPYFILE_DISABLE=1 tar --no-xattrs --numeric-owner --owner=0 --group=0 -rf "$ROOTFS_TAR" \
  -C "$TMP/files" etc/hosts etc/hostname etc/resolv.conf

if [[ "$FORMAT" == tar ]]; then
  mv -f "$ROOTFS_TAR" "$OUT"
  echo "rootfs: ${OUT}"
  echo "on each gVisor node, as root:"
  echo "  mkdir -p <data-dir>/templates/${TEMPLATE}/rootfs"
  echo "  tar --numeric-owner -xpf ${OUT##*/} -C <data-dir>/templates/${TEMPLATE}/rootfs"
  exit 0
fi

LABEL="safepit-${TEMPLATE}"
LABEL="${LABEL:0:16}" # the longest ext4 has room for

# unpack_and_create restores ownership and setuid/setgid bits from the image
# tar (--numeric-owner -xpf) and then creates the ext4 image from that tree.
# As non-root it runs inside one fakeroot session, so the faked ownership is
# visible both to tar and to mkfs.ext4 -d.
unpack_and_create() {
  mkdir -p "$ROOT_DIR"
  tar --numeric-owner -xpf "$ROOTFS_TAR" -C "$ROOT_DIR"

  echo "==> creating ext4 image ${OUT} (${SIZE})"
  rm -f "$OUT"
  truncate -s "$SIZE" "$OUT"
  mkfs.ext4 -q -F -L "$LABEL" -E lazy_itable_init=0,lazy_journal_init=0 -d "$ROOT_DIR" "$OUT"
}

export ROOT_DIR ROOTFS_TAR OUT SIZE LABEL
if [[ "$EUID" -eq 0 ]]; then
  unpack_and_create
else
  # By its text, not with `export -f`: fakeroot is a /bin/sh script, and dash
  # (Debian, Ubuntu) drops exported bash functions from the environment.
  fakeroot -- bash -c "set -euo pipefail; $(declare -f unpack_and_create); unpack_and_create"
fi

echo "rootfs: ${OUT}"
echo "copy it to <data-dir>/templates/${TEMPLATE}/rootfs.ext4 on each Firecracker node"
echo "kernel boot args: console=ttyS0 reboot=k panic=1 init=/sbin/safepit-init"
echo "optional kernel arg: safepit.hostname=<name>"
