#!/bin/sh
# Builds cmd/guest-init/init.c, PID 1 of the VMs, as a static program with musl.
#
# On a machine with the packages of Debian for it, their compiler makes it:
#   gcc-x86-64-linux-gnu (gcc on amd64) and musl-dev for amd64,
#   gcc-aarch64-linux-gnu (gcc on arm64) and musl-dev for arm64;
#   the musl-dev of another architecture needs dpkg --add-architecture first.
# Elsewhere the same packages do it in a container, for any architecture without
# emulation: that needs Docker.
#
# Usage: sh scripts/build-init.sh amd64|arm64 <output>
set -eu

[ $# -eq 2 ] || { echo "usage: sh scripts/build-init.sh amd64|arm64 <output>" >&2; exit 2; }
arch=$1 out=$2
case "$arch" in
  amd64) cpu=x86_64 package=gcc-x86-64-linux-gnu ;;
  arm64) cpu=aarch64 package=gcc-aarch64-linux-gnu ;;
  *) echo "error: unsupported arch '$arch' (want amd64 or arm64)" >&2; exit 2 ;;
esac
root=$(cd "$(dirname "$0")/.." && pwd)
src=$root/cmd/guest-init/init.c
IMAGE=debian:bookworm-slim # that of templates/base

# compile <source> <output>. Without the specs of musl-gcc, which exist only for the
# compiler of the machine: the headers and the start files are named here.
compile() {
  gcc=$cpu-linux-gnu-gcc lib=/usr/lib/$cpu-linux-musl
  "$gcc" -std=gnu11 -Wall -Wextra -Werror -Os -ffunction-sections -fno-pie -fno-asynchronous-unwind-tables \
    -nostdinc -isystem "/usr/include/$cpu-linux-musl" -isystem "$("$gcc" -print-file-name=include)" \
    -nostdlib -static -no-pie -s -Wl,--gc-sections -Wl,--build-id=none -Wl,-z,noexecstack \
    -o "$2" "$lib/crt1.o" "$lib/crti.o" "$1" -Wl,--start-group "$lib/libc.a" -lgcc -Wl,--end-group "$lib/crtn.o"
}

# The output only appears whole: make takes a file that is there for done.
tmp=$out.tmp.$$
trap 'rm -f "$tmp"' EXIT
if command -v "$cpu-linux-gnu-gcc" >/dev/null 2>&1 && [ -f "/usr/lib/$cpu-linux-musl/libc.a" ]; then
  compile "$src" "$tmp"
elif command -v docker >/dev/null 2>&1; then
  # The source goes in and the program comes out through pipes: nothing is mounted.
  {
    echo "set -eu; cpu=$cpu"
    sed -n '/^compile() {$/,/^}$/p' "$0"
    cat <<SCRIPT
{
  dpkg --add-architecture $arch
  apt-get update -qq
  apt-get install -y -qq --no-install-recommends $package musl-dev:$arch
} </dev/null >/tmp/log 2>&1 || { cat /tmp/log >&2; exit 1; }
cat > /tmp/init.c <<'SOURCE'
SCRIPT
    cat "$src"
    printf 'SOURCE\ncompile /tmp/init.c /tmp/init >&2\ncat /tmp/init\n'
  } | docker run --rm -i "$IMAGE" sh > "$tmp"
else
  echo "error: $out needs Docker, or on Debian these packages:" >&2
  echo "  dpkg --add-architecture $arch && apt-get update && apt-get install -y --no-install-recommends $package musl-dev:$arch" >&2
  exit 1
fi
chmod 0755 "$tmp"
mv -f "$tmp" "$out"
