#!/bin/sh
# Makes this Linux server a node of a Safepit gateway, with one command: the
# runtime, the disk, the kernel and the templates, the service, and the entry test
# that opens it for sandboxes. See usage below and "Add a node with one command"
# in docs/INSTALL.md.
#
# The binary and the unit are installed by install.sh of the same release. What
# this script has in common with selfhost.sh is copied from there, so that each
# can be downloaded alone; scripts/pins_test.go keeps the versions the same.
#
# SAFEPIT_INSTALL_ROOT is a test-only prefix, as in install.sh.
#
# The whole body is a function called on the last line, so a truncated
# download executes nothing.

main() {
  set -eu
  # The caller's umask must not decide who can write the binaries.
  umask 022
  # A plain user on Debian has no sbin in PATH, where mkfs.ext4 is.
  PATH="$PATH:/usr/local/sbin:/usr/sbin:/sbin"

  # --- pinned downloads ------------------------------------------------

  FC_VERSION=v1.19.0
  FC_URL=https://github.com/firecracker-microvm/firecracker/releases/download
  # The guest kernel of Firecracker's own CI.
  KERNEL_VERSION=6.1.155
  KERNEL_URL=https://s3.amazonaws.com/spec.ccfc.min/firecracker-ci/v1.15
  GV_VERSION=20261221
  GV_URL=https://storage.googleapis.com/gvisor/releases/release

  # The same as in selfhost.sh.
  set_pins() {
    case "$MACHINE" in
      x86_64)
        FC_SHA256=400ed33374acad0ab938d0462bfcc4b86a972ea0ae36c8caaab2cf9dc9df5d4a
        KERNEL_SHA256=e20e46d0c36c55c0d1014eb20576171b3f3d922260d9f792017aeff53af3d4f2
        GV_SHA512_bz2=65c0f20ad32e048f78b9cd93f9802a2fb6d6ba22cc1e2cd9036efd5b091c2605775bcb8d666ec7157335969bd829e7e4b8509f51ab0cb53ef2265becf8f92f2c
        ;;
      aarch64)
        FC_SHA256=73ff6d342a3a318c8c233325dbcbc422ee40713ea174d53c190bf76cd2f6d19d
        KERNEL_SHA256=e3544b10603acbf3db492cb52e000d22ba202cb4b63b9add027565683e11c591
        GV_SHA512_bz2=f8c2cb8dfd305162577ea301d88d0b3d8f393eb19ea9e6f849b4bf6a43fd9c101e2ea6e47f5cbb857c9f6550c905fe5c11d815cd14ce7ce88a59327e2e8ea9a6
        ;;
    esac
  }

  # --- the releases of Safepit -----------------------------------------

  REPO=https://github.com/Danutu89/safepit
  # "make release" writes its tag here: the script of a release installs that
  # release. Empty: name one with --release, or use --from.
  RELEASE=""

  # --- state -----------------------------------------------------------

  ROOT="${SAFEPIT_INSTALL_ROOT:-}"
  case "$ROOT" in
    ""|"/") ROOT="" ;;
    *) ROOT="${ROOT%/}" ;;
  esac
  BINDIR="$ROOT/usr/local/bin"
  LIBDIR="$ROOT/usr/local/lib/safepit"
  UNITDIR="$ROOT/etc/systemd/system"
  ETCDIR="$ROOT/etc/safepit"
  ENVFILE="$ETCDIR/node.env"
  UNIT=safepit-node.service
  WHERE=/var/lib/safepit-node
  DATADIR="$ROOT$WHERE"
  # The data volume of a disk without reflink.
  IMAGE_PATH="$WHERE.xfs"
  IMAGE="$ROOT$IMAGE_PATH"
  MOUNT_UNIT='var-lib-safepit\x2dnode.mount' # as systemd-escape --path says
  DROPIN="$UNITDIR/$UNIT.d/data-volume.conf"
  VOLUME_MIN_GIB=10
  VOLUME_KEEP_GIB=5

  JOIN_URL=""
  TOKEN="${SAFEPIT_JOIN_TOKEN:-}"
  TOKEN_FILE="${SAFEPIT_JOIN_TOKEN_FILE:-}"
  AWS_ID="${AWS_ACCESS_KEY_ID:-}"
  AWS_KEY="${AWS_SECRET_ACCESS_KEY:-}"
  # From here on they go where they have to, and not to every program.
  unset SAFEPIT_JOIN_TOKEN SAFEPIT_JOIN_TOKEN_FILE AWS_ACCESS_KEY_ID AWS_SECRET_ACCESS_KEY
  STDIN_SECRETS=0
  NODE_ID=""
  RUNTIME_WANT=""
  LEVEL=""
  SNAPSHOTS=""
  NODE_ARGS=""
  CHECK_ARGS=""
  TEMPLATES=base
  RELEASE_WANT=""
  FROM=""
  UNINSTALL=0
  STAGE=""

  log() { printf '%s\n' "$*"; }
  step() { printf '\n==> %s\n' "$*"; }
  warn() { printf 'warning: %s\n' "$*" >&2; }
  err() { printf 'error: %s\n' "$*" >&2; }
  die() { err "$*"; exit 1; }

  cleanup() {
    rc=$?
    trap '' HUP INT PIPE TERM
    [ -z "$STAGE" ] || rm -rf "${STAGE:?}"
    exit "$rc"
  }
  trap cleanup EXIT
  trap 'exit 129' HUP
  trap 'exit 130' INT
  trap 'exit 141' PIPE
  trap 'exit 143' TERM

  usage() {
    cat <<'EOT'
Makes this Linux server (Ubuntu, Debian) a node of a Safepit gateway.

Usage:
  SAFEPIT_JOIN_TOKEN=... sh node-install.sh [options] <gateway-url>
  sh node-install.sh --join-token-file FILE [options] <gateway-url>
  sh node-install.sh --uninstall   remove the service and the binary; data stays

Installs Firecracker with its jailer (gVisor without /dev/kvm), a data volume that
clones files, the guest kernel, the base template and safepit-node.service, which
connects to the gateway from here: no port is opened. The node stays closed for
sandboxes until this machine has passed its entry test (sp node check), which this
script runs at the end. Run it again to test again, or with a new token when the
first one was refused.

The join token never goes on the command line, where every user can read it.
It asks for the password of sudo when it doesn't run as root.

Options:
  --join-token-file FILE  read the join token from FILE, not SAFEPIT_JOIN_TOKEN
  --id NAME               name of the node (default: the name of this machine)
  --check full|short      the entry test. short: for your own sandboxes on your own
                          machine; it allows gVisor, and only tells what is slow.
                          full: for everybody's. Default: short with the token of an
                          owner (spjo_...), else full
  --runtime NAME          auto (default), firecracker or gvisor
  --snapshots URL         where sandboxes sleep, s3://bucket/prefix?endpoint=...
                          Its keys are read from AWS_ACCESS_KEY_ID and
                          AWS_SECRET_ACCESS_KEY. The full test needs it
  --templates "A B"       templates to install (default: base)
  --node-args "ARGS"      more flags for sp join, such as --port-speed=1000
  --check-args "ARGS"     more flags for sp node check, such as --cpu-group=T2
  --release TAG           install this release, like v1.2.3. Default: the one that
                          this script came with
  --from DIR|URL          a release directory, or its https URL, instead of GitHub
  -h, --help              this help
EOT
  }

  # --- arguments -------------------------------------------------------

  # only <allowed characters, for tr> <value>
  only() { [ -z "$(printf '%s' "$2" | LC_ALL=C tr -d "$1")" ]; }

  parse_args() {
    while [ "$#" -gt 0 ]; do
      case "$1" in
        --join-token-file|--id|--check|--runtime|--snapshots|--templates|--node-args|--check-args|--release|--from)
          { [ "$#" -ge 2 ] && [ -n "$2" ]; } || die "$1 needs a value (see --help)"
          case "$1" in
            --join-token-file) TOKEN_FILE=$2 ;;
            --id) NODE_ID=$2 ;;
            --check) LEVEL=$2 ;;
            --runtime) RUNTIME_WANT=$2 ;;
            --snapshots) SNAPSHOTS=$2 ;;
            --templates) TEMPLATES=$2 ;;
            --node-args) NODE_ARGS=$2 ;;
            --check-args) CHECK_ARGS=$2 ;;
            --release) RELEASE_WANT=$2; FROM="" ;;
            --from) FROM=$2; RELEASE_WANT="" ;;
          esac
          shift
          ;;
        --secrets-from-stdin) STDIN_SECRETS=1 ;; # of this script itself, below sudo
        --uninstall) UNINSTALL=1 ;;
        -h|--help) usage; exit 0 ;;
        # Not the value: it may be a token given the wrong way.
        -*=*) die "unknown argument: ${1%%=*} (values follow after a space; see --help)" ;;
        -*) die "unknown argument: $1 (see --help)" ;;
        *)
          case "$1" in
            http://*|https://*) ;;
            *) die "the gateway must be a URL, https://...; a join token goes in SAFEPIT_JOIN_TOKEN or a file, never here" ;;
          esac
          [ -z "$JOIN_URL" ] || die "give one gateway URL"
          JOIN_URL=${1%/}
          ;;
      esac
      shift
    done
    [ "$UNINSTALL" -eq 0 ] || return 0

    [ -n "$JOIN_URL" ] || die "which gateway? SAFEPIT_JOIN_TOKEN=... sh node-install.sh https://safepit.example.com (see --help)"
    # These go to an environment file that systemd reads, where quotes, backslashes
    # and $ have a meaning.
    only 'A-Za-z0-9._~:/[]-' "$JOIN_URL" ||
      die "the gateway URL must be plain: no user name, password, query or fragment"
    case "$JOIN_URL" in
      http://127.0.0.1|http://127.0.0.1[:/]*|http://localhost|http://localhost[:/]*|'http://[::1]'*) ;;
      http://*) die "the gateway URL must start with https://: the join token would travel in clear" ;;
    esac
    only 'A-Za-z0-9._-' "$NODE_ID" || die "--id takes letters, digits, dots, - and _"
    only 'A-Za-z0-9._~:/?@&=+,%-' "$SNAPSHOTS" || die "--snapshots contains characters that do not belong in a URL"
    for v in "$NODE_ARGS" "$CHECK_ARGS"; do
      only 'A-Za-z0-9 ._~:/@=+,%*-' "$v" || die "--node-args and --check-args take flags separated by spaces, without quotes"
    done
    only 'a-z0-9 -' "$TEMPLATES" || die "--templates takes names of templates separated by spaces"
    case " $NODE_ARGS " in
      *" --token"*|*" -token"*) die "the join token goes in SAFEPIT_JOIN_TOKEN or a file, never in --node-args" ;;
      *entry-check*) die "choose the entry test with --check" ;;
      *" --no-jailer"*|*" -no-jailer"*) die "a node without the jailer of Firecracker is not for this script" ;;
    esac
    case "$LEVEL" in
      ""|full|short) ;;
      *) die "--check must be full or short" ;;
    esac
    case "$RUNTIME_WANT" in
      auto) RUNTIME_WANT="" ;;
      ""|firecracker|gvisor) ;;
      local) die "--runtime local has no isolation, and is refused on every node; use firecracker or gvisor" ;;
      *) die "--runtime must be auto, firecracker or gvisor" ;;
    esac
    if [ -n "$RELEASE_WANT" ]; then
      case "$RELEASE_WANT" in v[0-9]*) ;; *) die "--release needs a tag like v1.2.3" ;; esac
      only 'A-Za-z0-9.-' "$RELEASE_WANT" || die "--release needs a tag like v1.2.3"
    fi
    case "$FROM" in
      "") ;;
      https://?*)
        case "$FROM" in *[?#@]*) die "--from takes the plain URL of a directory" ;; esac
        FROM=${FROM%/}
        ;;
      *://*) die "--from must be a directory or start with https://" ;;
      *)
        [ -f "$FROM/SHA256SUMS" ] || die "--from: $FROM is not a release directory (no SHA256SUMS)"
        FROM=$(cd "$FROM" && pwd)
        ;;
    esac
  }

  # read_secrets: what the run before sudo had in its environment.
  read_secrets() {
    [ "$STDIN_SECRETS" -eq 1 ] || return 0
    IFS= read -r TOKEN || true
    IFS= read -r AWS_ID || true
    IFS= read -r AWS_KEY || true
  }

  read_token() {
    if [ -n "$TOKEN_FILE" ]; then
      [ -r "$TOKEN_FILE" ] || die "--join-token-file: $TOKEN_FILE is not there, or not readable"
      TOKEN=$(cat "$TOKEN_FILE")
    fi
    TOKEN=$(printf '%s' "$TOKEN" | tr -d '\r\n')
    [ -n "$TOKEN" ] || die "a join token is needed: set SAFEPIT_JOIN_TOKEN, or name a file with --join-token-file (never on the command line)"
    only 'A-Za-z0-9._~+/=-' "$TOKEN" || die "the join token has characters that no token has; copy it again"
    only 'A-Za-z0-9._~+/=-' "$AWS_ID$AWS_KEY" || die "AWS_ACCESS_KEY_ID or AWS_SECRET_ACCESS_KEY has characters that no key has"
  }

  # --- helpers ---------------------------------------------------------

  digest() { "sha$1sum" "$2" | awk '{print $1}'; }

  # check_digest <256|512> <what> <file> <expected>
  check_digest() {
    [ -n "$4" ] || die "no checksum is known for $2"
    got=$(digest "$1" "$3")
    [ "$got" = "$4" ] || die "checksum mismatch for $2: expected $4, got $got; it was not installed"
  }

  # download <what> <url> <out>. https to the end, also after a redirect.
  download() {
    log "downloading $1"
    # curl 8.14.1 exits with 0 after a 404 when it was told to retry; there is no
    # file then.
    { curl -fsSL --proto '=https' --proto-redir '=https' --retry 3 --connect-timeout 20 -o "$3" "$2" && [ -f "$3" ]; } ||
      die "failed to download $1 from $2. Run the script again to retry"
  }

  # sum_of <name>: its checksum in the SHA256SUMS of the release.
  sum_of() {
    awk -v n="$1" '{ f=$2; sub(/^\*/, "", f); if (f == n) { print $1; exit } }' "$BUNDLE/SHA256SUMS"
  }

  # take_file <name>: a file of the release, in $BUNDLE and checked.
  take_file() {
    if [ "$REMOTE" -eq 1 ]; then
      download "$1" "$BASE/$1" "$BUNDLE/$1"
    fi
    [ -f "$BUNDLE/$1" ] || die "$BUNDLE has no $1; copy the whole directory"
    check_digest 256 "$1" "$BUNDLE/$1" "$(sum_of "$1")"
  }

  # env_value <name>: the value systemd reads from node.env, or nothing.
  env_value() {
    sed -n "s/^$1=//p" "$ENVFILE" 2>/dev/null | tail -n 1 |
      sed -e 's/^"\(.*\)"$/\1/' -e "s/^'\(.*\)'\$/\1/"
  }

  # Without the -e test, opening with <> would create a missing /dev/kvm.
  kvm_usable() { [ -e "$ROOT/dev/kvm" ] && (: <> "$ROOT/dev/kvm") 2>/dev/null; }

  free_gib() {
    d=$DATADIR
    while [ ! -e "$d" ]; do d=$(dirname "$d"); done
    df -Pk "$d" 2>/dev/null | awk 'NR == 2 {print int($4 / 1048576)}'
  }

  # --- checks ----------------------------------------------------------

  check_platform() {
    os=$(uname -s 2>/dev/null || printf unknown)
    [ "$os" = Linux ] || die "this is $os; a node is a Linux server: run the script there"
    MACHINE=$(uname -m 2>/dev/null || printf unknown)
    case "$MACHINE" in
      x86_64|amd64) MACHINE=x86_64; ARCH=amd64 ;;
      aarch64|arm64) MACHINE=aarch64; ARCH=arm64 ;;
      *) die "unsupported architecture '$MACHINE' (want x86_64 or aarch64)" ;;
    esac
    set_pins
    { [ -d "$ROOT/run/systemd/system" ] && command -v systemctl >/dev/null 2>&1; } ||
      die "systemd does not run here; the service of the node needs it"
    [ "$UNINSTALL" -eq 0 ] || return 0
    release=$(uname -r)
    major=${release%%.*}
    minor=${release#*.}
    minor=${minor%%[!0-9]*}
    case "$major$minor" in
      ""|*[!0-9]*) warn "cannot read the kernel version from '$release'; it must be 5.9 or newer" ;;
      *)
        if [ "$major" -lt 5 ] || { [ "$major" -eq 5 ] && [ "${minor:-0}" -lt 9 ]; }; then
          die "Linux $release is too old; the runtimes need 5.9 or newer"
        fi
        ;;
    esac
    controllers=$(cat "$ROOT/sys/fs/cgroup/cgroup.controllers" 2>/dev/null) ||
      die "cgroup v2 is not mounted at /sys/fs/cgroup. Boot with systemd.unified_cgroup_hierarchy=1, or use a newer distribution"
    for c in cpu memory; do
      case " $controllers " in
        *" $c "*) ;;
        *) die "the cgroup v2 controller '$c' is not available (/sys/fs/cgroup/cgroup.controllers)" ;;
      esac
    done
  }

  choose_level() {
    [ -z "$LEVEL" ] || return 0
    case "$TOKEN" in
      spjo_*) LEVEL=short ;; # a machine of an owner, for its own sandboxes only
      *) LEVEL=full ;;
    esac
  }

  choose_runtime() {
    RUNTIME=$RUNTIME_WANT
    if [ -z "$RUNTIME" ]; then
      RUNTIME=gvisor
      ! kvm_usable || RUNTIME=firecracker
    fi
    if [ "$RUNTIME" = firecracker ]; then
      kvm_usable || die "Firecracker needs /dev/kvm, which does not open on this machine. Turn on virtualization (or nested virtualization, on a VPS)"
      log "runtime: Firecracker, /dev/kvm works"
      return 0
    fi
    why="gVisor was asked for"
    kvm_usable || why="this machine has no usable /dev/kvm"
    [ "$LEVEL" = short ] ||
      die "a node for everybody's sandboxes needs Firecracker, and $why. Use a machine with virtualization. If only your own sandboxes will run here, add --check short. Nothing was changed"
    warn "this node uses gVisor and not Firecracker: $why. Sandboxes are isolated by a kernel in user space, not each by a virtual machine. That is weaker, some programs run slower or not at all, and sandboxes can't move to or from nodes with Firecracker"
  }

  need_tool() { # <command> <Debian packages>
    command -v "$1" >/dev/null 2>&1 && return 0
    MISSING="$MISSING $1"
    PACKAGES="$PACKAGES $2"
  }

  find_missing() {
    MISSING=""
    PACKAGES=""
    need_tool curl "curl ca-certificates"
    need_tool tar tar
    need_tool gzip gzip
    need_tool awk mawk
    need_tool sha256sum coreutils
    if [ "$RUNTIME" = firecracker ]; then
      need_tool mkfs.ext4 e2fsprogs
    else
      need_tool bzip2 bzip2
    fi
  }

  apt_install() { # <package>...
    log "installing with apt-get: $*"
    { DEBIAN_FRONTEND=noninteractive apt-get update -qq &&
      DEBIAN_FRONTEND=noninteractive apt-get install -y -qq -o Dpkg::Use-Pty=0 "$@"; } < /dev/null >&2 || return 1
    hash -r
  }

  check_tools() {
    find_missing
    [ -n "$MISSING" ] || return 0
    if command -v apt-get >/dev/null 2>&1; then
      # shellcheck disable=SC2086 # one package per word
      apt_install $PACKAGES || die "apt-get could not install:$PACKAGES (see above)"
      find_missing
    fi
    [ -z "$MISSING" ] || die "missing on this machine:$MISSING. Install them and run the script again"
  }

  # --- the data volume -------------------------------------------------

  # Each Firecracker sandbox starts from a copy of its template's disk. On XFS
  # with reflink or btrfs the copy is a clone; on ext4 it is all the data, for
  # seconds. Where the disk has no reflink, a first install puts the whole data
  # directory on an XFS image. docs/INSTALL.md, "Data volume". A disk of its own
  # with XFS, mounted at $WHERE before, is used as it is.

  has_reflink() {
    probe="${1:?}/.safepit-reflink.$$"
    rc=0
    { printf x > "$probe" && cp --reflink=always "$probe" "$probe.2"; } 2>/dev/null || rc=1
    rm -f "${probe:?}" "${probe:?}.2"
    return "$rc"
  }

  xfs_known() {
    grep -qw xfs "$ROOT/proc/filesystems" 2>/dev/null && return 0
    # A module until the first XFS is mounted.
    [ -z "$ROOT" ] && command -v modprobe >/dev/null 2>&1 && modprobe -q xfs 2>/dev/null &&
      grep -qw xfs /proc/filesystems
  }

  no_volume() {
    warn "$1, so the data stays on the disk of $(dirname "$WHERE"), without reflink: each sandbox starts from a full copy of its template, and the full entry test fails. docs/INSTALL.md, \"Data volume\""
  }

  write_volume_units() {
    mkdir -p "$UNITDIR/$UNIT.d"
    cat > "$UNITDIR/$MOUNT_UNIT.tmp" <<EOT
# Written by node-install.sh: the node's data on an XFS image with reflink, where
# a copy of a template's disk is a clone (docs/INSTALL.md, "Data volume").
[Unit]
Description=Safepit node data volume
Documentation=$REPO/blob/main/docs/INSTALL.md
RequiresMountsFor=$IMAGE_PATH

[Mount]
What=$IMAGE_PATH
Where=$WHERE
Type=xfs
Options=loop,noatime

[Install]
WantedBy=multi-user.target
EOT
    mv -f "$UNITDIR/$MOUNT_UNIT.tmp" "$UNITDIR/$MOUNT_UNIT"
    cat > "$DROPIN.tmp" <<EOT
# Written by node-install.sh: the node starts once its data volume is mounted,
# never on the empty directory under it, and stops before it is unmounted.
[Unit]
RequiresMountsFor=$WHERE

[Service]
# Direct I/O on the loop device: the data is cached once, by XFS, and not again
# for the image behind it. Without it the volume works as well.
ExecStartPre=-/bin/sh -c 'losetup --direct-io=on "\$\$(findmnt -n -o SOURCE --mountpoint $WHERE)"'
EOT
    mv -f "$DROPIN.tmp" "$DROPIN"
    systemctl daemon-reload
  }

  mount_volume() {
    systemctl enable --now "$MOUNT_UNIT" && systemctl is-active --quiet "$MOUNT_UNIT"
  }

  drop_volume_units() {
    systemctl disable --now "$MOUNT_UNIT" >/dev/null 2>&1 || true
    rm -f "${UNITDIR:?}/${MOUNT_UNIT:?}" "${DROPIN:?}"
    rmdir "${UNITDIR:?}/${UNIT:?}.d" 2>/dev/null || true
    systemctl daemon-reload || true
  }

  # drop_image: of a volume that was never used.
  drop_image() { rm -f "${IMAGE:?}"; }

  # ensure_volume: before anything is written in $DATADIR. The volume of an
  # earlier run is mounted; a new one is made only for a first install.
  ensure_volume() {
    if [ -f "$UNITDIR/$MOUNT_UNIT" ]; then
      mount_volume || die "the data volume $IMAGE_PATH does not mount. See: journalctl -u '$MOUNT_UNIT' -n 50"
      return 0
    fi
    [ -z "$(ls -A "$DATADIR" 2>/dev/null)" ] || return 0
    if [ -f "$IMAGE" ]; then # kept by --uninstall
      log "mounting the data volume $IMAGE_PATH at $WHERE"
      write_volume_units
      mount_volume || die "the data volume $IMAGE_PATH does not mount. See: journalctl -u '$MOUNT_UNIT' -n 50"
      return 0
    fi
    [ "$RUNTIME" = firecracker ] || return 0
    parent=$(dirname "$DATADIR")
    mkdir -p "$parent"
    at=$parent
    [ ! -d "$DATADIR" ] || at=$DATADIR # maybe a disk of its own
    if has_reflink "$at"; then
      log "data: $WHERE clones files (reflink), so a sandbox's copy of its template costs nothing"
      return 0
    fi
    if [ -e "$ROOT/run/systemd/container" ]; then
      no_volume "this is a container, where a loop device would be the host's"
      return 0
    fi
    if [ ! -e "$ROOT/dev/loop-control" ]; then
      no_volume "the kernel has no loop devices"
      return 0
    fi
    if [ "$(cat "$ROOT/sys/fs/selinux/enforce" 2>/dev/null)" = 1 ]; then
      no_volume "SELinux enforces its policy, which would need a label for the volume"
      return 0
    fi
    if ! xfs_known; then
      no_volume "the kernel has no XFS"
      return 0
    fi
    free=$(free_gib) || free=""
    case "$free" in
      ""|*[!0-9]*) no_volume "cannot read the free space of $parent"; return 0 ;;
    esac
    keep=$((free / 4))
    [ "$keep" -ge "$VOLUME_KEEP_GIB" ] || keep=$VOLUME_KEEP_GIB
    size=$((free - keep))
    if [ "$size" -lt "$VOLUME_MIN_GIB" ]; then
      no_volume "$free GiB free is too little for a volume of $VOLUME_MIN_GIB GiB beside $keep GiB for the system"
      return 0
    fi
    if ! command -v mkfs.xfs >/dev/null 2>&1 && command -v apt-get >/dev/null 2>&1; then
      apt_install xfsprogs || true
    fi
    if ! command -v mkfs.xfs >/dev/null 2>&1; then
      no_volume "mkfs.xfs is missing (package xfsprogs)"
      return 0
    fi
    log "data volume: $size GiB of XFS with reflink in $IMAGE_PATH, mounted at $WHERE; $keep GiB stay free on the disk"
    # Reserved now, not sparse: an XFS whose image cannot grow on a full disk
    # loses writes it took as done.
    if ! fallocate -l "${size}G" "$IMAGE"; then
      drop_image
      no_volume "fallocate cannot reserve the image in $parent"
      return 0
    fi
    chmod 0600 "$IMAGE"
    if ! mkfs.xfs -q -L safepit-node -m reflink=1 "$IMAGE" >&2; then
      drop_image
      no_volume "mkfs.xfs could not make the volume (reflink needs xfsprogs 4.16 or newer)"
      return 0
    fi
    write_volume_units
    [ -d "$DATADIR" ] || mkdir -m 0700 "$DATADIR"
    if ! mount_volume; then
      drop_volume_units
      drop_image
      no_volume "the volume did not mount (journalctl -u '$MOUNT_UNIT')"
      return 0
    fi
    # The root of a new XFS is open to all.
    chmod 0700 "$DATADIR"
  }

  # --- install ---------------------------------------------------------

  stage_bundle() {
    if [ -z "$FROM" ]; then
      TAG=${RELEASE_WANT:-$RELEASE}
      BASE="$REPO/releases/download/$TAG"
      log "Safepit $TAG, from $REPO"
    else
      BASE=$FROM
    fi
    case "$BASE" in
      https://*)
        REMOTE=1
        BUNDLE="$STAGE/bundle"
        mkdir "$BUNDLE"
        download SHA256SUMS "$BASE/SHA256SUMS" "$BUNDLE/SHA256SUMS"
        ;;
      *) REMOTE=0; BUNDLE=$BASE ;;
    esac
    for f in "safepit-linux-$ARCH" install.sh "$UNIT"; do take_file "$f"; done
    for t in $TEMPLATES; do
      [ -n "$(sum_of "$t-rootfs-$ARCH.tar.gz")" ] || die "$BASE has no template $t for $ARCH"
    done
  }

  # A directory for each version, and links to it in $BINDIR, as selfhost.sh and
  # sp server upgrade have them.
  install_runtime() {
    if [ "$RUNTIME" = firecracker ]; then
      dir="$LIBDIR/firecracker-$FC_VERSION" bin=firecracker links="firecracker jailer"
    else
      dir="$LIBDIR/gvisor-$GV_VERSION" bin=runsc links=runsc
    fi
    if [ -e "$BINDIR/$bin" ] && [ ! -L "$BINDIR/$bin" ]; then
      log "keeping the $bin already on this machine: $BINDIR/$bin"
      return 0
    fi
    if [ ! -d "$dir" ]; then
      mkdir "$STAGE/runtime"
      if [ "$RUNTIME" = firecracker ]; then
        in="release-$FC_VERSION-$MACHINE"
        download "Firecracker $FC_VERSION" "$FC_URL/$FC_VERSION/firecracker-$FC_VERSION-$MACHINE.tgz" "$STAGE/pack"
        check_digest 256 "Firecracker $FC_VERSION" "$STAGE/pack" "$FC_SHA256"
        tar -xzf "$STAGE/pack" -C "$STAGE/runtime" "$in/firecracker-$FC_VERSION-$MACHINE" "$in/jailer-$FC_VERSION-$MACHINE"
        for b in firecracker jailer; do
          mv "$STAGE/runtime/$in/$b-$FC_VERSION-$MACHINE" "$STAGE/runtime/$b"
        done
        rmdir "${STAGE:?}/runtime/${in:?}"
      else
        download "gVisor $GV_VERSION" "$GV_URL/$GV_VERSION/$MACHINE/gvisor.tar.bz2" "$STAGE/pack"
        check_digest 512 "gVisor $GV_VERSION" "$STAGE/pack" "$GV_SHA512_bz2"
        bzip2 -dc < "$STAGE/pack" | tar -xf - -C "$STAGE/runtime"
        [ -d "$STAGE/runtime/gvisor-bin" ] || die "the gVisor archive has no gvisor-bin directory"
      fi
      # Copied beside its place and renamed: a run that stops leaves no half of it.
      rm -rf "${dir:?}.new"
      mkdir -p "$LIBDIR"
      cp -R "$STAGE/runtime" "$dir.new"
      chmod -R u+rwX,go+rX,go-w "$dir.new"
      [ "$(id -u)" -ne 0 ] || chown -R 0:0 "$dir.new"
      mv "$dir.new" "$dir"
      rm -rf "${STAGE:?}/runtime" "${STAGE:?}/pack"
      log "installed $dir"
    fi
    mkdir -p "$BINDIR"
    for b in $links; do
      rm -f "${BINDIR:?}/.${b:?}.new"
      ln -s "$dir/$b" "$BINDIR/.$b.new"
      mv -f "$BINDIR/.$b.new" "$BINDIR/$b"
    done
  }

  install_kernel() {
    { [ "$RUNTIME" = firecracker ] && [ ! -e "$DATADIR/vmlinux" ]; } || return 0
    download "the guest kernel $KERNEL_VERSION" "$KERNEL_URL/$MACHINE/vmlinux-$KERNEL_VERSION" "$STAGE/vmlinux"
    check_digest 256 "the guest kernel $KERNEL_VERSION" "$STAGE/vmlinux" "$KERNEL_SHA256"
    chmod 0644 "$STAGE/vmlinux"
    mv -f "$STAGE/vmlinux" "$DATADIR/vmlinux"
  }

  install_templates() {
    for t in $TEMPLATES; do
      f="$t-rootfs-$ARCH.tar.gz"
      take_file "$f"
      "$BINDIR/sp" template pull "$t" --data-dir "$DATADIR" --runtime "$RUNTIME" --from "$BUNDLE/$f" --sha256 "$(sum_of "$f")" ||
        die "template $t was not installed (above)"
      [ "$REMOTE" -eq 0 ] || rm -f "${BUNDLE:?}/${f:?}"
    done
  }

  # run_installer <what failed> [--join URL]
  run_installer() {
    what=$1
    shift
    SAFEPIT_DOWNLOAD_URL="file://$BUNDLE" sh "$BUNDLE/install.sh" "$@" > "$STAGE/install.log" 2>&1 && return 0
    cat "$STAGE/install.log" >&2
    err "$what"
    return 1
  }

  # The answer to an earlier token may have been no: until the node has joined,
  # each run writes its configuration again.
  write_env() {
    [ -d "$ETCDIR" ] || { mkdir -p "$(dirname "$ETCDIR")" && mkdir -m 0700 "$ETCDIR"; }
    (
      umask 077
      {
        cat <<EOT
# Safepit node, written by node-install.sh (mode 0600: it has the join token).
# Edit, then: systemctl reload safepit-node
SAFEPIT_GATEWAY_URL=$JOIN_URL
SAFEPIT_DATA_DIR=$WHERE
SAFEPIT_RUNTIME=$RUNTIME
SAFEPIT_NODE_ID=$NODE_ID
SAFEPIT_SNAPSHOTS=$SNAPSHOTS
# More "sp join" flags, split on spaces (docs/CONFIGURATION.md). With --entry-check
# the node takes sandboxes only while the last sp node check here passed.
SAFEPIT_EXTRA_ARGS=--entry-check=$LEVEL${NODE_ARGS:+ $NODE_ARGS}
EOT
        printf 'SAFEPIT_JOIN_TOKEN=%s\n' "$TOKEN"
        if [ -n "$AWS_ID" ]; then
          echo "# The keys of the store in SAFEPIT_SNAPSHOTS."
          printf 'AWS_ACCESS_KEY_ID=%s\n' "$AWS_ID"
          printf 'AWS_SECRET_ACCESS_KEY=%s\n' "$AWS_KEY"
        fi
      } > "$ENVFILE.tmp"
    )
    mv -f "$ENVFILE.tmp" "$ENVFILE"
    log "wrote ${ENVFILE#"$ROOT"} (0600)"
  }

  install_node() {
    [ -n "$FROM$RELEASE_WANT$RELEASE" ] ||
      die "this script is not from a release: name one with --release v1.2.3, or a release directory with --from"
    choose_level
    choose_runtime
    check_tools
    step "Preparing the disk"
    ensure_volume
    if [ ! -d "$DATADIR" ]; then
      mkdir -p "$(dirname "$DATADIR")"
      mkdir -m 0700 "$DATADIR"
    fi
    chmod 0700 "$DATADIR"
    want=5
    [ "$TEMPLATES" = base ] || want=12
    free=$(free_gib) || free=""
    case "$free" in
      ""|*[!0-9]*) warn "cannot read the free disk space at $WHERE" ;;
      *) [ "$free" -ge "$want" ] || die "$free GiB free at $WHERE; this needs $want GiB" ;;
    esac
    STAGE="$DATADIR/.node-install"
    rm -rf "${STAGE:?}" # of a run that was killed
    mkdir -m 0700 "$STAGE"

    step "Installing"
    stage_bundle
    # One that never joined tries again and again with its old token.
    systemctl stop "$UNIT" 2>/dev/null || true
    install_runtime
    install_kernel
    run_installer "install.sh could not install the binary (above)" || exit 1
    log "installed $("$BINDIR/sp" version)"
    install_templates
    write_env
    mkdir -p "$LIBDIR"
    cp "$BUNDLE/install.sh" "$LIBDIR/install.sh" # for --uninstall

    step "Joining $JOIN_URL"
    if ! run_installer "the node did not join. If the token expired or was used, get a new one and run this again" --join "$JOIN_URL"; then
      # Else it would go on trying, at every boot too.
      systemctl disable --now "$UNIT" >/dev/null 2>&1 || true
      exit 1
    fi
    log "joined, as a service: $UNIT starts with the machine"
  }

  # Joined before: nothing of it is installed again.
  resume_node() {
    have=$(env_value SAFEPIT_GATEWAY_URL)
    [ "${have%/}" = "$JOIN_URL" ] ||
      die "this machine is a node of $have already. To move it to another gateway: sh node-install.sh --uninstall, remove $WHERE and /etc/safepit/node.env, and run this again"
    case " $(env_value SAFEPIT_EXTRA_ARGS) " in
      *" --entry-check=full "*) kept=full ;;
      *" --entry-check=short "*) kept=short ;;
      *) kept="" ;;
    esac
    [ -z "$LEVEL" ] || [ "$LEVEL" = "$kept" ] ||
      die "this node was installed with --check ${kept:-off}, in SAFEPIT_EXTRA_ARGS of /etc/safepit/node.env. Change it there, then: systemctl reload safepit-node"
    LEVEL=$kept
    log "this machine is a node of $JOIN_URL already. Its configuration stays; to upgrade it: sudo sp server upgrade"
    systemctl enable --now "$UNIT" || die "$UNIT does not start. See: journalctl -u $UNIT -n 50"
  }

  test_node() {
    if [ -z "$LEVEL" ]; then
      log "it needs no entry test (no --entry-check in /etc/safepit/node.env)"
      return 0
    fi
    step "Testing this machine. Until it passes, no sandbox comes here"
    # shellcheck disable=SC2086 # one flag per word
    if "$BINDIR/sp" node check --env-file "$ENVFILE" $CHECK_ARGS; then
      step "This machine is a node of $JOIN_URL"
      log "status    systemctl status safepit-node"
      log "logs      journalctl -u safepit-node"
      log "upgrade   sudo sp server upgrade"
      return 0
    fi
    err "the node has joined, and it takes sandboxes only while the last entry test here passed. See above, then: sudo sp node check"
    exit 1
  }

  uninstall() {
    [ ! -f "$UNITDIR/safepit-server.service" ] ||
      die "this machine has a Safepit server too, which uses the same binary. To stop only the node: systemctl disable --now $UNIT"
    [ -f "$LIBDIR/install.sh" ] || die "no node installed by this script is here ($LIBDIR/install.sh is missing)"
    sh "$LIBDIR/install.sh" --uninstall
    if [ -f "$UNITDIR/$MOUNT_UNIT" ]; then
      drop_volume_units
      if grep -q " $WHERE " "$ROOT/proc/mounts" 2>/dev/null; then
        warn "$WHERE is in use and stays mounted until the next boot, or until: umount $WHERE"
      else
        log "unmounted the data volume"
      fi
      log "kept the data volume $IMAGE_PATH: a new install mounts it again. To delete the data, remove that file"
    fi
    log "the gateway still lists the node, as offline: sp node revoke <id> there, or in the app"
  }

  # --- run -------------------------------------------------------------

  parse_args "$@"
  check_platform

  if [ "$(id -u)" -ne 0 ]; then
    # "sh -s" from a pipe leaves the name of the shell, which can be a file too.
    case "${0##*/}" in
      *.sh) [ -f "$0" ] || die "cannot find this script at $0 to run it as root" ;;
      *) die "this needs root, and sudo needs the script as a file: download it with curl -fsSLO, then run sh node-install.sh" ;;
    esac
    command -v sudo >/dev/null 2>&1 || die "this needs root, and sudo is not installed; run it as root"
    log "continuing as root with sudo"
    # Through a pipe: sudo drops the environment, and arguments are visible to all.
    rc=0
    printf '%s\n' "$TOKEN" "$AWS_ID" "$AWS_KEY" | sudo sh "$0" "$@" --secrets-from-stdin || rc=$?
    exit "$rc"
  fi
  read_secrets

  if [ "$UNINSTALL" -eq 1 ]; then
    uninstall
    exit 0
  fi
  [ ! -f "$UNITDIR/safepit-server.service" ] ||
    die "this machine already has a Safepit server (safepit-server.service), which runs sandboxes itself"

  step "Checking this machine"
  if command -v flock >/dev/null 2>&1; then
    mkdir -p "$ROOT/run"
    exec 9> "$ROOT/run/safepit-node-install.lock"
    flock -n 9 || die "another run of this script is still going"
  fi
  # On the volume, which may not be mounted when an earlier run was stopped.
  [ ! -f "$UNITDIR/$MOUNT_UNIT" ] || mount_volume || die "the data volume $IMAGE_PATH does not mount. See: journalctl -u '$MOUNT_UNIT' -n 50"
  if [ -s "$DATADIR/node-token" ] && [ -f "$ENVFILE" ]; then
    resume_node
  else
    read_token
    install_node
  fi
  test_node
}

if true; then main "$@"; fi
