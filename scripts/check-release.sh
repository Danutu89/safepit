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

expected="LICENSE SHA256SUMS THIRD_PARTY_NOTICES base-rootfs-amd64.tar.gz base-rootfs-arm64.tar.gz install-cli.sh install.sh node-install.sh safepit-darwin-amd64 safepit-darwin-arm64 safepit-gateway@.service safepit-linux-amd64 safepit-linux-arm64 safepit-node.service safepit-server.service selfhost.sh"
count=15
# In a release on GitHub (make release AGENT_TEMPLATES=...).
if [ -e coding-agent-rootfs-amd64.tar.gz ] || [ -e coding-agent-rootfs-arm64.tar.gz ]; then
  expected=$(printf '%s' "$expected" | sed 's/ install-cli.sh/ coding-agent-rootfs-amd64.tar.gz coding-agent-rootfs-arm64.tar.gz&/')
  count=17
fi
if [ -e docker-rootfs-amd64.tar.gz ] || [ -e docker-rootfs-arm64.tar.gz ]; then
  expected=$(printf '%s' "$expected" | sed 's/ install-cli.sh/ docker-rootfs-amd64.tar.gz docker-rootfs-arm64.tar.gz&/')
  count=$((count + 2))
fi
# Signed by release.yml when it has the key; never listed in SHA256SUMS.
if [ -e SHA256SUMS.sig ]; then
  expected=$(printf '%s' "$expected" | sed 's/ SHA256SUMS / SHA256SUMS SHA256SUMS.sig /')
fi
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
[ "$(wc -l < SHA256SUMS)" -eq "$count" ] || fail "SHA256SUMS does not list every file"

# The signature, by the rules of sp upgrade: a build that knows a release key
# refuses a release without a good signature.
case "$(uname -s) $(uname -m)" in
  "Linux x86_64") self=safepit-linux-amd64 ;;
  "Linux aarch64") self=safepit-linux-arm64 ;;
  "Darwin x86_64") self=safepit-darwin-amd64 ;;
  "Darwin arm64") self=safepit-darwin-arm64 ;;
  *) self="" ;;
esac
if [ -n "$self" ]; then
  "./$self" release verify . || fail "the signature of SHA256SUMS is not good for $self"
fi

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

for name in selfhost.sh node-install.sh install-cli.sh; do
  grep -qx "  RELEASE=\"${VERSION:+v$VERSION}\"" "$name" || fail "$name does not install this release"
done

target=$(mktemp -d)
trap 'rm -rf "$target"' EXIT
trap 'exit 130' HUP INT TERM

# check_agent <template> <arch>: the agent in a template is of the same release as sp. One
# for another architecture does not run here: its bytes must have the version.
check_agent() {
  [ -n "$VERSION" ] || return 0
  LC_ALL=C grep -aqF -- "$VERSION" "$target/program" ||
    fail "the guest agent in $1-rootfs-$2.tar.gz is not $VERSION"
  case "$(uname -s) $(uname -m) $2" in
    "Linux x86_64 amd64" | "Linux aarch64 arm64")
      chmod 0755 "$target/program"
      got=$("$target/program" -version)
      [ "$got" = "guest-agent $VERSION" ] || fail "the guest agent in $1-rootfs-$2.tar.gz says: $got"
      ;;
  esac
}

# check_rootfs <template> <arch> <e_machine>
check_rootfs() {
  tar -tzf "$1-rootfs-$2.tar.gz" > "$target/files"
  for name in guest-agent safepit-init ip; do
    path=$(grep -E "^(usr/)?s?bin/$name\$" "$target/files" | head -n 1)
    [ -n "$path" ] || fail "$1-rootfs-$2.tar.gz has no $name"
    tar -xzOf "$1-rootfs-$2.tar.gz" "$path" > "$target/program"
    [ "$(machine "$target/program")" = "$3" ] || fail "$path in $1-rootfs-$2.tar.gz is for another architecture"
    [ "$name" != guest-agent ] || check_agent "$1" "$2"
  done
  if grep -q zz-safepit-build "$target/files"; then
    fail "$1-rootfs-$2.tar.gz still has the apt settings of its build"
  fi
  tar -xzOf "$1-rootfs-$2.tar.gz" var/lib/dpkg/status > "$target/program"
  if ! grep -q '^Status: ' "$target/program" ||
    grep '^Status: ' "$target/program" | grep -qv ' ok installed$'; then
    fail "$1-rootfs-$2.tar.gz has packages that are not configured"
  fi
  tar -xzOf "$1-rootfs-$2.tar.gz" etc/ssl/certs/ca-certificates.crt > "$target/program"
  grep -q 'BEGIN CERTIFICATE' "$target/program" || fail "$1-rootfs-$2.tar.gz has no CA certificates"
  rm -f "$target/files" "$target/program"
  echo "$1-rootfs-$2.tar.gz: OK"
}
check_rootfs base amd64 62
check_rootfs base arm64 183

# check_free_agents <arch>: Claude Code and Antigravity CLI are only their makers'
# to distribute. The image has the script that gets them, and not the programs.
check_free_agents() {
  tar -tzf "coding-agent-rootfs-$1.tar.gz" > "$target/files"
  for path in usr/local/lib/safepit/vendor-agents usr/local/bin/codex usr/local/bin/opencode usr/sbin/sshd; do
    grep -qx "$path" "$target/files" || fail "coding-agent-rootfs-$1.tar.gz has no $path"
  done
  if grep -E '(^|/)(@anthropic-ai|antigravity|claude)(/|$)|^usr/local/lib/agy/.' "$target/files" >&2; then
    fail "coding-agent-rootfs-$1.tar.gz has a program that a release may not have (above)"
  fi
  check_size "coding-agent-rootfs-$1.tar.gz"
}

# check_docker <arch>: Docker Engine and what it needs, all under free licences,
# which the image names.
check_docker() {
  tar -tzf "docker-rootfs-$1.tar.gz" > "$target/files"
  for path in usr/bin/dockerd usr/bin/containerd usr/libexec/docker/cli-plugins/docker-compose usr/local/bin/dev-docker usr/share/doc/docker-ce/copyright; do
    grep -qx "$path" "$target/files" || fail "docker-rootfs-$1.tar.gz has no $path"
  done
  if grep -E '(^|/)(@anthropic-ai|antigravity|claude|google|chrome|docker-desktop)(/|$)' "$target/files" >&2; then
    fail "docker-rootfs-$1.tar.gz has a program that a release may not have (above)"
  fi
  check_size "docker-rootfs-$1.tar.gz"
}

# check_size <file>: GitHub takes no file of 2 GiB or more.
check_size() {
  [ "$(wc -c < "$1")" -lt 2147483648 ] || fail "$1 is too large for a release"
}
if [ -e coding-agent-rootfs-amd64.tar.gz ]; then
  for a in amd64 arm64; do check_free_agents "$a"; done
  check_rootfs coding-agent amd64 62
  check_rootfs coding-agent arm64 183
fi
if [ -e docker-rootfs-amd64.tar.gz ]; then
  for a in amd64 arm64; do check_docker "$a"; done
  check_rootfs docker amd64 62
  check_rootfs docker arm64 183
fi

# check_version <binary>
check_version() {
  got=$("$1" version)
  echo "$got"
  [ -z "$VERSION" ] || [ "$got" = "safepit $VERSION" ] || fail "expected safepit $VERSION, the binary says: $got"
}

SAFEPIT_DOWNLOAD_URL="file://$DIST" SAFEPIT_INSTALL="$target/cli" sh ./install-cli.sh --no-modify-path --no-skills
check_version "$target/cli/bin/sp"

if [ "$(uname -s)" != Linux ]; then
  echo "check-release: not Linux: install.sh was not run"
  exit 0
fi

SAFEPIT_DOWNLOAD_URL="file://$DIST" SAFEPIT_INSTALL_ROOT="$target" sh ./install.sh
check_version "$target/usr/local/bin/sp"
