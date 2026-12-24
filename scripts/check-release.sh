#!/bin/sh
# Checks a release directory (make release) before anyone downloads it: the
# files, their checksums, the architecture and version of the binaries, the
# guest agent and packages in the templates, and an install from it by both
# installers, into a temporary directory. On macOS install.sh, which is for Linux
# servers, is left out.
#
# Usage: sh scripts/check-release.sh [dist] [version]

set -eu

ROOT=$(cd "$(dirname "$0")/.." && pwd)
DIST=$(cd "${1:-$ROOT/dist}" && pwd)
VERSION=${2:-}

fail() {
  echo "check-release: $*" >&2
  exit 1
}

cd "$DIST"

expected="LICENSE SHA256SUMS THIRD_PARTY_NOTICES base-rootfs-amd64.tar.gz base-rootfs-arm64.tar.gz install-cli.sh install.sh safepit-darwin-amd64 safepit-darwin-arm64 safepit-gateway@.service safepit-linux-amd64 safepit-linux-arm64 safepit-node.service safepit-server.service selfhost.sh"
# shellcheck disable=SC2012 # the names are ours
found=$(LC_ALL=C ls | tr '\n' ' ' | sed 's/ $//')
[ "$found" = "$expected" ] || fail "expected: $expected
found:    $found"

if command -v sha256sum >/dev/null 2>&1; then
  sha256sum -c SHA256SUMS
else
  shasum -a 256 -c SHA256SUMS
fi
# Every file but the list itself.
[ "$(wc -l < SHA256SUMS)" -eq 14 ] || fail "SHA256SUMS does not list every file"

# e_machine of the ELF header: 62 is x86-64, 183 is AArch64.
machine() {
  od -An -tu1 -j18 -N1 "$1" | tr -d ' '
}
[ "$(machine safepit-linux-amd64)" = 62 ] || fail "safepit-linux-amd64 is not an x86-64 binary"
[ "$(machine safepit-linux-arm64)" = 183 ] || fail "safepit-linux-arm64 is not an AArch64 binary"
# A 64-bit Mach-O header: the magic number, then the processor.
macho() {
  od -An -tx1 -N8 "$1" | tr -d ' \n'
}
[ "$(macho safepit-darwin-amd64)" = cffaedfe07000001 ] || fail "safepit-darwin-amd64 is not an x86-64 macOS binary"
[ "$(macho safepit-darwin-arm64)" = cffaedfe0c000001 ] || fail "safepit-darwin-arm64 is not an arm64 macOS binary"

for name in 'The Go standard library and runtime' modernc.org/sqlite; do
  grep -q "^$name" THIRD_PARTY_NOTICES || fail "THIRD_PARTY_NOTICES does not have $name"
done

grep -qx "  RELEASE=\"${VERSION:+v$VERSION}\"" selfhost.sh || fail "selfhost.sh does not install this release"

target=$(mktemp -d)
trap 'rm -rf "$target"' EXIT
trap 'exit 130' HUP INT TERM

# check_agent <arch>: the agent in a template is of the same release as sp. One
# for another architecture does not run here: its bytes must have the version.
check_agent() {
  [ -n "$VERSION" ] || return 0
  LC_ALL=C grep -aqF -- "$VERSION" "$target/program" ||
    fail "the guest agent in base-rootfs-$1.tar.gz is not $VERSION"
  case "$(uname -s) $(uname -m) $1" in
    "Linux x86_64 amd64" | "Linux aarch64 arm64")
      chmod 0755 "$target/program"
      got=$("$target/program" -version)
      [ "$got" = "guest-agent $VERSION" ] || fail "the guest agent in base-rootfs-$1.tar.gz says: $got"
      ;;
  esac
}

# check_rootfs <arch> <e_machine>
check_rootfs() {
  tar -tzf "base-rootfs-$1.tar.gz" > "$target/files"
  for name in guest-agent ip; do
    path=$(grep -E "^(usr/)?s?bin/$name\$" "$target/files" | head -n 1)
    [ -n "$path" ] || fail "base-rootfs-$1.tar.gz has no $name"
    tar -xzOf "base-rootfs-$1.tar.gz" "$path" > "$target/program"
    [ "$(machine "$target/program")" = "$2" ] || fail "$path in base-rootfs-$1.tar.gz is for another architecture"
    [ "$name" != guest-agent ] || check_agent "$1"
  done
  if grep -q zz-safepit-build "$target/files"; then
    fail "base-rootfs-$1.tar.gz still has the apt settings of its build"
  fi
  tar -xzOf "base-rootfs-$1.tar.gz" var/lib/dpkg/status > "$target/program"
  if ! grep -q '^Status: ' "$target/program" ||
    grep '^Status: ' "$target/program" | grep -qv ' ok installed$'; then
    fail "base-rootfs-$1.tar.gz has packages that are not configured"
  fi
  tar -xzOf "base-rootfs-$1.tar.gz" etc/ssl/certs/ca-certificates.crt > "$target/program"
  grep -q 'BEGIN CERTIFICATE' "$target/program" || fail "base-rootfs-$1.tar.gz has no CA certificates"
  rm -f "$target/files" "$target/program"
  echo "base-rootfs-$1.tar.gz: OK"
}
check_rootfs amd64 62
check_rootfs arm64 183

# check_version <binary>
check_version() {
  got=$("$1" version)
  echo "$got"
  [ -z "$VERSION" ] || [ "$got" = "safepit $VERSION" ] || fail "expected safepit $VERSION, the binary says: $got"
}

SAFEPIT_DOWNLOAD_URL="file://$DIST" SAFEPIT_INSTALL="$target/cli" sh ./install-cli.sh --no-modify-path
check_version "$target/cli/bin/sp"

if [ "$(uname -s)" != Linux ]; then
  echo "check-release: not Linux: install.sh was not run"
  exit 0
fi

SAFEPIT_DOWNLOAD_URL="file://$DIST" SAFEPIT_INSTALL_ROOT="$target" sh ./install.sh
check_version "$target/usr/local/bin/sp"
