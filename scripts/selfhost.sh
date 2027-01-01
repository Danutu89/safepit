#!/bin/sh
# Safepit for personal use: from an empty Linux server to a working sandbox.
#
# It installs what scripts/install.sh leaves to the operator (the runtime, the
# guest kernel, the templates), runs install.sh for the binary and the service,
# keeps the server on loopback, and ends with a real sandbox. See usage below
# and "A server for yourself" in docs/INSTALL.md.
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

  # Firecracker with a few patches of ours: PATCHES_SAFEPIT.md there says which.
  FC_VERSION=v1.19.0-safepit1
  FC_URL=https://github.com/Danutu89/firecracker/releases/download
  # The guest kernel of Firecracker's own CI.
  KERNEL_VERSION=6.1.155
  KERNEL_URL=https://s3.amazonaws.com/spec.ccfc.min/firecracker-ci/v1.15
  GV_VERSION=20261221
  GV_URL=https://storage.googleapis.com/gvisor/releases/release

  # Checksums taken from the archives on 2026-12-23. An update changes the
  # version and its checksums for both architectures.
  set_pins() {
    case "$MACHINE" in
      x86_64)
        FC_SHA256=55aed5da07fdbaf9a27826f22e71e0dfda4757e4a246c1cd7689a4544b8ac200
        KERNEL_SHA256=e20e46d0c36c55c0d1014eb20576171b3f3d922260d9f792017aeff53af3d4f2
        GV_SHA512_zstd=d0c91b4fc45192c864f18097fbe455f475c7841c361fa1509686769693525e5eb4f3d30e1ddebc2fa3bd49aca3b9ef954c2459c108c12a290df95ba237db116f
        GV_SHA512_bz2=65c0f20ad32e048f78b9cd93f9802a2fb6d6ba22cc1e2cd9036efd5b091c2605775bcb8d666ec7157335969bd829e7e4b8509f51ab0cb53ef2265becf8f92f2c
        ;;
      aarch64)
        FC_SHA256=a566f86bb562d6cb2fe4dc1e3dbdc9fd6b624e38c856aa0f16c420f4ef53820b
        KERNEL_SHA256=e3544b10603acbf3db492cb52e000d22ba202cb4b63b9add027565683e11c591
        GV_SHA512_zstd=1712f1847819f1d8c921110570d8b444f6e1e87f50637d16156eb925220f31929b14e5fd7664878c493e9a8d351e65b7d3708052d343d14ab1c05f5c5d987fea
        GV_SHA512_bz2=f8c2cb8dfd305162577ea301d88d0b3d8f393eb19ea9e6f849b4bf6a43fd9c101e2ea6e47f5cbb857c9f6550c905fe5c11d815cd14ce7ce88a59327e2e8ea9a6
        ;;
    esac
  }

  # --- the releases of Safepit -----------------------------------------

  REPO=https://github.com/Danutu89/safepit
  RELEASES_API=https://api.github.com/repos/Danutu89/safepit/releases
  # "make release" writes its tag here: the script of a release installs that
  # release. Empty: the latest one.
  RELEASE=""

  # --- state -----------------------------------------------------------

  ROOT="${SAFEPIT_INSTALL_ROOT:-}"
  case "$ROOT" in
    ""|"/") ROOT="" ;;
    *) ROOT="${ROOT%/}" ;;
  esac
  BINDIR="$ROOT/usr/local/bin"
  # A directory for each version of a runtime, and links to the current one in
  # $BINDIR: a server that runs keeps the files of its own version.
  LIBDIR="$ROOT/usr/local/lib/safepit"
  UNITDIR="$ROOT/etc/systemd/system"
  ETCDIR="$ROOT/etc/safepit"
  ENVFILE="$ETCDIR/server.env"
  KEYFILE="$ETCDIR/api-key"
  UNIT=safepit-server.service

  FROM=""
  BUILD=0
  RELEASE_WANT=""
  RUNTIME_WANT=""
  AGENT=0
  TAILSCALE=0
  TS_INSTALL=0
  TS_KEYFILE=""
  PREVIEW_DOMAIN=""
  EGRESS_WANT=""
  EGRESS_SET=0
  PORT_WANT=""
  RESTART=0
  YES=0
  UNINSTALL=0

  TAG=""
  TTY=0

  # The free space that the coding-agent template needs to be installed.
  AGENT_GIB=12
  # The data volume of a disk without reflink: the smallest worth making, and the
  # least that stays free for the system beside it (a quarter, if more).
  VOLUME_MIN_GIB=10
  VOLUME_KEEP_GIB=5

  STAGE=""
  STOPPED=0
  IDLE=0
  HANDOVER=0
  PROOF_ID=""

  log() { printf '%s\n' "$*"; }
  step() { printf '\n==> %s\n' "$*"; }
  warn() { printf 'warning: %s\n' "$*" >&2; }
  err() { printf 'error: %s\n' "$*" >&2; }
  die() { err "$*"; exit 1; }

  cleanup() {
    rc=$?
    trap '' HUP INT PIPE TERM
    if [ -n "$PROOF_ID" ]; then
      sp_cli rm "$PROOF_ID" >/dev/null 2>&1 || true
    fi
    if [ -n "$STAGE" ]; then
      rm -rf "$STAGE"
    fi
    # Stopped by this run and not started again: what was there keeps running.
    if [ "$STOPPED" -eq 1 ]; then
      err "interrupted while $UNIT was stopped; starting it again"
      systemctl start "$UNIT" || err "it did not start: journalctl -u $UNIT -n 50"
    fi
    exit "$rc"
  }
  trap cleanup EXIT
  trap 'exit 129' HUP
  trap 'exit 130' INT
  trap 'exit 141' PIPE
  trap 'exit 143' TERM

  usage() {
    cat <<'EOF'
Safepit on your own Linux server, for personal use.

Usage:
  sh selfhost.sh [options]     install, or upgrade what is installed
  curl … | sudo sh -s -- [options]     the same, without keeping the file
  sh selfhost.sh --uninstall   remove the service and the binary; data stays

Downloads a release of Safepit from GitHub and checks it against its checksums.
Installs Firecracker (with /dev/kvm) or gVisor (without), the base template and
the Safepit service, then starts a sandbox to prove that it works. The server
listens on 127.0.0.1 only: you reach it through SSH or Tailscale.

No option is needed. On a terminal it asks about the coding agents, about Tailscale
if this server is in a tailnet, and before a restart that would end sandboxes.
Without a terminal it does only what the options say.

Options:
  -y, --yes               take the suggested answer to each question: the coding
                          agents and Tailscale yes, ending sandboxes no
  --release TAG           install this release, like v1.2.3, or "latest". Default:
                          the release this script came with, else the latest
  --from DIR|URL          artifacts made by "make selfhost" instead of a release: a
                          directory or an https URL. Default when this script is
                          in such a directory
  --build                 build the artifacts in this checkout (Go, Docker)
  --runtime NAME          auto (default), firecracker or gvisor
  --coding-agent          also install the coding-agent template (about 3 GB).
                          Claude Code and Antigravity CLI are not in a release:
                          they are downloaded from Anthropic and Google, and
                          their terms apply
  --egress WHAT           hosts a sandbox reaches when its create names none:
                            none    nothing (default)
                            coding  npm, PyPI and GitHub
                            a,b,*.c these hosts
                            '*'     the whole internet
                          Private and tailnet addresses stay refused in each case
  --port N                port on 127.0.0.1 (default 8080)
  --restart               allow the restart that an upgrade needs, though it ends
                          the sandboxes that run. Without any, it is not needed

Tailscale:
  --tailscale             reach the server from your tailnet (tailscale serve,
                          never Funnel)
  --install-tailscale     install Tailscale with its official script if missing
  --tailscale-auth-key-file FILE
                          log in with the auth key in FILE, not in the browser
  --preview-domain DOMAIN previews on *.safepit.DOMAIN, a wildcard DNS record you
                          point to the Tailscale IP of this server. Default:
                          names under this machine's own ts.net name if your
                          tailnet resolves them, otherwise a private domain
                          that this server answers for, inside the tailnet

  -h, --help              this help

To upgrade, run the script of the new release, or this one with --release latest:
/etc/safepit/*.env, the API key and the data are kept.
EOF
  }

  # --- arguments -------------------------------------------------------

  # valid_tag <tag>: it becomes a part of a URL.
  valid_tag() {
    case "$1" in
      v[0-9]*) [ -z "$(printf '%s' "$1" | LC_ALL=C tr -d 'A-Za-z0-9.-')" ] ;;
      *) return 1 ;;
    esac
  }

  parse_args() {
    while [ "$#" -gt 0 ]; do
      case "$1" in
        --from|--release|--runtime|--egress|--port|--tailscale-auth-key-file|--preview-domain)
          [ "$#" -ge 2 ] || die "$1 needs a value (see --help)"
          case "$1" in
            # Of --from, --release and --build, the last one counts.
            --from) FROM=$2; BUILD=0; RELEASE_WANT=""; [ -n "$2" ] || die "--from needs a directory or an https URL" ;;
            --release)
              RELEASE_WANT=$2; BUILD=0; FROM=""
              [ "$2" = latest ] || valid_tag "$2" || die "--release needs a tag like v1.2.3, or latest"
              ;;
            --runtime) RUNTIME_WANT=$2 ;;
            --egress) EGRESS_WANT=$2; EGRESS_SET=1 ;;
            --port) PORT_WANT=$2; [ -n "$2" ] || die "--port needs a number" ;;
            --tailscale-auth-key-file) TS_KEYFILE=$2; [ -n "$2" ] || die "$1 needs a file" ;;
            --preview-domain) PREVIEW_DOMAIN=$2; [ -n "$2" ] || die "--preview-domain needs a domain" ;;
          esac
          shift
          ;;
        --build) BUILD=1; FROM=""; RELEASE_WANT="" ;;
        --coding-agent) AGENT=1 ;;
        --tailscale) TAILSCALE=1 ;;
        --install-tailscale) TS_INSTALL=1 ;;
        --restart) RESTART=1 ;;
        -y|--yes) YES=1 ;;
        --uninstall) UNINSTALL=1 ;;
        -h|--help) usage; exit 0 ;;
        # Not the value: it may be a key given the wrong way.
        -*=*) die "unknown argument: ${1%%=*} (values follow after a space; see --help)" ;;
        -*) die "unknown argument: $1 (see --help)" ;;
        *) die "unexpected argument after the options (see --help)" ;;
      esac
      shift
    done

    case "$RUNTIME_WANT" in
      ""|auto|firecracker|gvisor) ;;
      local) die "--runtime local has no isolation and is for development machines only; use firecracker or gvisor" ;;
      *) die "--runtime must be auto, firecracker or gvisor" ;;
    esac
    [ "$RUNTIME_WANT" != auto ] || RUNTIME_WANT=""

    case "$PORT_WANT" in
      *[!0-9]*|0*|??????*) die "--port must be a number from 1 to 65535" ;;
    esac
    [ "${PORT_WANT:-1}" -le 65535 ] || die "--port must be a number from 1 to 65535"

    if [ "$EGRESS_SET" -eq 1 ]; then
      case "$EGRESS_WANT" in
        none) EGRESS_WANT="" ;;
        # The hosts of the "coding" preset (internal/egress/presets.go).
        coding) EGRESS_WANT=registry.npmjs.org,pypi.org,files.pythonhosted.org,github.com,api.github.com,codeload.github.com ;;
        "") die "--egress needs none, coding, a list of hosts or '*'" ;;
        '*') ;;
        *)
          # As tr, for the reason given in install.sh. The value goes to an
          # environment file read by systemd.
          [ -z "$(printf '%s' "$EGRESS_WANT" | LC_ALL=C tr -d 'A-Za-z0-9.,*-')" ] ||
            die "--egress takes host names separated by commas, without spaces, ports or URLs"
          ;;
      esac
    fi

    if [ -n "$PREVIEW_DOMAIN" ]; then
      case "$PREVIEW_DOMAIN" in
        .*|*.|*..*|-*|*-) die "--preview-domain must be a domain, like example.com" ;;
        *.*) ;;
        *) die "--preview-domain must be a domain, like example.com" ;;
      esac
      [ -z "$(printf '%s' "$PREVIEW_DOMAIN" | LC_ALL=C tr -d 'a-z0-9.-')" ] ||
        die "--preview-domain must be a domain in lower case, without a scheme, port or *"
    fi
    if [ "$TAILSCALE" -eq 0 ]; then
      [ -z "$PREVIEW_DOMAIN" ] || die "--preview-domain needs --tailscale"
      [ "$TS_INSTALL" -eq 0 ] || die "--install-tailscale needs --tailscale"
      [ -z "$TS_KEYFILE" ] || die "--tailscale-auth-key-file needs --tailscale"
    fi
  }

  # --- questions -------------------------------------------------------

  # The script itself may be on stdin, so the answers come from the terminal.
  # Without one that also shows the questions, nothing is asked.
  open_terminal() {
    [ -n "$ROOT" ] || [ -t 1 ] || return 0
    # A redirection that fails ends a shell: try it in another one first.
    if (exec 8< "$ROOT/dev/tty") 2>/dev/null; then
      exec 8< "$ROOT/dev/tty"
      TTY=1
    fi
  }

  # can_ask: whether ask has an answer other than no.
  can_ask() { [ "$TTY" -eq 1 ] || [ "$YES" -eq 1 ]; }

  # ask <y|n> <question>: whether the answer is yes. Enter, or --yes, takes the
  # one suggested; the end of the input is a no.
  ask() {
    if [ "$YES" -eq 1 ]; then
      [ "$1" = y ]
      return
    fi
    [ "$TTY" -eq 1 ] || return 1
    hint='[y/N]'
    [ "$1" = n ] || hint='[Y/n]'
    while :; do
      printf '\n%s %s ' "$2" "$hint"
      IFS= read -r answer <&8 || { log ""; return 1; }
      case "${answer:-$1}" in
        [yY]|[yY][eE][sS]) return 0 ;;
        [nN]|[nN][oO]) return 1 ;;
      esac
    done
  }

  # --- helpers ---------------------------------------------------------

  # digest <256|512> <file>
  digest() {
    if command -v "sha$1sum" >/dev/null 2>&1; then
      "sha$1sum" "$2" | awk '{print $1}'
    else
      shasum -a "$1" "$2" | awk '{print $1}'
    fi
  }

  # download <what> <url> <out>. https to the end, also after a redirect.
  download() {
    log "downloading $1"
    # curl 8.14.1 exits with 0 after a 404 when it was told to retry; there is no
    # file then.
    { curl -fsSL --proto '=https' --proto-redir '=https' --retry 3 --connect-timeout 20 -o "$3" "$2" && [ -f "$3" ]; } ||
      die "failed to download $1; nothing on this machine was changed by it. Run the script again to retry"
  }

  # github <url> <out> sets CODE to the HTTP status.
  github() {
    CODE=$(curl -sSL --proto '=https' --proto-redir '=https' --retry 3 --connect-timeout 20 \
      -w '%{http_code}' -o "$2" "$1") ||
      die "failed to download from GitHub; run the script again to retry"
  }

  # check_code <what>: anything but 200, after the caller looked at 404.
  check_code() {
    case "$CODE" in
      200) ;;
      403|429) die "GitHub answered with HTTP $CODE for $1: it takes 60 questions an hour from one IP address. Run the script again later, or name a release with --release" ;;
      *) die "GitHub answered with HTTP $CODE for $1; run the script again later" ;;
    esac
  }

  # first_tag <file>: the first tag_name in an answer of the API. The quotes
  # inside a text are escaped, so release notes cannot pass for one.
  first_tag() {
    tr '{,' '\n\n' < "$1" | awk -F'"' '$1 ~ /^[ \t]*$/ && $2 == "tag_name" { print $4; exit }'
  }

  # find_release sets TAG. The API is only asked when no release is named.
  find_release() {
    TAG=${RELEASE_WANT:-$RELEASE}
    [ "$TAG" != latest ] || TAG=""
    if [ -z "$TAG" ]; then
      github "$RELEASES_API/latest" "$STAGE/release.json"
      if [ "$CODE" = 404 ]; then
        # Only prereleases so far. The list has the newest first, without drafts.
        github "$RELEASES_API" "$STAGE/release.json"
        [ "$CODE" != 404 ] || die "$REPO was not found"
        check_code "the list of releases"
        TAG=$(first_tag "$STAGE/release.json")
        [ -n "$TAG" ] || die "$REPO has no release yet; build the artifacts with --build or make selfhost (docs/INSTALL.md)"
        log "there is no final release yet; taking the newest prerelease"
      else
        check_code "the latest release"
        TAG=$(first_tag "$STAGE/release.json")
      fi
      valid_tag "$TAG" || die "cannot read the release from the answer of GitHub"
    fi
    log "Safepit $TAG, from $REPO"
  }

  # fetch <name>: a file of the artifacts, into $BUNDLE. Not checked yet.
  fetch() {
    if [ -n "$FROM" ]; then
      download "$1" "${FROM%/}/$1" "$BUNDLE/$1"
      return 0
    fi
    log "downloading $1"
    github "$REPO/releases/download/$TAG/$1" "$BUNDLE/$1"
    if [ "$CODE" = 404 ]; then
      [ "$1" != SHA256SUMS ] || die "GitHub has no release $TAG of Safepit"
      die "release $TAG has no $1; choose another with --release, or use --build in a checkout"
    fi
    check_code "$1 of release $TAG"
  }

  # fetch_signature: SHA256SUMS.sig, if the release has one. sp server upgrade
  # checks it with the keys of its build.
  fetch_signature() {
    if [ -n "$FROM" ]; then
      curl -fsSL --proto '=https' --proto-redir '=https' --retry 3 --connect-timeout 20 \
        -o "$BUNDLE/SHA256SUMS.sig" "${FROM%/}/SHA256SUMS.sig" 2>/dev/null || rm -f "$BUNDLE/SHA256SUMS.sig"
      return 0
    fi
    github "$REPO/releases/download/$TAG/SHA256SUMS.sig" "$BUNDLE/SHA256SUMS.sig"
    [ "$CODE" = 200 ] || rm -f "$BUNDLE/SHA256SUMS.sig"
  }

  # Whether the artifacts are downloaded, not read from a directory.
  remote() {
    case "$FROM" in
      ""|https://*) return 0 ;;
      *) return 1 ;;
    esac
  }

  # check_digest <256|512> <what> <file> <expected>
  check_digest() {
    [ -n "$4" ] || die "no checksum is known for $2"
    got=$(digest "$1" "$3")
    [ "$got" = "$4" ] || die "checksum mismatch for $2: expected $4, got $got; it was not installed"
  }

  # find_bin <name>: where the service will find it. Not this shell's PATH:
  # systemd gives a service these directories.
  find_bin() {
    for d in /usr/local/sbin /usr/local/bin /usr/sbin /usr/bin; do
      if [ -x "$ROOT$d/$1" ] && [ ! -d "$ROOT$d/$1" ]; then
        printf '%s' "$ROOT$d/$1"
        return 0
      fi
    done
    return 1
  }

  # env_value <name>: the value systemd reads from server.env, or nothing.
  env_value() {
    sed -n "s/^$1=//p" "$ENVFILE" 2>/dev/null | tail -n 1 |
      sed -e 's/^"\(.*\)"$/\1/' -e "s/^'\(.*\)'\$/\1/"
  }

  # stamp <name>: what this script installed under that name, or nothing.
  stamp() { cat "$STATE/$1" 2>/dev/null || true; }
  set_stamp() {
    printf '%s\n' "$2" > "$STATE/$1.tmp"
    mv -f "$STATE/$1.tmp" "$STATE/$1"
  }

  # sum_of <name>: its checksum in the SHA256SUMS of the artifacts.
  sum_of() {
    awk -v n="$1" '{ f=$2; sub(/^\*/, "", f); if (f == n) { print $1; exit } }' "$BUNDLE/SHA256SUMS"
  }

  add_change() {
    CHANGES="$CHANGES
  - $1"
  }

  is_active() { systemctl is-active --quiet "$UNIT" 2>/dev/null; }

  sp_cli() {
    # The key goes in the environment: arguments are visible to every user.
    SAFEPIT_URL="http://127.0.0.1:$PORT" SAFEPIT_API_KEY=$(cat "$KEYFILE") "$BINDIR/sp" "$@"
  }

  # --- checks that need no root ----------------------------------------

  # Without the -e test, opening with <> would create a missing /dev/kvm.
  kvm_usable() { [ -e "$ROOT/dev/kvm" ] && (: <> "$ROOT/dev/kvm") 2>/dev/null; }

  need_tool() { # <command> <Debian package>
    command -v "$1" >/dev/null 2>&1 && return 0
    MISSING="$MISSING $1"
    case " $PACKAGES " in
      *" $2 "*) ;;
      *) PACKAGES="$PACKAGES $2" ;;
    esac
  }

  # check_tools <runtime>: what is missing is installed on Debian and Ubuntu, and
  # named in one message elsewhere.
  check_tools() {
    find_missing "$1"
    [ -n "$MISSING" ] || return 0
    if command -v apt-get >/dev/null 2>&1; then
      # Not yet as root: that comes after sudo.
      [ "$(id -u)" -eq 0 ] || return 0
      log "installing with apt-get:$PACKAGES"
      # stdin may be this script.
      # shellcheck disable=SC2086 # one package per word
      { DEBIAN_FRONTEND=noninteractive apt-get update -qq &&
        DEBIAN_FRONTEND=noninteractive apt-get install -y -qq $PACKAGES; } < /dev/null >&2 ||
        die "apt-get could not install:$PACKAGES (see above)"
      hash -r
      find_missing "$1"
    fi
    [ -z "$MISSING" ] ||
      die "missing on this machine:$MISSING. On Debian or Ubuntu: apt-get update && apt-get install -y$PACKAGES"
  }

  find_missing() {
    MISSING=""
    PACKAGES=""
    need_tool curl curl
    need_tool tar tar
    need_tool gzip gzip
    need_tool awk mawk
    command -v shasum >/dev/null 2>&1 || need_tool sha512sum coreutils
    [ "$AGENT" -eq 0 ] || need_tool unshare util-linux
    if [ "$1" = firecracker ]; then
      need_tool mkfs.ext4 e2fsprogs
      need_tool truncate coreutils
    elif ! find_bin runsc >/dev/null; then
      command -v bzip2 >/dev/null 2>&1 || need_tool zstd zstd
    fi
  }

  check_platform() {
    os=$(uname -s 2>/dev/null || printf unknown)
    [ "$os" = Linux ] ||
      die "this is $os; the script runs on the Linux server and downloads what it needs there. To install your own build, make it here with: make selfhost ARCH=amd64 (or arm64), and copy it there (docs/INSTALL.md)"
    MACHINE=$(uname -m 2>/dev/null || printf unknown)
    case "$MACHINE" in
      x86_64|amd64) MACHINE=x86_64; ARCH=amd64 ;;
      aarch64|arm64) MACHINE=aarch64; ARCH=arm64 ;;
      *) die "unsupported architecture '$MACHINE' (want x86_64 or aarch64)" ;;
    esac
    set_pins
    [ "$UNINSTALL" -eq 0 ] || return 0

    { [ -d "$ROOT/run/systemd/system" ] && command -v systemctl >/dev/null 2>&1; } ||
      die "systemd does not run here; the Safepit service needs it"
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
        *) die "the cgroup v2 controller '$c' is not available (/sys/fs/cgroup/cgroup.controllers); on a Raspberry Pi, memory needs cgroup_enable=memory on the kernel command line" ;;
      esac
    done
    mem=$(awk '/^MemTotal:/ {print int($2 / 1024)}' "$ROOT/proc/meminfo" 2>/dev/null) || mem=""
    if [ -z "$mem" ]; then
      warn "cannot read the memory size"
    elif [ "$mem" -lt 900 ]; then
      die "this machine has $mem MiB of memory; the smallest that works is 1 GiB, and 2 GiB or more is comfortable"
    elif [ "$mem" -lt 1900 ]; then
      warn "this machine has $mem MiB of memory: enough for one or two small sandboxes"
    fi
    if [ "$RUNTIME_WANT" = firecracker ] && [ ! -e "$ROOT/dev/kvm" ]; then
      die "--runtime firecracker needs /dev/kvm, which this machine does not have. Turn on virtualization (or nested virtualization, on a VPS), or use --runtime gvisor"
    fi
    guess=$RUNTIME_WANT
    if [ -z "$guess" ]; then
      guess=gvisor
      # Only root opens /dev/kvm for sure; it decides after sudo.
      if kvm_usable || { [ "$(id -u)" -ne 0 ] && [ -c "$ROOT/dev/kvm" ]; }; then
        guess=firecracker
      fi
    fi
    check_tools "$guess"
  }

  # find_source sets FROM to a directory or a URL, building one for --build. It
  # stays empty for a release.
  find_source() {
    if [ "$BUILD" -eq 1 ]; then
      { [ -n "$HERE" ] && [ -f "$HERE/../go.mod" ] && [ -f "$HERE/../Makefile" ]; } ||
        die "--build works only for the scripts/selfhost.sh of a checkout"
      repo=$(cd "$HERE/.." && pwd)
      for t in make go docker; do
        command -v "$t" >/dev/null 2>&1 ||
          die "building from this checkout needs $t. Without it, run on another machine: make selfhost ARCH=$ARCH, copy bin/safepit-selfhost-$ARCH here and run the selfhost.sh in it"
      done
      templates=base
      [ "$AGENT" -eq 0 ] || templates="base coding-agent"
      step "Building the artifacts from $repo (several minutes the first time)"
      make -C "$repo" selfhost ARCH="$ARCH" TEMPLATES="$templates" ||
        die "the build failed; nothing on this machine was changed. Docker must run and accept this user"
      FROM="$repo/bin/safepit-selfhost-$ARCH"
    elif [ -z "$FROM$RELEASE_WANT" ] && [ -n "$HERE" ] && [ -f "$HERE/SHA256SUMS" ]; then
      FROM=$HERE
    fi
    case "$FROM" in
      "") ;;
      https://?*)
        case "$FROM" in
          *[?#@]*) die "--from takes the plain URL of a directory, without a user name, password, query or fragment" ;;
        esac
        ;;
      *://*) die "--from must be a directory or start with https://" ;;
      *)
        [ -d "$FROM" ] || die "--from: no such directory, and not an https:// URL"
        FROM=$(cd "$FROM" && pwd)
        [ -f "$FROM/SHA256SUMS" ] || die "$FROM has no SHA256SUMS; it must be a directory made by 'make selfhost'"
        ;;
    esac
  }

  # --- Tailscale -------------------------------------------------------

  # ts_field <name>: a string of "tailscale status", which prints JSON with one
  # field per line; without peers the first match is this machine's.
  ts_field() {
    printf '%s\n' "$TS_STATUS" | sed -n "s/^[[:space:]]*\"$1\": *\"\([^\"]*\)\".*/\1/p" | head -n 1
  }

  ts_login() {
    if ! command -v tailscale >/dev/null 2>&1; then
      [ "$TS_INSTALL" -eq 1 ] ||
        die "Tailscale is not installed. Install it with: curl -fsSL https://tailscale.com/install.sh | sh
or run this script again with --install-tailscale, which does the same"
      step "Installing Tailscale"
      log "with https://tailscale.com/install.sh, which adds the signed package repository of Tailscale"
      # The one download without a checksum: Tailscale publishes none for it.
      download "the Tailscale installer" https://tailscale.com/install.sh "$STAGE/tailscale-install.sh"
      sh "$STAGE/tailscale-install.sh" || die "the Tailscale installer failed (see above)"
      command -v tailscale >/dev/null 2>&1 || die "tailscale is still not in PATH after its installer"
    fi
    TS_STATUS=$(tailscale status --json --peers=false 2>/dev/null) || TS_STATUS=""
    state=$(ts_field BackendState)
    [ -n "$state" ] || die "the Tailscale service does not answer. Start it with: systemctl enable --now tailscaled"
    if [ "$state" != Running ]; then
      step "Connecting this server to your tailnet"
      if [ -n "$TS_KEYFILE" ]; then
        # A path, never the key: tailscale reads the file itself.
        tailscale up --timeout=60s --auth-key="file:$TS_KEYFILE" ||
          die "tailscale did not connect with the key from the file; it may be expired or already used"
      else
        log "if a link appears below, open it in a browser and log in (waits 10 minutes)"
        tailscale up --timeout=10m || die "tailscale did not connect; run the script again to retry"
      fi
      TS_STATUS=$(tailscale status --json --peers=false 2>/dev/null) || TS_STATUS=""
      state=$(ts_field BackendState)
      [ "$state" = Running ] || die "tailscale is not connected (state: ${state:-unknown}); this device may wait for approval in the admin console"
    fi
    TS_IP=$(tailscale ip -4 2>/dev/null | head -n 1) || TS_IP=""
    case "$TS_IP" in
      ""|*[!0-9.]*) die "tailscale gives no IPv4 address for this server" ;;
    esac
    TS_NAME=$(ts_field DNSName)
    TS_NAME=${TS_NAME%.}
    case "$TS_NAME" in
      ""|*[!a-z0-9.-]*) TS_NAME=$TS_IP ;; # MagicDNS off
    esac
  }

  # ts_serve_state sets TS_SERVE to ours, free or taken for $PORT.
  ts_serve_state() {
    conf=$(tailscale serve status --json 2>/dev/null) || die "cannot read the 'tailscale serve' configuration"
    conf=$(printf '%s' "$conf" | tr -d ' \t\r\n')
    case "$conf" in
      *":$PORT\":true"*) die "Tailscale Funnel is on for port $PORT, which would put Safepit on the public internet. Turn it off first: tailscale funnel status" ;;
    esac
    case "$conf" in
      *'"AllowFunnel":{"'*'":true'*)
        case "$conf" in
          *"127.0.0.1:$PORT\""*|*"localhost:$PORT\""*)
            die "Tailscale Funnel is on and something is forwarded to port $PORT, which would put Safepit on the public internet. Check: tailscale funnel status" ;;
        esac
        ;;
    esac
    case "$conf" in
      *"\"$PORT\":{\"TCPForward\":\"127.0.0.1:$PORT\"}"*) TS_SERVE=ours ;;
      *"\"$PORT\":{"*|*":$PORT\":{"*) TS_SERVE=taken ;;
      *) TS_SERVE=free ;;
    esac
  }

  # Whether another program has the DNS port, on this address or on all of them.
  dns_port_taken() {
    command -v ss >/dev/null 2>&1 || return 1
    ss -Hlun 2>/dev/null | tr -s '[:blank:]' '\n' |
      grep -qxE "(0\.0\.0\.0|\*|\[::\]|$(printf '%s' "$TS_IP" | sed 's/\./\\./g'))(%[^:]*)?:53"
  }

  # choose_previews sets WANT_DOMAIN, and WANT_DNS to the server flag it needs.
  choose_previews() {
    WANT_DNS=""
    if [ -n "$PREVIEW_DOMAIN" ]; then
      WANT_DOMAIN=$PREVIEW_DOMAIN
      return 0
    fi
    # Tailscale gives this capability to a machine when every name under the
    # machine's own resolves to it.
    if [ "$TS_NAME" != "$TS_IP" ]; then
      case "$TS_STATUS" in
        *'"dns-subdomain-resolve"'*) WANT_DOMAIN=$TS_NAME; return 0 ;;
      esac
    fi
    case " $EXTRA " in
      *" --preview-dns="*)
        WANT_DOMAIN=$DOMAIN
        WANT_DNS="--preview-dns=$TS_IP:53"
        return 0
        ;;
    esac
    if dns_port_taken; then
      warn "another program on this server uses the DNS port (53), so previews have no names in the tailnet and go through the SSH tunnel. --preview-domain needs no port"
      WANT_DOMAIN=localhost
      return 0
    fi
    # "internal" is reserved for private use. With the machine's name in it, two
    # servers in one tailnet don't share a domain.
    WANT_DOMAIN=internal
    [ "$TS_NAME" = "$TS_IP" ] || WANT_DOMAIN="${TS_NAME%%.*}.internal"
    WANT_DNS="--preview-dns=$TS_IP:53"
  }

  # preview_resolves <domain>: a preview name gives this server's tailnet address.
  preview_resolves() {
    got=$(getent ahostsv4 "3000-test.safepit.$1" 2>/dev/null | awk 'NR == 1 {print $1}') || got=""
    [ "$got" = "$TS_IP" ]
  }

  # --- uninstall -------------------------------------------------------

  uninstall() {
    data=$(env_value SAFEPIT_DATA_DIR)
    DATADIR="$ROOT${data:-/var/lib/safepit}"
    STATE="$DATADIR/selfhost"
    VOLUME=0
    if volume_names && [ -f "$UNITDIR/$MOUNT_UNIT" ]; then
      VOLUME=1
      # The installer that a run kept is on it.
      systemctl start "$MOUNT_UNIT" || true
    fi
    installer="${FROM:-$HERE}/install.sh"
    # A script downloaded alone uses the installer that its last run kept.
    [ -f "$installer" ] || installer="$STATE/install.sh"
    [ -f "$installer" ] || die "install.sh is not beside this script, and no run of it kept one; run the selfhost.sh of the artifacts directory"
    PORT=$(env_value SAFEPIT_LISTEN)
    PORT=${PORT##*:}
    if [ -n "$PORT" ] && command -v tailscale >/dev/null 2>&1; then
      # Only the entry this script makes; anything else on the port stays.
      conf=$(tailscale serve status --json 2>/dev/null | tr -d ' \t\r\n') || conf=""
      case "$conf" in
        *"\"$PORT\":{\"TCPForward\":\"127.0.0.1:$PORT\"}"*)
          tailscale serve --tcp="$PORT" off || warn "could not turn off: tailscale serve --tcp=$PORT"
          log "removed the tailnet entry for port $PORT"
          ;;
      esac
    fi
    sh "$installer" --uninstall
    if [ "$VOLUME" -eq 1 ]; then
      systemctl disable --now "$MOUNT_UNIT" || warn "$WHERE could not be unmounted now; without its unit it is not mounted again at the next boot"
      drop_volume_units
      log "unmounted and kept the data volume $IMAGE_PATH: a new install mounts it again. rm -f $IMAGE_PATH deletes the data on it"
    fi
    log ""
    log "kept: the API key in $ETCDIR, the runtime, and Tailscale if it is installed"
    case " $(env_value SAFEPIT_EXTRA_ARGS) " in
      *" --preview-dns="*) log "if you added a nameserver for safepit.$(env_value SAFEPIT_DOMAIN) to your tailnet, remove it: https://login.tailscale.com/admin/dns" ;;
    esac
    ours=""
    [ -z "$(stamp runtime-firecracker)" ] || ours="$ours $BINDIR/firecracker $BINDIR/jailer"
    [ -z "$(stamp runtime-gvisor)" ] || ours="$ours $BINDIR/runsc"
    [ -z "$(stamp runtime-gvisor)" ] || [ ! -d "$BINDIR/gvisor-bin" ] || ours="$ours $BINDIR/gvisor-bin"
    for d in "$LIBDIR"/firecracker-v* "$LIBDIR"/gvisor-*; do
      [ ! -d "$d" ] || ours="$ours $d"
    done
    [ -z "$ours" ] ||
      log "to remove the runtime this script installed, if nothing else uses it:
  rm -rf$ours"
  }

  # --- what is installed, what changes ---------------------------------

  # offer_agent: the coding-agent template, unless it was chosen or refused.
  offer_agent() {
    [ "$AGENT" -eq 0 ] && can_ask || return 0
    [ -z "$(stamp "template-coding-agent-$RUNTIME")$(stamp no-coding-agent)" ] || return 0
    [ ! -e "$(template_path coding-agent)" ] || return 0
    [ -n "$(sum_of "coding-agent-rootfs-$ARCH.tar.gz")" ] || return 0
    free=$(free_gib)
    case "$free" in
      ""|*[!0-9]*) ;;
      *)
        if [ "$free" -lt "$AGENT_GIB" ]; then
          warn "$free GiB free on the disk: the coding agents need $AGENT_GIB, so they are left out. Run again with --coding-agent once there is room"
          return 0
        fi
        ;;
    esac
    if ask y "Install the coding agents (Claude Code, Codex, Gemini CLI, OpenCode, Antigravity) and SSH for sandboxes?
It takes about 3 GB. Claude Code and Antigravity are downloaded from Anthropic and Google; their terms apply."; then
      AGENT=1
      check_tools "$RUNTIME"
    else
      set_stamp no-coding-agent 1
    fi
  }

  # offer_tailscale: on a server that is in a tailnet already.
  offer_tailscale() {
    [ "$TAILSCALE" -eq 0 ] && can_ask || return 0
    [ -z "$(stamp no-tailscale)" ] || return 0
    command -v tailscale >/dev/null 2>&1 || return 0
    if [ "$KEEP_ENV" -eq 1 ]; then
      env_is_local || return 0
    fi
    TS_STATUS=$(tailscale status --json --peers=false 2>/dev/null) || return 0
    [ "$(ts_field BackendState)" = Running ] || return 0
    # A port that is taken, or Funnel, ends the subshell or is not free.
    case "$(ts_serve_state 2>/dev/null; printf %s "$TS_SERVE")" in
      ours|free) ;;
      *) return 0 ;;
    esac
    if ask y "This server is in your tailnet. Let your other Tailscale devices reach Safepit directly?
Nothing becomes public, and they still need the API key."; then
      TAILSCALE=1
      TS_ON=1
    else
      set_stamp no-tailscale 1
    fi
  }

  # Whether server.env still has the addresses of an install without Tailscale, as
  # this script wrote them: those it may change.
  env_is_local() {
    [ "$LISTEN" = "127.0.0.1:$PORT" ] && [ "$PUBLIC_URL" = "http://localhost:$PORT" ] &&
      [ "$DOMAIN" = localhost ] && [ -z "$EXTRA" ] && grep -q '^SAFEPIT_EXTRA_ARGS=' "$ENVFILE"
  }

  # count_running sets RUNNING to how many sandboxes a restart would end, or to
  # nothing when that cannot be told: a key sees only the sandboxes of its owner.
  count_running() {
    RUNNING=""
    [ -s "$KEYFILE" ] && [ -x "$BINDIR/sp" ] || return 0
    list=$("$BINDIR/sp" key ls --data-dir="$DATADIR" 2>/dev/null) || return 0
    printf '%s\n' "$list" | awk -F '  +' 'NR == 1 { if ($2 != "OWNER") exit 1; next } $2 != "dev" { exit 1 }' || return 0
    list=$(sp_cli ls 2>/dev/null) || return 0
    RUNNING=$(printf '%s\n' "$list" | awk -F '  +' '
      NR == 1 { if ($2 != "STATE") bad = 1; next }
      $2 != "hibernated" && $2 != "lost" { n++ }
      END { if (bad || NR == 0) exit 1; print n + 0 }') || RUNNING=""
  }

  # can_hand_over: the server that runs takes a new version without a restart.
  # Its unit has ExecReload, and its process answers sp server status, without a
  # reason why it can only be restarted.
  can_hand_over() {
    is_active && [ -x "$BINDIR/sp" ] && grep -q '^ExecReload=' "$UNITDIR/$UNIT" 2>/dev/null || return 1
    st=$("$BINDIR/sp" server status --json --data-dir "$DATADIR" 2>/dev/null) || return 1
    case "$st" in *'"restart":'*) return 1 ;; esac
  }

  # allow_restart: a server that runs is stopped only with --restart, with a yes,
  # or when that ends nothing. One that can hand over is not stopped at all.
  allow_restart() {
    { [ -n "$CHANGES" ] || [ "$NEW_ENV" -eq 1 ]; } && is_active || return 0
    if can_hand_over; then
      HANDOVER=1
      log "$UNIT hands its sandboxes over to the new version: nothing ends"
      return 0
    fi
    [ "$RESTART" -eq 0 ] || return 0
    count_running
    if [ "$RUNNING" = 0 ]; then
      IDLE=1
      log "$UNIT has to restart; no sandbox runs, so that ends nothing"
      return 0
    fi
    what="the sandboxes that run"
    [ -z "$RUNNING" ] || what="$what ($RUNNING)"
    [ -z "$CHANGES" ] || log "this run would change:$CHANGES"
    if ask n "That needs a restart of $UNIT, which ends $what. Hibernated ones stay. Restart now?"; then
      RESTART=1
      return 0
    fi
    # The new addresses alone can wait: report_kept says how to set them.
    if [ -z "$CHANGES" ]; then
      NEW_ENV=0
      return 0
    fi
    die "that needs a restart of $UNIT, which ends $what (hibernated ones stay). Nothing was changed; run again with --restart when it suits you"
  }

  # The configuration that exists decides; without one, the options do.
  read_config() {
    DATADIR="$ROOT/var/lib/safepit"
    KEEP_ENV=0
    EXTRA=""
    if [ -f "$ENVFILE" ]; then
      KEEP_ENV=1
      v=$(env_value SAFEPIT_DATA_DIR)
      [ -z "$v" ] || DATADIR="$ROOT$v"
      LISTEN=$(env_value SAFEPIT_LISTEN)
      PUBLIC_URL=$(env_value SAFEPIT_PUBLIC_URL)
      DOMAIN=$(env_value SAFEPIT_DOMAIN)
      EGRESS=$(env_value SAFEPIT_EGRESS_ALLOW)
      RUNTIME_ENV=$(env_value SAFEPIT_RUNTIME)
      PORT=${LISTEN##*:}
      case "$PORT" in
        ""|*[!0-9]*) die "cannot read the port from SAFEPIT_LISTEN in $ENVFILE" ;;
      esac

      case "$(env_value SAFEPIT_STORE)" in
        ""|sqlite:*) ;;
        *) die "$ENVFILE uses another store than SQLite: this is not a personal server. Upgrade it with install.sh" ;;
      esac
      case "$(env_value SAFEPIT_NO_JAILER)" in
        ""|0|f|F|false|FALSE|False) ;;
        *) die "SAFEPIT_NO_JAILER in $ENVFILE turns off the jailer of Firecracker; remove it and run again" ;;
      esac
      EXTRA=$(env_value SAFEPIT_EXTRA_ARGS)
      extra=" $EXTRA "
      case "$extra" in
        *" --no-jailer "*|*" --no-jailer="*) die "--no-jailer in $ENVFILE turns off the jailer of Firecracker; remove it and run again" ;;
        *" --tls"*) die "$ENVFILE sets up TLS: this is not a loopback server. Upgrade it with install.sh" ;;
      esac
      case "$extra" in
        *" --egress-allow-private"*) warn "$ENVFILE has --egress-allow-private: sandboxes may reach your private network${TS_ON:+ or tailnet}" ;;
      esac
      case "$RUNTIME_ENV" in
        ""|auto) RUNTIME_ENV=auto ;;
        firecracker|gvisor) ;;
        local) die "SAFEPIT_RUNTIME=local in $ENVFILE runs sandboxes without isolation. Set it to firecracker or gvisor and run again" ;;
        *) die "unknown SAFEPIT_RUNTIME in $ENVFILE" ;;
      esac
      if [ -n "$RUNTIME_WANT" ] && [ "$RUNTIME_WANT" != "$RUNTIME_ENV" ]; then
        die "$ENVFILE has SAFEPIT_RUNTIME=$RUNTIME_ENV and is not changed by this script. Set it to $RUNTIME_WANT there and run again"
      fi
      case "$LISTEN" in
        127.0.0.1:*|localhost:*|'[::1]:'*) ;;
        *)
          [ "$TAILSCALE" -eq 0 ] ||
            die "$ENVFILE has SAFEPIT_LISTEN=$LISTEN, every interface, where Tailscale needs the port. Set SAFEPIT_LISTEN=127.0.0.1:$PORT there and run again"
          warn "SAFEPIT_LISTEN=$LISTEN in $ENVFILE: Safepit answers on every interface of this machine, over plain HTTP. For a personal server set SAFEPIT_LISTEN=127.0.0.1:$PORT and restart"
          ;;
      esac
    else
      RUNTIME_ENV=""
      PORT=${PORT_WANT:-8080}
      EGRESS=$EGRESS_WANT
      LISTEN="127.0.0.1:$PORT"
    fi
    case "$DATADIR" in
      /*) ;;
      *) die "SAFEPIT_DATA_DIR in $ENVFILE must be an absolute path" ;;
    esac
    STATE="$DATADIR/selfhost"
  }

  choose_runtime() {
    RUNTIME=$RUNTIME_WANT
    case "$RUNTIME_ENV" in
      firecracker|gvisor) RUNTIME=$RUNTIME_ENV ;;
    esac
    if [ -z "$RUNTIME" ]; then
      if kvm_usable; then
        RUNTIME=firecracker
        log "runtime: Firecracker, /dev/kvm works"
      else
        RUNTIME=gvisor
        if [ -e "$ROOT/dev/kvm" ]; then
          log "runtime: gVisor, /dev/kvm exists but does not open"
        else
          log "runtime: gVisor, this machine has no /dev/kvm"
        fi
      fi
    else
      log "runtime: $RUNTIME"
    fi
    if [ "$RUNTIME" = firecracker ] && ! kvm_usable; then
      die "Firecracker needs /dev/kvm, which does not open on this machine. Turn on virtualization, or use gVisor"
    fi
    check_tools "$RUNTIME"
  }

  # runtime_complete: the directory of the pinned version has all its files.
  runtime_complete() {
    for f in $RUNTIME_FILES; do
      [ -e "$RUNTIME_DIR/$f" ] || return 1
    done
  }

  # runtime_linked: $BINDIR has links to the directory of the pinned version.
  runtime_linked() {
    for b in $RUNTIME_LINKS; do
      [ -L "$BINDIR/$b" ] && [ "$(readlink "$BINDIR/$b")" = "$RUNTIME_DIR/$b" ] || return 1
    done
  }

  # plan_runtime sets NEW_RUNTIME=1 when the pinned version must be downloaded,
  # LINK_RUNTIME=1 when only the links in $BINDIR must point to it, and
  # TAKE_OVER=1 when it is in $BINDIR itself, as an earlier version of this
  # script put it there.
  plan_runtime() {
    NEW_RUNTIME=0
    LINK_RUNTIME=0
    TAKE_OVER=0
    if [ "$RUNTIME" = firecracker ]; then
      name=Firecracker want=$FC_VERSION main_bin=firecracker
      RUNTIME_DIR="$LIBDIR/firecracker-$FC_VERSION"
      RUNTIME_FILES="firecracker jailer"
      RUNTIME_LINKS="firecracker jailer"
    else
      name=gVisor want=$GV_VERSION main_bin=runsc
      RUNTIME_DIR="$LIBDIR/gvisor-$GV_VERSION"
      RUNTIME_FILES="runsc gvisor-bin"
      RUNTIME_LINKS="runsc"
    fi
    have=$(stamp "runtime-$RUNTIME")
    if path=$(find_bin "$main_bin"); then
      if [ -z "$have" ]; then
        log "keeping the $name already on this machine: $path"
        if [ "$RUNTIME" = firecracker ] && ! find_bin jailer >/dev/null; then
          die "$path has no jailer beside it, and Safepit does not run Firecracker without one. Install the jailer of the same release, or remove $path so that this script installs both"
        fi
        return 0
      fi
      if runtime_complete && runtime_linked; then
        [ "$have" = "$want" ] || LINK_RUNTIME=1
        return 0
      fi
      if [ "$have" = "$want" ] && [ ! -L "$BINDIR/$main_bin" ] && ! runtime_complete; then
        TAKE_OVER=1
        for f in $RUNTIME_FILES; do
          [ -e "$BINDIR/$f" ] || TAKE_OVER=0
        done
        [ "$TAKE_OVER" -eq 0 ] || return 0
      fi
    fi
    if runtime_complete; then
      LINK_RUNTIME=1
    else
      NEW_RUNTIME=1
    fi
    add_change "$name $want in $RUNTIME_DIR"
  }

  plan_kernel() {
    NEW_KERNEL=0
    [ "$RUNTIME" = firecracker ] || return 0
    have=$(stamp kernel)
    if [ -e "$DATADIR/vmlinux" ]; then
      if [ -z "$have" ]; then
        log "keeping the guest kernel already at $DATADIR/vmlinux"
        return 0
      fi
      [ "$have" != "$KERNEL_VERSION" ] || return 0
    fi
    NEW_KERNEL=1
    add_change "guest kernel $KERNEL_VERSION"
  }

  # template_path <name>: the image this runtime starts it from.
  template_path() {
    if [ "$RUNTIME" = firecracker ]; then
      printf '%s' "$DATADIR/templates/$1/rootfs.ext4"
    else
      printf '%s' "$DATADIR/templates/$1/rootfs"
    fi
  }

  plan_templates() {
    NEW_TEMPLATES=""
    for t in base coding-agent; do
      tar="$t-rootfs-$ARCH.tar.gz"
      have=$(stamp "template-$t-$RUNTIME")
      sum=$(sum_of "$tar")
      if [ "$t" = coding-agent ] && [ "$AGENT" -eq 0 ] && [ -z "$have" ]; then
        continue
      fi
      if [ -z "$sum" ]; then
        if [ "$t" = coding-agent ] && [ "$AGENT" -eq 0 ]; then
          warn "the coding-agent template installed here is not in these artifacts and stays at its old version; build them with TEMPLATES='base coding-agent' to upgrade it"
          continue
        fi
        [ -n "$FROM" ] ||
          die "release $TAG has no $tar; choose another with --release, or use --build in a checkout"
        die "the artifacts have no $tar; build them with: make selfhost ARCH=$ARCH TEMPLATES='base$([ "$t" = base ] || printf ' %s' "$t")'"
      fi
      if [ -e "$(template_path "$t")" ]; then
        if [ -z "$have" ]; then
          warn "keeping the $t template that was not made by this script: $(template_path "$t"). Its guest agent may be older than the server; move it away and run again to replace it"
          continue
        fi
        [ "$have" != "$sum" ] || continue
      fi
      NEW_TEMPLATES="$NEW_TEMPLATES $t"
      add_change "template $t"
    done
  }

  plan_env() {
    NEW_ENV=0
    [ "$TAILSCALE" -eq 1 ] && [ "$KEEP_ENV" -eq 1 ] && env_is_local || return 0
    NEW_ENV=1
  }

  plan_service() {
    if ! [ -x "$BINDIR/sp" ] || [ "$(digest 256 "$BINDIR/sp")" != "$(sum_of "safepit-linux-$ARCH")" ]; then
      add_change "Safepit binary"
    fi
    for u in "$UNIT" 'safepit-gateway@.service'; do
      if ! [ -f "$UNITDIR/$u" ] || [ "$(digest 256 "$UNITDIR/$u")" != "$(sum_of "$u")" ]; then
        add_change "systemd unit $u"
      fi
    done
    if [ "$KEEP_ENV" -eq 0 ]; then
      add_change "configuration $ENVFILE"
    fi
  }

  # Only what the script goes on to use is read, and all of it is checked
  # before the first change.
  stage_bundle() {
    if remote; then
      BUNDLE="$STAGE/bundle"
      mkdir "$BUNDLE"
      if [ -z "$FROM" ]; then
        find_release
      fi
      fetch SHA256SUMS
      fetch_signature
    else
      BUNDLE=$FROM
    fi
    [ -n "$(sum_of "safepit-linux-$ARCH")" ] ||
      die "the artifacts are not for this machine ($ARCH); build them with: make selfhost ARCH=$ARCH"
  }

  take_file() { # <name>
    if remote; then
      fetch "$1"
    else
      [ -f "$BUNDLE/$1" ] || die "$BUNDLE has no $1; copy the whole directory"
    fi
    check_digest 256 "$1" "$BUNDLE/$1" "$(sum_of "$1")"
  }

  free_gib() {
    d=$DATADIR
    while [ ! -e "$d" ]; do d=$(dirname "$d"); done
    df -Pk "$d" 2>/dev/null | awk 'NR == 2 {print int($4 / 1048576)}'
  }

  check_disk() {
    want=5
    case "$NEW_TEMPLATES" in
      *coding-agent*) want=$AGENT_GIB ;;
    esac
    free=$(free_gib) || free=""
    case "$free" in
      ""|*[!0-9]*) warn "cannot read the free disk space at $DATADIR" ;;
      *) [ "$free" -ge "$want" ] || die "$free GiB free on the disk of $DATADIR; this needs $want GiB" ;;
    esac
  }

  # Something else on the port would answer for Safepit. curl exits with 7 only
  # when nothing accepts the connection.
  check_port() {
    ! is_active || return 0
    rc=0
    curl -s -o /dev/null --noproxy '*' --max-time 3 "http://127.0.0.1:$PORT/" 2>/dev/null || rc=$?
    [ "$rc" -eq 7 ] && return 0
    if [ "$KEEP_ENV" -eq 1 ]; then
      die "port $PORT is used by another program, and $UNIT is not running. Free the port, or change it in $ENVFILE"
    fi
    die "port $PORT is used by another program on this machine; choose another with --port"
  }

  # --- the data volume -------------------------------------------------

  # Each Firecracker sandbox starts from a copy of its template's disk. On XFS
  # with reflink or btrfs the copy is a clone; on ext4 it is all the data, for
  # seconds. Where the disk has no reflink, a first install puts the whole data
  # directory on an XFS image: the disks, snapshots and templates must share one
  # filesystem to be cloned and linked. docs/INSTALL.md, "Data volume".

  # volume_names sets IMAGE (and IMAGE_PATH, without ROOT), MOUNT_UNIT and
  # DROPIN for $DATADIR; false for a path that a unit name would have to escape.
  volume_names() {
    WHERE=${DATADIR#"$ROOT"}
    case "$WHERE" in
      /?*/?*) ;;
      *) return 1 ;;
    esac
    case "$WHERE" in
      *[!A-Za-z0-9/_]*|*//*|*/) return 1 ;;
    esac
    IMAGE_PATH="$WHERE.xfs"
    IMAGE="$ROOT$IMAGE_PATH"
    MOUNT_UNIT="$(printf '%s' "${WHERE#/}" | tr / -).mount"
    DROPIN="$UNITDIR/$UNIT.d/data-volume.conf"
  }

  # has_reflink <dir>: whether a file there can be cloned. Any cp but GNU's
  # refuses the option, which reads as a no.
  has_reflink() {
    probe="$1/.safepit-reflink.$$"
    rc=0
    { printf x > "$probe" && cp --reflink=always "$probe" "$probe.2"; } 2>/dev/null || rc=1
    rm -f "$probe" "$probe.2"
    return "$rc"
  }

  xfs_known() {
    grep -qw xfs "$ROOT/proc/filesystems" 2>/dev/null && return 0
    # A module until the first XFS is mounted.
    [ -z "$ROOT" ] && command -v modprobe >/dev/null 2>&1 && modprobe -q xfs 2>/dev/null &&
      grep -qw xfs /proc/filesystems
  }

  no_volume() {
    warn "$1, so the data stays on the disk of $(dirname "$DATADIR"), without reflink: each sandbox starts from a full copy of its template, which takes seconds. docs/INSTALL.md, \"Data volume\""
  }

  write_volume_units() {
    mkdir -p "$UNITDIR/$UNIT.d"
    cat > "$UNITDIR/$MOUNT_UNIT.tmp" <<EOF
# Written by selfhost.sh: Safepit's data on an XFS image with reflink, where a
# copy of a template's disk is a clone (docs/INSTALL.md, "Data volume").
[Unit]
Description=Safepit data volume
Documentation=$REPO/blob/main/docs/INSTALL.md
RequiresMountsFor=$IMAGE_PATH

[Mount]
What=$IMAGE_PATH
Where=$WHERE
Type=xfs
Options=loop,noatime

[Install]
WantedBy=multi-user.target
EOF
    mv -f "$UNITDIR/$MOUNT_UNIT.tmp" "$UNITDIR/$MOUNT_UNIT"
    cat > "$DROPIN.tmp" <<EOF
# Written by selfhost.sh: the server starts once its data volume is mounted,
# never on the empty directory under it, and stops before it is unmounted.
[Unit]
RequiresMountsFor=$WHERE

[Service]
# Direct I/O on the loop device: the data is cached once, by XFS, and not again
# for the image behind it. Without it the volume works as well.
ExecStartPre=-/bin/sh -c 'losetup --direct-io=on "\$\$(findmnt -n -o SOURCE --mountpoint $WHERE)"'
EOF
    mv -f "$DROPIN.tmp" "$DROPIN"
    systemctl daemon-reload
  }

  mount_volume() {
    systemctl enable --now "$MOUNT_UNIT" && systemctl is-active --quiet "$MOUNT_UNIT"
  }

  drop_volume_units() {
    systemctl disable --now "$MOUNT_UNIT" >/dev/null 2>&1 || true
    rm -f "$UNITDIR/$MOUNT_UNIT" "$DROPIN"
    rmdir "$UNITDIR/$UNIT.d" 2>/dev/null || true
    systemctl daemon-reload || true
  }

  # ensure_volume: before anything is written in $DATADIR. A volume of an
  # earlier run is mounted; a new one is made only for a first install.
  ensure_volume() {
    volume_names || return 0
    if [ -f "$UNITDIR/$MOUNT_UNIT" ]; then
      mount_volume ||
        die "the data volume $IMAGE_PATH does not mount, and the data of Safepit is on it. See: journalctl -u $MOUNT_UNIT -n 50"
      return 0
    fi
    if [ -f "$IMAGE" ]; then
      # Kept by --uninstall, or made by hand as docs/INSTALL.md says.
      if [ -n "$(ls -A "$DATADIR" 2>/dev/null)" ]; then
        warn "$IMAGE_PATH is not mounted, because $WHERE has files of its own"
        return 0
      fi
      log "mounting the data volume $IMAGE_PATH at $WHERE"
      write_volume_units
      mount_volume ||
        die "the data volume $IMAGE_PATH does not mount. See: journalctl -u $MOUNT_UNIT -n 50"
      return 0
    fi
    [ "$RUNTIME" = firecracker ] || return 0
    if [ "$KEEP_ENV" -eq 1 ] || [ -e "$DATADIR" ]; then
      # Not moved: docs/INSTALL.md has the steps.
      if [ -d "$DATADIR" ] && ! has_reflink "$DATADIR"; then
        log "note: $WHERE has no reflink, so each sandbox starts from a full copy of its template. docs/INSTALL.md, \"Data volume\", has the steps to move it to a volume"
      fi
      return 0
    fi
    parent=$(dirname "$DATADIR")
    mkdir -p "$parent"
    if has_reflink "$parent"; then
      log "data: $(dirname "$WHERE") clones files (reflink), so a sandbox's copy of its template costs nothing"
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
      log "installing with apt-get: xfsprogs"
      { DEBIAN_FRONTEND=noninteractive apt-get update -qq &&
        DEBIAN_FRONTEND=noninteractive apt-get install -y -qq xfsprogs; } < /dev/null >&2 || true
      hash -r
    fi
    if ! command -v mkfs.xfs >/dev/null 2>&1; then
      no_volume "mkfs.xfs is missing (package xfsprogs)"
      return 0
    fi
    if ! command -v fallocate >/dev/null 2>&1; then
      no_volume "fallocate is missing (package util-linux)"
      return 0
    fi
    log "data volume: $size GiB of XFS with reflink in $IMAGE_PATH, mounted at $WHERE; $keep GiB stay free on the disk"
    # Reserved now, not sparse: an XFS whose image cannot grow on a full disk
    # loses writes it took as done.
    if ! fallocate -l "${size}G" "$IMAGE"; then
      rm -f "$IMAGE"
      no_volume "fallocate cannot reserve the image in $parent"
      return 0
    fi
    chmod 0600 "$IMAGE"
    if ! mkfs.xfs -q -L safepit-data -m reflink=1 "$IMAGE" >&2; then
      rm -f "$IMAGE"
      no_volume "mkfs.xfs could not make the volume (reflink needs xfsprogs 4.16 or newer)"
      return 0
    fi
    write_volume_units
    mkdir -m 0700 "$DATADIR"
    if ! mount_volume; then
      drop_volume_units
      rmdir "$DATADIR" 2>/dev/null || true
      rm -f "$IMAGE"
      no_volume "the volume did not mount (journalctl -u $MOUNT_UNIT)"
      return 0
    fi
    # The root of a new XFS is open to all.
    chmod 0700 "$DATADIR"
  }

  # --- prepare, next to the final place, while the server still runs ----

  prepare_runtime() {
    [ "$NEW_RUNTIME" -eq 1 ] || return 0
    mkdir "$STAGE/runtime"
    if [ "$RUNTIME" = firecracker ]; then
      dir="release-$FC_VERSION-$MACHINE"
      download "Firecracker $FC_VERSION" "$FC_URL/$FC_VERSION/firecracker-$FC_VERSION-$MACHINE.tgz" "$STAGE/runtime.tgz"
      check_digest 256 "Firecracker $FC_VERSION" "$STAGE/runtime.tgz" "$FC_SHA256"
      tar -xzf "$STAGE/runtime.tgz" -C "$STAGE/runtime" "$dir/firecracker-$FC_VERSION-$MACHINE" "$dir/jailer-$FC_VERSION-$MACHINE"
      for b in firecracker jailer; do
        mv "$STAGE/runtime/$dir/$b-$FC_VERSION-$MACHINE" "$STAGE/runtime/$b"
      done
      new="firecracker jailer"
    else
      pack=bz2 unpack=bzip2 sum=$GV_SHA512_bz2
      if command -v zstd >/dev/null 2>&1; then
        pack=zstd unpack=zstd sum=$GV_SHA512_zstd
      fi
      download "gVisor $GV_VERSION" "$GV_URL/$GV_VERSION/$MACHINE/gvisor.tar.$pack" "$STAGE/runtime.pack"
      check_digest 512 "gVisor $GV_VERSION" "$STAGE/runtime.pack" "$sum"
      "$unpack" -dc < "$STAGE/runtime.pack" | tar -xf - -C "$STAGE/runtime"
      [ -d "$STAGE/runtime/gvisor-bin" ] || die "the gVisor archive has no gvisor-bin directory"
      new="gvisor-bin runsc"
    fi
    # Copied beside its final place now, renamed later: a rename within one disk
    # cannot stop half way.
    staged="$LIBDIR/.${RUNTIME_DIR##*/}.selfhost"
    rm -rf "$staged"
    mkdir -p "$staged"
    for b in $new; do
      cp -R "$STAGE/runtime/$b" "$staged/$b"
    done
    chmod -R u+rwX,go+rX,go-w "$staged"
    [ "$(id -u)" -ne 0 ] || chown -R 0:0 "$staged"
    rm -rf "$STAGE/runtime" "$STAGE/runtime.tgz" "$STAGE/runtime.pack"
  }

  # link_runtime points the links in $BINDIR to $RUNTIME_DIR, each with a
  # rename: there is no moment without the file.
  link_runtime() {
    mkdir -p "$BINDIR"
    for b in $RUNTIME_LINKS; do
      rm -f "$BINDIR/.$b.selfhost"
      ln -s "$RUNTIME_DIR/$b" "$BINDIR/.$b.selfhost"
      mv -f "$BINDIR/.$b.selfhost" "$BINDIR/$b"
    done
  }

  # take_over_runtime copies the runtime that an earlier run put in $BINDIR to a
  # directory of its version, and puts links in its place. A server that runs
  # finds the same files under the same names, and its VMs stay adoptable: the
  # VMM keeps the name firecracker.
  take_over_runtime() {
    [ "$TAKE_OVER" -eq 1 ] || return 0
    staged="$LIBDIR/.${RUNTIME_DIR##*/}.selfhost"
    rm -rf "$staged"
    mkdir -p "$staged"
    for f in $RUNTIME_FILES; do
      cp -Rp "$BINDIR/$f" "$staged/$f"
    done
    mv "$staged" "$RUNTIME_DIR"
    link_runtime
    log "moved $name $want to $RUNTIME_DIR; $BINDIR has links to it"
  }

  prepare_kernel() {
    [ "$NEW_KERNEL" -eq 1 ] || return 0
    download "the guest kernel $KERNEL_VERSION" "$KERNEL_URL/$MACHINE/vmlinux-$KERNEL_VERSION" "$STAGE/vmlinux"
    check_digest 256 "the guest kernel $KERNEL_VERSION" "$STAGE/vmlinux" "$KERNEL_SHA256"
    chmod 0644 "$STAGE/vmlinux"
  }

  # add_vendor_agents <root>: Claude Code and Antigravity CLI, which only their
  # makers may distribute, so a release has the script that gets them and not the
  # programs. It runs inside the image, with this server's network. The mounts
  # are in a namespace of their own and end with it.
  add_vendor_agents() {
    vendor=/usr/local/lib/safepit/vendor-agents
    [ -f "$1$vendor" ] && [ ! -e "$1/usr/local/lib/agy/agy" ] || return 0
    log "downloading Claude Code from Anthropic and Antigravity CLI from Google; their terms apply"
    # shellcheck disable=SC2016 # expanded by the inner shell
    unshare -m sh -c '
      set -e
      mount -t proc proc "$1/proc"
      mount --bind /dev "$1/dev"
      mount --bind /etc/resolv.conf "$1/etc/resolv.conf"
      exec env -i HOME=/root PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin chroot "$1" "$2"
    ' sh "$1" "$vendor" > "$STATE/vendor-agents.log" 2>&1 || {
      tail -n 20 "$STATE/vendor-agents.log" >&2
      die "could not install Claude Code and Antigravity CLI in the template (above); nothing that runs here was changed. Run the script again to retry"
    }
  }

  prepare_templates() {
    for t in $NEW_TEMPLATES; do
      take_file "$t-rootfs-$ARCH.tar.gz"
      log "unpacking template $t"
      mkdir -p "$STAGE/$t/rootfs"
      tar --numeric-owner -xzpf "$BUNDLE/$t-rootfs-$ARCH.tar.gz" -C "$STAGE/$t/rootfs"
      if remote; then
        rm -f "${BUNDLE:?}/${t:?}-rootfs-${ARCH:?}.tar.gz"
      fi
      [ -e "$STAGE/$t/rootfs/sbin/guest-agent" ] || die "template $t has no /sbin/guest-agent; build the artifacts again"
      add_vendor_agents "$STAGE/$t/rootfs"
      if [ "$RUNTIME" = firecracker ]; then
        # As in build-rootfs.sh: sparse, and the label has room for 16 characters.
        size=2G
        [ "$t" != coding-agent ] || size=8G
        truncate -s "$size" "$STAGE/$t/rootfs.ext4"
        mkfs.ext4 -q -F -L "$(printf 'safepit-%s' "$t" | cut -c 1-16)" -d "$STAGE/$t/rootfs" "$STAGE/$t/rootfs.ext4" ||
          die "mkfs.ext4 could not make the image of template $t"
        chmod 0644 "$STAGE/$t/rootfs.ext4"
        rm -rf "$STAGE/$t/rootfs"
      fi
    done
  }

  # --- apply -----------------------------------------------------------

  # The directory of the version before stays: the server that runs may still
  # start VMMs from it until it is replaced.
  apply_runtime() {
    place_runtime || return 0
    link_runtime
    set_stamp "runtime-$RUNTIME" "$want_runtime"
    log "installed $RUNTIME $want_runtime in $RUNTIME_DIR"
  }

  # place_runtime puts the directory of the new version in place; the links
  # stay. It fails when there is nothing to do.
  place_runtime() {
    [ "$NEW_RUNTIME" -eq 1 ] || [ "$LINK_RUNTIME" -eq 1 ] || return 1
    # A run that stops here installs it again. Without any stamp the binary
    # would be taken for one that the user installed.
    set_stamp "runtime-$RUNTIME" partial
    if [ "$NEW_RUNTIME" -eq 1 ]; then
      # Incomplete: a directory cannot be renamed over another.
      [ ! -d "$RUNTIME_DIR" ] || rm -rf "${RUNTIME_DIR:?}"
      mv "$LIBDIR/.${RUNTIME_DIR##*/}.selfhost" "$RUNTIME_DIR"
    fi
  }

  # hand_over upgrades the server that runs with the steps of sp server upgrade:
  # the new sp takes the release from $BUNDLE, points the links of the runtime at
  # the new directory, hands over with systemctl reload, and proves it. When the
  # handover fails the server goes on with what it had.
  hand_over() {
    place_runtime || true
    yes=""
    [ "$RESTART" -eq 0 ] && [ "$YES" -eq 0 ] || yes=--yes
    # shellcheck disable=SC2086 # empty or one word
    if ! SAFEPIT_SELFHOST=1 "$BUNDLE/safepit-linux-$ARCH" server upgrade --from "$BUNDLE" --unit "$UNIT" $yes < /dev/null; then
      die "the upgrade of $UNIT did not finish (above). Run this script again once the cause is fixed"
    fi
    if [ "$NEW_RUNTIME" -eq 1 ] || [ "$LINK_RUNTIME" -eq 1 ]; then
      # sp server upgrade moves links it knows; these are for a runtime it left.
      runtime_linked || link_runtime
      set_stamp "runtime-$RUNTIME" "$want_runtime"
      log "installed $RUNTIME $want_runtime in $RUNTIME_DIR"
    fi
    for u in 'safepit-gateway@.service'; do
      if ! [ -f "$UNITDIR/$u" ] || [ "$(digest 256 "$UNITDIR/$u")" != "$(sum_of "$u")" ]; then
        cp "$BUNDLE/$u" "$UNITDIR/.$u.selfhost"
        chmod 0644 "$UNITDIR/.$u.selfhost"
        mv -f "$UNITDIR/.$u.selfhost" "$UNITDIR/$u"
        systemctl daemon-reload
      fi
    done
  }

  apply_assets() {
    if [ "$NEW_KERNEL" -eq 1 ]; then
      set_stamp kernel partial
      mv -f "$STAGE/vmlinux" "$DATADIR/vmlinux"
      set_stamp kernel "$KERNEL_VERSION"
      log "installed guest kernel $KERNEL_VERSION"
    fi
    for t in $NEW_TEMPLATES; do
      dst=$(template_path "$t")
      mkdir -p "$(dirname "$dst")"
      set_stamp "template-$t-$RUNTIME" partial
      [ ! -d "$dst" ] || mv "$dst" "$STAGE/$t/old"
      mv -f "$STAGE/$t/${dst##*/}" "$dst"
      set_stamp "template-$t-$RUNTIME" "$(sum_of "$t-rootfs-$ARCH.tar.gz")"
      log "installed template $t"
    done
  }

  write_env() {
    [ "$KEEP_ENV" -eq 0 ] || return 0
    [ -d "$ETCDIR" ] || { mkdir -p "$(dirname "$ETCDIR")" && mkdir -m 0700 "$ETCDIR"; }
    (
      umask 077
      cat > "$ENVFILE.tmp" <<EOF
# Safepit server for personal use, written by selfhost.sh (mode 0600). A later
# run keeps this file. Edit, then: systemctl restart safepit-server
# (a restart ends the sandboxes that run).
SAFEPIT_DATA_DIR=/var/lib/safepit
# This machine only: reach it through an SSH tunnel or tailscale serve.
SAFEPIT_LISTEN=$LISTEN
SAFEPIT_PUBLIC_URL=$PUBLIC_URL
# Previews are on <port>-<id>.safepit.<domain>.
SAFEPIT_DOMAIN=$DOMAIN
SAFEPIT_RUNTIME=$RUNTIME
# Hosts a sandbox reaches when its create names none, separated by commas.
# Empty: nothing. *: the whole internet. Private and tailnet addresses are
# refused in each case.
SAFEPIT_EGRESS_ALLOW=$EGRESS
SAFEPIT_STORE=
SAFEPIT_SNAPSHOTS=
# More "sp server" flags, split on spaces (docs/CONFIGURATION.md).
# --preview-dns answers for the names of the previews, on the tailnet address.
SAFEPIT_EXTRA_ARGS=$EXTRA
EOF
    )
    mv -f "$ENVFILE.tmp" "$ENVFILE"
    log "wrote $ENVFILE (0600)"
  }

  # The three addresses of a server that joins the tailnet; the rest of the file
  # stays as it is.
  update_env() {
    [ "$NEW_ENV" -eq 1 ] || return 0
    (
      umask 077
      awk -v url="$WANT_URL" -v domain="$WANT_DOMAIN" -v extra="$WANT_DNS" '
        /^SAFEPIT_PUBLIC_URL=/ { print "SAFEPIT_PUBLIC_URL=" url; next }
        /^SAFEPIT_DOMAIN=/ { print "SAFEPIT_DOMAIN=" domain; next }
        /^SAFEPIT_EXTRA_ARGS=/ { print "SAFEPIT_EXTRA_ARGS=" extra; next }
        { print }' "$ENVFILE" > "$ENVFILE.tmp"
    ) || die "cannot write $ENVFILE.tmp"
    mv -f "$ENVFILE.tmp" "$ENVFILE"
    PUBLIC_URL=$WANT_URL
    DOMAIN=$WANT_DOMAIN
    EXTRA=$WANT_DNS
    log "set the tailnet addresses in $ENVFILE"
  }

  # Made before the first start: a server that finds no key makes one and
  # prints it to the journal.
  ensure_key() {
    [ ! -s "$KEYFILE" ] || return 0
    (
      umask 077
      "$BINDIR/sp" key create --data-dir="$DATADIR" --owner dev --name selfhost > "$STAGE/key.out"
      sed -n 's/^key: *//p' "$STAGE/key.out" > "$STAGE/key"
    ) || die "could not create an API key"
    [ -s "$STAGE/key" ] || die "could not read the API key that sp created"
    cp "$STAGE/key" "$KEYFILE.tmp"
    chmod 0600 "$KEYFILE.tmp"
    mv -f "$KEYFILE.tmp" "$KEYFILE"
    rm -f "$STAGE/key" "$STAGE/key.out"
    log "created an API key in $KEYFILE (0600)"
  }

  run_installer() { # [--server]
    if ! SAFEPIT_DOWNLOAD_URL="file://$BUNDLE" sh "$BUNDLE/install.sh" "$@" > "$STATE/install.log" 2>&1; then
      cat "$STATE/install.log" >&2
      die "install.sh failed (its output is above)"
    fi
  }

  # --- proof -----------------------------------------------------------

  prove() {
    step "Checking the server"
    i=0
    until curl -fsS -o /dev/null --noproxy '*' --max-time 3 "http://127.0.0.1:$PORT/healthz" 2>/dev/null; do
      i=$((i + 1))
      [ "$i" -lt 60 ] || die "the server does not answer on 127.0.0.1:$PORT. See: journalctl -u $UNIT -n 50"
      sleep 1
    done
    "$BINDIR/sp" doctor --data-dir "$DATADIR" --runtime "$RUNTIME" ||
      die "sp doctor found a problem (above); fix it and run this script again"

    step "Starting a sandbox to prove that it works"
    PROOF_ID=$(sp_cli create --template base --timeout 5m) || {
      PROOF_ID=""
      die "the sandbox was not created. See: journalctl -u $UNIT -n 50. If the API key was refused, remove $KEYFILE and run again for a new one"
    }
    # The shell in the sandbox does the sum: an echo of the command would not.
    # shellcheck disable=SC2016 # expanded in the sandbox
    out=$(sp_cli exec "$PROOF_ID" -- sh -c 'echo "safepit $((40 + 2)) $(uname -s)"') ||
      die "the command failed in sandbox $PROOF_ID. See: journalctl -u $UNIT -n 50"
    [ "$out" = "safepit 42 Linux" ] || die "unexpected answer from sandbox $PROOF_ID"
    id=$PROOF_ID
    sp_cli rm "$id" || die "sandbox $id could not be removed"
    PROOF_ID=""
    log "ok: sandbox $id started, ran a command and was removed"
  }

  # --- access and summary ----------------------------------------------

  serve_tailnet() {
    [ "$TAILSCALE" -eq 1 ] || return 0
    step "Opening the server to your tailnet"
    ts_serve_state
    case "$TS_SERVE" in
      taken) die "'tailscale serve' uses port $PORT for something else" ;;
      free)
        # Raw TCP to loopback. Tailscale keeps it over restarts, and Safepit
        # need not wait at boot for an address that does not exist yet.
        tailscale serve --bg --tcp="$PORT" "tcp://127.0.0.1:$PORT" >/dev/null ||
          die "tailscale serve failed; the server works on 127.0.0.1:$PORT"
        ;;
    esac
    log "tailnet: $TS_NAME ($TS_IP), port $PORT; not public"
    if [ -n "$PREVIEW_DOMAIN" ] && command -v getent >/dev/null 2>&1; then
      preview_resolves "$PREVIEW_DOMAIN" ||
        warn "3000-test.safepit.$PREVIEW_DOMAIN does not resolve to $TS_IP from here. Previews need this DNS record: *.safepit.$PREVIEW_DOMAIN  A  $TS_IP"
    fi
  }

  # What was asked for and the kept configuration says otherwise.
  report_kept() {
    [ "$KEEP_ENV" -eq 1 ] || return 0
    lines=""
    if [ -n "$PORT_WANT" ] && [ "$PORT_WANT" != "$PORT" ]; then
      lines="$lines
  SAFEPIT_LISTEN=127.0.0.1:$PORT_WANT   (and the port in SAFEPIT_PUBLIC_URL)"
    fi
    if [ "$EGRESS_SET" -eq 1 ] && [ "$EGRESS_WANT" != "$EGRESS" ]; then
      lines="$lines
  SAFEPIT_EGRESS_ALLOW=$EGRESS_WANT"
    fi
    if [ "$TAILSCALE" -eq 1 ]; then
      [ "$WANT_URL" = "$PUBLIC_URL" ] || lines="$lines
  SAFEPIT_PUBLIC_URL=$WANT_URL"
      # A domain of the user's own is not second-guessed.
      case "$PREVIEW_DOMAIN:$DOMAIN" in
        :localhost|:internal|:*.internal|?*:*)
          [ "$WANT_DOMAIN" = "$DOMAIN" ] || lines="$lines
  SAFEPIT_DOMAIN=$WANT_DOMAIN   (the names of previews)"
          case "$EXTRA" in
            *"--preview-dns=$TS_IP:"*) ;;
            *"--preview-dns="*) lines="$lines
  SAFEPIT_EXTRA_ARGS: change it to $WANT_DNS" ;;
            *) [ -z "$WANT_DNS" ] || lines="$lines
  SAFEPIT_EXTRA_ARGS: add $WANT_DNS" ;;
          esac
          ;;
      esac
    fi
    [ -n "$lines" ] || return 0
    log ""
    log "Your configuration was kept, so this is not applied yet. Set it in"
    log "$ENVFILE, then run: systemctl restart safepit-server (it ends the sandboxes that run)$lines"
  }

  # What is left to do for the names of previews, if they don't resolve yet.
  preview_step() {
    if [ "$DOMAIN" = "$TS_NAME" ]; then
      log "          (your devices need Tailscale 1.96 or newer for these names)"
      return 0
    fi
    case " $EXTRA " in
      *" --preview-dns=$TS_IP:"*) ;;
      *) return 0 ;;
    esac
    ! preview_resolves "$DOMAIN" || return 0
    log "  One step is left for these names, once for all your devices. Open"
    log "  https://login.tailscale.com/admin/dns and choose Add nameserver, Custom:"
    log "    nameserver          $TS_IP"
    log "    restrict to domain  safepit.$DOMAIN"
    log "  This server answers for them, and only inside your tailnet"
  }

  # ssh_address: the address of this server that the SSH session of the user came
  # to, or nothing. sudo drops the variable, so the processes above have it.
  ssh_address() {
    conn=${SSH_CONNECTION:-}
    pid=$$
    n=0
    while [ -z "$conn" ] && [ "$pid" -gt 1 ] && [ "$n" -lt 15 ]; do
      conn=$(tr '\0' '\n' 2>/dev/null < "$ROOT/proc/$pid/environ" | sed -n 's/^SSH_CONNECTION=//p' | head -n 1) || conn=""
      pid=$(awk '/^PPid:/ {print $2}' "$ROOT/proc/$pid/status" 2>/dev/null) || pid=1
      pid=${pid:-1}
      n=$((n + 1))
    done
    conn=${conn#* }
    conn=${conn#* }
    conn=${conn%% *}
    case "$conn" in
      *[!0-9a-fA-F.:]*) ;;
      *) printf '%s' "$conn" ;;
    esac
  }

  summary() {
    url="http://localhost:$PORT"
    host=""
    if [ "$TAILSCALE" -eq 1 ]; then
      url="http://$TS_NAME:$PORT"
      host=$TS_NAME
    elif [ "$KEEP_ENV" -eq 1 ]; then
      # Set up for a tailnet by an earlier run.
      url=$PUBLIC_URL
      case "$url" in
        http://*.ts.net:*|http://100.*)
          host=${url#http://}
          host=${host%%[:/]*}
          ;;
      esac
    fi
    [ -n "$host" ] || host=$(ssh_address)
    [ -n "$host" ] || host=$(uname -n)
    user=${SUDO_USER:-root}
    ssh_host="$user@$host"
    sudo=""
    [ "$user" = root ] || sudo="sudo "
    step "Safepit is ready"
    log ""
    log "1. On your computer (macOS or Linux), once:"
    log ""
    if [ -n "$TAG" ]; then
      log "   curl -fsSL $REPO/releases/download/$TAG/install-cli.sh | sh -s -- --server $ssh_host"
    else
      log "   sp connect $ssh_host     # with the sp of this build"
    fi
    log ""
    log "   $ssh_host is how you log in here with ssh; if you use another name, put that"
    log ""
    if [ -e "$(template_path coding-agent)" ]; then
      log "2. A sandbox with Claude Code, Codex and SSH for your editor:"
      log ""
      log "   sp code"
    else
      log "2. A sandbox:"
      log ""
      log "   id=\$(sp create) && sp exec \"\$id\" -- uname -a; sp rm \"\$id\""
      log ""
      log "   For coding agents and editors, run this script again with --coding-agent"
    fi
    log ""
    log "Details"
    log "URL       $url"
    log "MCP       $url/mcp"
    log "runtime   $RUNTIME"
    case "$EGRESS" in
      "") log "internet  none by default; per sandbox: sp create --preset coding, or --allow HOSTS" ;;
      '*') log "internet  every public host, for each sandbox that names none itself" ;;
      *) log "internet  $EGRESS" ;;
    esac
    log "          the default is SAFEPIT_EGRESS_ALLOW in $ENVFILE"
    log "API key   $KEYFILE (root only; it is not printed here or in the journal)"
    log "          without sp connect: ssh $ssh_host ${sudo}cat $KEYFILE | sp login --url $url"
    case "$DOMAIN" in
      localhost)
        log "Previews  http://<port>-<id>.safepit.localhost:$PORT on your computer, while this runs there:"
        log "          ssh -N -L $PORT:127.0.0.1:$PORT $ssh_host"
        ;;
      *)
        log "Previews  http://<port>-<id>.safepit.$DOMAIN:$PORT"
        [ "$TAILSCALE" -eq 0 ] || preview_step
        ;;
    esac
    if volume_names && [ -f "$UNITDIR/$MOUNT_UNIT" ]; then
      log "Data      $WHERE is the XFS volume $IMAGE_PATH (docs/INSTALL.md, \"Data volume\")"
    fi
    log "Back up   $DATADIR and $ETCDIR, as secrets: they hold the keys and the data"
    log "          of your sandboxes. The templates, vmlinux and selfhost directories can be left out"
    log "Remove    selfhost.sh --uninstall (data stays)"
  }

  # --- run -------------------------------------------------------------

  parse_args "$@"
  HERE=""
  SELF=""
  case "$0" in
    */*) [ ! -f "$0" ] || SELF=$0 ;;
    *) [ ! -f "./$0" ] || SELF="./$0" ;;
  esac
  # "sh -s" from a pipe leaves the name of the shell, which can be a file too.
  case "${SELF##*/}" in
    *.sh) HERE=$(cd "$(dirname "$SELF")" && pwd) ;;
    *) SELF="" ;;
  esac
  if [ -n "$TS_KEYFILE" ]; then
    case "$TS_KEYFILE" in
      /*) ;;
      *) TS_KEYFILE="$(pwd)/$TS_KEYFILE" ;;
    esac
  fi

  check_platform
  [ "$UNINSTALL" -eq 1 ] || find_source

  if [ "$(id -u)" -ne 0 ]; then
    [ -n "$SELF" ] || die "this needs root: end the line with '| sudo sh' instead of '| sh'"
    command -v sudo >/dev/null 2>&1 || die "this needs root, and sudo is not installed; run it as root"
    log "continuing as root with sudo"
    # No secret is in the arguments. The last --from counts.
    trap - EXIT
    if [ -n "$FROM" ]; then
      exec sudo sh "$SELF" "$@" --from "$FROM"
    fi
    exec sudo sh "$SELF" "$@"
  fi

  if [ "$UNINSTALL" -eq 1 ]; then
    uninstall
    exit 0
  fi
  if [ -n "$TS_KEYFILE" ]; then
    [ -s "$TS_KEYFILE" ] || die "--tailscale-auth-key-file: the file is missing or empty"
  fi

  open_terminal

  step "Checking this server"
  TS_ON=""
  [ "$TAILSCALE" -eq 0 ] || TS_ON=1
  read_config
  choose_runtime
  ensure_volume

  # With their modes from the start, as install.sh makes them.
  if [ ! -d "$DATADIR" ]; then
    mkdir -p "$(dirname "$DATADIR")"
    mkdir -m 0700 "$DATADIR"
  fi
  [ -d "$STATE" ] || mkdir -m 0700 "$STATE"
  if command -v flock >/dev/null 2>&1; then
    exec 9> "$STATE/lock"
    flock -n 9 || die "another run of this script is still going"
  fi
  STAGE="$STATE/staging"
  # What a run that was killed left behind.
  rm -rf "$STAGE" "$BINDIR/.firecracker.selfhost" "$BINDIR/.jailer.selfhost" \
    "$BINDIR/.runsc.selfhost" "$BINDIR/.gvisor-bin.selfhost" "$LIBDIR"/.*.selfhost
  mkdir -m 0700 "$STAGE"

  stage_bundle
  offer_agent
  offer_tailscale
  CHANGES=""
  plan_runtime
  want_runtime=$want
  plan_kernel
  plan_templates
  plan_service
  plan_env
  [ -z "$CHANGES" ] || check_disk
  check_port
  allow_restart

  if [ "$TAILSCALE" -eq 1 ]; then
    ts_login
    ts_serve_state
    [ "$TS_SERVE" != taken ] ||
      die "'tailscale serve' uses port $PORT for something else (tailscale serve status); choose another with --port"
    WANT_URL="http://$TS_NAME:$PORT"
    choose_previews
  else
    WANT_URL="http://localhost:$PORT"
    WANT_DOMAIN=localhost
    WANT_DNS=""
  fi
  if [ "$KEEP_ENV" -eq 0 ]; then
    PUBLIC_URL=$WANT_URL
    DOMAIN=$WANT_DOMAIN
    EXTRA=$WANT_DNS
  fi

  take_over_runtime
  if [ -n "$CHANGES" ] || [ "$NEW_ENV" -eq 1 ] || ! is_active; then
    step "Preparing"
    for f in "safepit-linux-$ARCH" install.sh "$UNIT" 'safepit-gateway@.service'; do
      take_file "$f"
    done
    prepare_runtime
    prepare_kernel
    prepare_templates

    step "Installing"
    if [ "$HANDOVER" -eq 1 ]; then
      write_env
      update_env
      hand_over
      apply_assets
      ensure_key
      cp "$BUNDLE/install.sh" "$STATE/install.sh" # for --uninstall
      log "installed $("$BINDIR/sp" version); $UNIT went on"
    else
      if is_active; then
        if [ "$IDLE" -eq 1 ]; then
          # The downloads took a while.
          count_running
          [ "$RUNNING" = 0 ] ||
            die "a sandbox was started in the meantime, and a restart of $UNIT would end it. Nothing was changed; run again with --restart when it suits you"
          log "stopping $UNIT"
        else
          log "stopping $UNIT; the sandboxes that run end here"
        fi
        STOPPED=1
        systemctl stop "$UNIT"
      fi
      apply_runtime
      apply_assets
      write_env
      update_env
      # The binary first, for the key; then the service.
      run_installer
      ensure_key
      run_installer --server
      STOPPED=0
      cp "$BUNDLE/install.sh" "$STATE/install.sh" # for --uninstall
      log "installed $("$BINDIR/sp" version) and started $UNIT"
    fi
  else
    log "everything is up to date"
    ensure_key
  fi

  prove
  serve_tailnet
  summary
  report_kept
}

if true; then main "$@"; fi
