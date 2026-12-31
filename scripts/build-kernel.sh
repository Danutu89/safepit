#!/bin/sh
# Builds the Linux that the guests of Firecracker boot, from the fragment
# templates/base/kernel.config: an ELF vmlinux for amd64, an Image for arm64.
#
# All of it happens in a container that is gone afterwards, with its sources: the
# fragment goes in and the kernel comes out through pipes, and nothing is mounted.
# The compilers are Debian's cross compilers, so either architecture is built
# without emulation. The same version, fragment and image give the same bytes.
#
# The build fails when the kernel doesn't have an option of the fragment, for
# example because a new version renamed it.
#
# To use it: sudo install -m 0644 <output> <data-dir>/vmlinux, and restart the
# node. Sandboxes that exist keep the kernel they booted with until they are
# restarted or rebuilt.
#
# Usage: sh scripts/build-kernel.sh amd64|arm64 <output>
#   It also writes <output>.config, the whole configuration.
# Environment:
#   KERNEL_VERSION, KERNEL_SHA256: another 6.12 than the one below, and the
#     checksum of its linux-<version>.tar.xz (sha256sums.asc on cdn.kernel.org)
#   CPUS: build with this many (default: all that Docker has)
set -eu

usage() { echo "usage: sh scripts/build-kernel.sh amd64|arm64 <output>" >&2; exit 2; }
[ $# -eq 2 ] && [ -n "$2" ] || usage
arch=$1 out=$2

VERSION=6.12.124
SHA256=9340ed5ac6412fe91d735c62b09b202cd74bc6e430b5eabbfd3fd931fc707174
IMAGE=debian:bookworm-slim # that of templates/base

if [ -n "${KERNEL_VERSION:-}" ] && [ "$KERNEL_VERSION" != "$VERSION" ]; then
  [ -n "${KERNEL_SHA256:-}" ] || { echo "error: KERNEL_VERSION=$KERNEL_VERSION needs its KERNEL_SHA256" >&2; exit 2; }
  VERSION=$KERNEL_VERSION SHA256=$KERNEL_SHA256
fi
case "$VERSION" in
  *[!0-9.]*) echo "error: '$VERSION' is not a version" >&2; exit 2 ;;
  6.12.[0-9]*) ;;
  *) echo "error: the fragment is for Linux 6.12, not '$VERSION'" >&2; exit 2 ;;
esac
case "$SHA256" in
  *[!0-9a-f]*) echo "error: KERNEL_SHA256 is not a SHA-256" >&2; exit 2 ;;
esac
[ ${#SHA256} -eq 64 ] || { echo "error: KERNEL_SHA256 is not a SHA-256" >&2; exit 2; }
CPUS=${CPUS:-}
case "$CPUS" in *[!0-9]* | 0*) echo "error: CPUS must be a number" >&2; exit 2 ;; esac

# foreign are the options of the fragment that only the other one has.
case "$arch" in
  amd64)
    karch=x86_64 cross=x86_64-linux-gnu- package=gcc-x86-64-linux-gnu image=vmlinux
    foreign="ARM64_PMEM RTC_DRV_PL031" ;;
  arm64)
    karch=arm64 cross=aarch64-linux-gnu- package=gcc-aarch64-linux-gnu image=arch/arm64/boot/Image
    foreign="HYPERVISOR_GUEST KVM_GUEST" ;;
  *) echo "error: unsupported arch '$arch' (want amd64 or arm64)" >&2; exit 2 ;;
esac
root=$(cd "$(dirname "$0")/.." && pwd)
fragment=$root/templates/base/kernel.config
command -v docker >/dev/null 2>&1 || { echo "error: this needs Docker" >&2; exit 1; }

# The outputs only appear whole.
tmp=$(mktemp -d "$out.tmp.XXXXXX")
trap 'rm -rf "$tmp"' EXIT
trap 'exit 1' INT TERM

{
  cat <<SCRIPT
set -eu
karch=$karch cross=$cross package=$package image=$image foreign="$foreign"
version=$VERSION sha256=$SHA256 jobs=${CPUS:-\$(nproc)}
SCRIPT
  cat <<'SCRIPT'
quiet() { "$@" </dev/null >/tmp/log 2>&1 || { tail -n 60 /tmp/log >&2; exit 1; }; }
say() { echo "build-kernel: $*" >&2; }
mkdir /build && cd /build
cat > fragment <<'FRAGMENT'
SCRIPT
  cat "$fragment"
  cat <<'SCRIPT'
FRAGMENT
say "installing the compiler"
quiet apt-get update -qq
quiet apt-get install -y -qq --no-install-recommends "$package" gcc libc6-dev make flex bison bc \
  libelf-dev libssl-dev perl xz-utils curl ca-certificates cpio kmod
say "downloading Linux $version"
quiet curl -fsSL --retry 3 -o linux.tar.xz "https://cdn.kernel.org/pub/linux/kernel/v6.x/linux-$version.tar.xz"
echo "$sha256  linux.tar.xz" | sha256sum -c - >&2
mkdir src && tar -xJf linux.tar.xz -C src --strip-components=1 && rm linux.tar.xz && cd src
# What would be different in each build.
export KBUILD_BUILD_USER=safepit KBUILD_BUILD_HOST=safepit KBUILD_BUILD_VERSION=1
KBUILD_BUILD_TIMESTAMP=$(date -u -r Makefile '+%Y-%m-%d %H:%M:%S UTC')
export KBUILD_BUILD_TIMESTAMP ARCH="$karch" CROSS_COMPILE="$cross"
quiet make KCONFIG_ALLCONFIG=../fragment alldefconfig
missing=""
for o in $(sed -n 's/^CONFIG_\([A-Z0-9_]*\)=y$/\1/p' ../fragment); do
  case " $foreign " in *" $o "*) continue ;; esac
  grep -qx "CONFIG_$o=y" .config || missing="$missing $o"
done
for o in $(sed -n 's/^# CONFIG_\([A-Z0-9_]*\) is not set$/\1/p' ../fragment); do
  if grep -qE "^CONFIG_$o=[ym]" .config; then missing="$missing !$o"; fi
done
[ -z "$missing" ] || { say "Linux $version does not take these options of the fragment:$missing"; exit 1; }
say "compiling with $jobs CPUs"
quiet make -j"$jobs" "$(basename "$image")"
# The symbols are for a debugger, and three quarters of the file.
[ "$image" != vmlinux ] || "${cross}strip" --strip-debug vmlinux
cp "$image" /build/kernel
cp .config /build/config
tar -cf - -C /build kernel config
SCRIPT
} | docker run --rm -i ${CPUS:+--cpus "$CPUS"} "$IMAGE" sh > "$tmp/out.tar"
tar -xf "$tmp/out.tar" -C "$tmp" kernel config
[ -s "$tmp/kernel" ] || { echo "error: the build gave no kernel" >&2; exit 1; }
chmod 0644 "$tmp/kernel" "$tmp/config"
mv -f "$tmp/config" "$out.config"
mv -f "$tmp/kernel" "$out"
echo "$out is Linux $VERSION for $arch" >&2
