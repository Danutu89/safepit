#!/bin/sh
# Safepit installer for Linux servers.
#
# Usage:
#   SAFEPIT_DOWNLOAD_URL=https://... sh install.sh             # binary only
#   SAFEPIT_DOWNLOAD_URL=https://... sh install.sh --server    # + safepit-server.service
#   SAFEPIT_DOWNLOAD_URL=https://... SAFEPIT_JOIN_TOKEN=... \
#       sh install.sh --join https://safepit.example.com       # + safepit-node.service
#   sh install.sh --uninstall                              # binary + units, data kept
#
# Options:
#   --server                  install the binary and the single-VPS server unit
#   --join <url>              install the binary and the node unit (sp join)
#   --join-token-file <path>  read the join token from a file (or SAFEPIT_JOIN_TOKEN)
#   --uninstall               remove the binary and units; keep config and data
#   -h, --help                show this help
#
# Environment:
#   SAFEPIT_DOWNLOAD_URL          base URL of the release directory (mandatory for
#                             install/upgrade; https only, http only loopback)
#   SAFEPIT_JOIN_TOKEN            join token for --join (never on the command line)
#   SAFEPIT_JOIN_TOKEN_FILE       file holding the join token for --join
#   SAFEPIT_INSTALL_ROOT          test-only prefix (default /): binary, units, env
#                             files and data directories are placed under it
#
# The whole body is a function called on the last line, so a truncated
# download executes nothing.

main() {
  set -eu
  # The caller's umask must not decide who can write /usr/local/bin.
  umask 022

  MODE=""
  JOIN_URL=""
  TOKEN_FILE="${SAFEPIT_JOIN_TOKEN_FILE:-}"
  ROOT="${SAFEPIT_INSTALL_ROOT:-}"
  SUDO=""
  NEED_ROOT=""
  TMP=""
  STAGED=""

  cleanup() {
    if [ -n "$STAGED" ]; then
      privileged rm -f "$STAGED" || true
    fi
    if [ -n "$TMP" ] && [ -d "$TMP" ]; then
      rm -rf "$TMP"
    fi
  }
  # A signal must end the run: a trap that only cleans up would let the
  # script go on without its temporary directory.
  trap cleanup EXIT
  trap 'exit 129' HUP
  trap 'exit 130' INT
  trap 'exit 141' PIPE
  trap 'exit 143' TERM

  log() { printf '%s\n' "$*"; }
  err() { printf 'error: %s\n' "$*" >&2; }
  die() { err "$*"; exit 1; }

  usage() {
    cat <<'EOF'
Safepit installer

Usage:
  SAFEPIT_DOWNLOAD_URL=https://... sh install.sh [--server]
  SAFEPIT_DOWNLOAD_URL=https://... SAFEPIT_JOIN_TOKEN=... sh install.sh --join <url>
  SAFEPIT_DOWNLOAD_URL=https://... SAFEPIT_JOIN_TOKEN_FILE=file sh install.sh --join <url>
  sh install.sh --uninstall

Modes:
  (default)                 install/upgrade the Safepit binary only
  --server                  also install, enable and start safepit-server.service
  --join <url>              also install, enable and start safepit-node.service
  --join-token-file <path>  join token file for --join (or SAFEPIT_JOIN_TOKEN)
  --uninstall               remove the binary and systemd units; keep data
  -h, --help                this help

Environment:
  SAFEPIT_DOWNLOAD_URL   base URL of the release directory (required; https, or
                         file:///absolute/path for one on this machine)
  SAFEPIT_JOIN_TOKEN     join token for --join (never passed on the command line)
  SAFEPIT_JOIN_TOKEN_FILE file with the join token for --join
  SAFEPIT_INSTALL_ROOT   test-only prefix (default /)

Re-running install.sh upgrades the binary in place and keeps /etc/safepit/*.env.
EOF
  }

  while [ "$#" -gt 0 ]; do
    case "$1" in
      --server)
        [ -z "$MODE" ] || die "choose only one of --server, --join, --uninstall"
        MODE=server
        shift
        ;;
      --join)
        [ -z "$MODE" ] || die "choose only one of --server, --join, --uninstall"
        [ "$#" -ge 2 ] || die "--join needs a gateway URL"
        MODE='join'
        JOIN_URL=$2
        shift 2
        ;;
      --join-token-file)
        [ "$#" -ge 2 ] || die "--join-token-file needs a path"
        TOKEN_FILE=$2
        shift 2
        ;;
      --uninstall)
        [ -z "$MODE" ] || die "choose only one of --server, --join, --uninstall"
        MODE=uninstall
        shift
        ;;
      -h|--help)
        usage
        exit 0
        ;;
      *)
        # Not the value: it may be a token given the wrong way.
        case "$1" in
          -*=*) die "unknown argument: ${1%%=*} (see --help)" ;;
          -*) die "unknown argument: $1 (see --help)" ;;
          *) die "unknown argument after the options (see --help)" ;;
        esac
        ;;
    esac
  done
  if [ -z "$MODE" ]; then
    MODE=install
  fi
  if [ "$MODE" != "join" ] && [ -n "$TOKEN_FILE" ]; then
    die "--join-token-file is only valid with --join"
  fi

  case "$ROOT" in
    ""|"/") ROOT="" ;;
    *) ROOT="${ROOT%/}" ;;
  esac
  BINDIR="$ROOT/usr/local/bin"
  UNITDIR="$ROOT/etc/systemd/system"
  ETCDIR="$ROOT/etc/safepit"
  SYSTEMD_RUN="$ROOT/run/systemd/system"
  DATADIR="$ROOT/var/lib/safepit"
  NODEDATADIR="$ROOT/var/lib/safepit-node"

  # --- helpers ---------------------------------------------------------

  dir_needs_sudo() {
    [ "$(id -u)" -eq 0 ] && return 1
    d=$1
    while [ ! -e "$d" ]; do
      parent=$(dirname "$d")
      [ "$parent" = "$d" ] && break
      d=$parent
    done
    [ -w "$d" ] && return 1
    return 0
  }

  add_need() {
    if [ -z "$NEED_ROOT" ]; then
      NEED_ROOT=$1
    else
      NEED_ROOT="$NEED_ROOT; $1"
    fi
  }

  privileged() {
    if [ -n "$SUDO" ]; then
      sudo "$@"
    else
      "$@"
    fi
  }

  # is_loopback <host[:port]>. The port must be a number: "localhost:x@host"
  # is a user name and password for another host.
  is_loopback() {
    for h in 127.0.0.1 localhost '[::1]'; do
      [ "$1" != "$h" ] || return 0
      case "$1" in
        "$h":*)
          case "${1#"$h":}" in
            ''|*[!0-9]*) return 1 ;;
          esac
          return 0
          ;;
      esac
    done
    return 1
  }

  check_url() {
    what=$1
    url=$2
    case "$url" in
      https://?*) ;;
      http://*)
        host=${url#http://}
        is_loopback "${host%%[/?#]*}" ||
          die "$what must use https:// (plain http is only accepted for loopback tests)"
        ;;
      *)
        die "$what must start with https://"
        ;;
    esac
    case "$url" in
      *" "*|*"	"*)
        die "$what must not contain whitespace"
        ;;
    esac
    case "$url" in
      *'
'*)
        die "$what must not contain a newline"
        ;;
    esac
    # The join URL is written to node.env, where systemd gives quotes and
    # backslashes a meaning of their own.
    # tr, not a case pattern: busybox ash reads escapes inside [...] its own
    # way and let quotes through.
    if [ -n "$(printf '%s' "$url" | LC_ALL=C tr -d 'A-Za-z0-9._~:/?#@&=+,;%!*()[]-')" ]; then
      die "$what contains characters that do not belong in a URL"
    fi
  }

  # shown_url <url>: the URL without what may be a secret in it, for messages.
  shown_url() {
    u=${1%%[?#]*}
    case "${1#"$u"}" in
      *@*) u="${1%%://*}://***" ;; # a password with a ? in it, or a query
    esac
    case "$u" in
      *@*) u="${u%%://*}://***@${u##*@}" ;;
    esac
    printf '%s' "$u"
  }

  # Downloads stay on https to the end: a redirect to plain http would let
  # the network replace the binary and SHA256SUMS together. Only the loopback
  # test URLs accepted by check_url start on http, and they may not redirect
  # to http either.
  fetch() {
    url=$1
    out=$2
    case "$url" in
      file://*)
        # Not curl's own file://: it would decode %xx, and a machine without
        # curl can install from a directory too.
        [ -f "${url#file://}" ] && [ -r "${url#file://}" ] || return 1
        cp "${url#file://}" "$out" || return 1
        return 0
        ;;
    esac
    if command -v curl >/dev/null 2>&1; then
      case "$url" in
        https://*) proto='=https' ;;
        *) proto='=http,https' ;;
      esac
      curl -fsSL --proto "$proto" --proto-redir '=https' -o "$out" "$url" || return 1
    elif command -v wget >/dev/null 2>&1; then
      # wget cannot limit redirects to https, so it follows none. busybox wget
      # follows them silently and may not verify certificates: not used.
      if ! wget --help 2>&1 | grep -q -e --max-redirect; then
        die "this wget cannot refuse redirects to plain http; install curl and re-run"
      fi
      wget -q --max-redirect=0 -O "$out" "$url" ||
        { err "wget failed (redirects are not followed with wget; curl follows https ones)"; return 1; }
    else
      die "need curl or wget to download files"
    fi
  }

  sha256_of() {
    f=$1
    if command -v sha256sum >/dev/null 2>&1; then
      sha256sum "$f" | awk '{print $1}'
    elif command -v shasum >/dev/null 2>&1; then
      shasum -a 256 "$f" | awk '{print $1}'
    elif command -v openssl >/dev/null 2>&1; then
      openssl dgst -sha256 "$f" | awk '{print $NF}'
    else
      die "need sha256sum, shasum or openssl to verify downloads"
    fi
  }

  expected_sha() {
    name=$1
    sums=$2
    awk -v n="$name" '{ f=$2; sub(/^\*/, "", f); if (f == n) { print $1; exit } }' "$sums"
  }

  verify_file() {
    name=$1
    file=$2
    want=$(expected_sha "$name" "$TMP/SHA256SUMS")
    [ -n "$want" ] || die "SHA256SUMS has no entry for $name"
    got=$(sha256_of "$file")
    if [ "$got" != "$want" ]; then
      die "checksum mismatch for $name: expected $want, got $got; nothing was installed or changed"
    fi
  }

  systemd_available() {
    [ -d "$SYSTEMD_RUN" ] && command -v systemctl >/dev/null 2>&1
  }

  # Units of ours that run now, one per line. Asked as root: without a bus
  # systemctl answers nobody else.
  running_units() {
    systemd_available || return 0
    for u in safepit-server.service safepit-node.service; do
      if privileged systemctl is-active --quiet "$u" 2>/dev/null; then
        printf '%s\n' "$u"
      fi
    done
    privileged systemctl list-units --plain --no-legend --state=active 'safepit-gateway@*.service' 2>/dev/null |
      awk '{print $1}'
  }

  # A running service keeps the old binary until it is restarted, and
  # restarting a server or node ends its sandboxes: the operator picks when.
  report_running() {
    [ -n "$RUNNING" ] || return 0
    log ""
    for u in $RUNNING; do
      log "note: $u still runs the previous version; to switch without a restart: sudo sp server upgrade, or: systemctl restart $u"
    done
    log "note: restarting safepit-server or safepit-node ends the sandboxes running there; restart gateway replicas one at a time"
  }

  is_running() {
    case "
$RUNNING
" in
      *"
$1
"*) return 0 ;;
    esac
    return 1
  }

  # start_unit <unit> <env file>
  start_unit() {
    if is_running "$1"; then
      privileged systemctl enable "$1"
      log "$1 was already running and was not restarted"
      return 0
    fi
    if privileged systemctl enable --now "$1" && stays_up "$1"; then
      log "enabled and started $1 (edit $2, then systemctl restart ${1%.service})"
      return 0
    fi
    err "$1 does not stay up; systemd keeps retrying. See: journalctl -u $1 -n 50"
    if [ "$DOCTOR_OK" -eq 0 ]; then
      err "sp doctor found no production runtime above, and Safepit refuses to start without one: install Firecracker with its jailer (needs /dev/kvm) or gVisor (runsc)."
      err "SAFEPIT_RUNTIME=local in $2 runs sandboxes without isolation: development machines only."
    fi
    if [ "$1" = "safepit-node.service" ]; then
      err "Check SAFEPIT_GATEWAY_URL and SAFEPIT_JOIN_TOKEN in $2: the node exits when the gateway cannot be reached or refuses the token."
    fi
    exit 1
  }

  # "enable --now" succeeds even if the process exits a moment later. The
  # units restart after 2 s, so three looks a second apart see the gap.
  stays_up() {
    for _ in 1 2 3; do
      sleep 1
      privileged systemctl is-active --quiet "$1" || return 1
    done
  }

  ensure_dir() {
    d=$1
    mode=$2
    if [ ! -d "$d" ]; then
      # With its mode from the start: stopped before a chmod, it would stay
      # open, since the next run leaves an existing directory as it is.
      privileged mkdir -p "$(dirname "$d")"
      privileged mkdir -m "$mode" "$d"
    fi
  }

  # The data directory holds the database, cluster-secret, node-token and the
  # sandbox disks: no access for other users of the machine.
  ensure_data_dir() {
    d=$1
    if [ -d "$d" ]; then
      case "$(ls -ld "$d")" in
        d??????---*) return 0 ;;
      esac
      privileged chmod 0700 "$d"
      log "note: $d was open to other users of this machine; set to 0700"
      return 0
    fi
    privileged mkdir -p "$(dirname "$d")"
    privileged mkdir -m 0700 "$d"
  }

  # /etc/safepit is 0700 root: for a user who installs through sudo a plain
  # [ -f ] says "missing" about env files that exist, and they would be
  # overwritten with the defaults. Ask as root when the directory is closed.
  env_exists() {
    if [ -f "$1" ]; then
      return 0
    fi
    if [ ! -d "$ETCDIR" ] || [ -x "$ETCDIR" ]; then
      return 1
    fi
    command -v sudo >/dev/null 2>&1 ||
      die "cannot look into $ETCDIR and sudo is not installed; run as root"
    # Two steps: a sudo that fails must not read as "the file is missing".
    sudo true || die "sudo failed; cannot check for an existing $1"
    sudo test -f "$1"
  }

  install_env_once() {
    dst=$1
    content=$2
    if env_exists "$dst"; then
      log "keeping existing configuration $dst"
      return 0
    fi
    # cp gives the new file the mode of its source, so the source is 0600
    # before it has any content and the copy is never readable by others.
    (umask 077 && printf '%s' "$content" > "$TMP/env.content")
    STAGED="$dst.tmp.$$"
    privileged cp "$TMP/env.content" "$STAGED"
    privileged chmod 0600 "$STAGED"
    privileged mv -f "$STAGED" "$dst"
    STAGED=""
    log "wrote configuration $dst (0600)"
  }

  server_env_content() {
    cat <<'EOF'
# sp server configuration, read by safepit-server.service (mode 0600).
# Edit and restart: systemctl restart safepit-server
SAFEPIT_DATA_DIR=/var/lib/safepit
SAFEPIT_LISTEN=:8080
SAFEPIT_PUBLIC_URL=http://localhost:8080
SAFEPIT_DOMAIN=localhost
SAFEPIT_RUNTIME=auto
# On Linux, Firecracker needs its jailer (same release archive) and root. Without
# it a guest that breaks out of its VM has root on this host; to accept that:
# SAFEPIT_NO_JAILER=1
SAFEPIT_EGRESS_ALLOW=
SAFEPIT_STORE=
# For Postgres: SAFEPIT_STORE=postgres here and the DSN in SAFEPIT_DATABASE_URL below.
# SAFEPIT_STORE=postgres
SAFEPIT_SNAPSHOTS=
# More "sp server" flags, split on spaces. Certificate files:
#   SAFEPIT_EXTRA_ARGS=--tls=files --tls-cert=/etc/safepit/api.crt --tls-key=/etc/safepit/api.key
# Let's Encrypt (listens on :443 and :80; set SAFEPIT_DOMAIN, and SAFEPIT_PUBLIC_URL
# empty or https://<api host>):
#   SAFEPIT_EXTRA_ARGS=--tls=acme --acme-email=you@example.com
SAFEPIT_EXTRA_ARGS=
# Secrets belong in this 0600 file, never on the command line:
# SAFEPIT_JOIN_TOKEN=
# SAFEPIT_PREVIEW_SECRET=
# SAFEPIT_DATABASE_URL=
# SAFEPIT_CLUSTER_SECRET=
EOF
  }

  gateway_env_content() {
    cat <<'EOF'
# Safepit gateway configuration, read by safepit-gateway@.service (mode 0600).
# Start HA replicas with: systemctl enable --now safepit-gateway@1 safepit-gateway@2
SAFEPIT_DATA_DIR=/var/lib/safepit
SAFEPIT_LISTEN=:8080
SAFEPIT_PUBLIC_URL=http://localhost:8080
SAFEPIT_DOMAIN=localhost
SAFEPIT_STORE=
# For Postgres: SAFEPIT_STORE=postgres here and the DSN in SAFEPIT_DATABASE_URL below.
# SAFEPIT_STORE=postgres
SAFEPIT_SNAPSHOTS=
SAFEPIT_EGRESS_ALLOW=
# More "sp server" flags, split on spaces. Certificate files:
#   SAFEPIT_EXTRA_ARGS=--tls=files --tls-cert=/etc/safepit/api.crt --tls-key=/etc/safepit/api.key
# Let's Encrypt (listens on :443 and :80; set SAFEPIT_DOMAIN, and SAFEPIT_PUBLIC_URL
# empty or https://<api host>):
#   SAFEPIT_EXTRA_ARGS=--tls=acme --acme-email=you@example.com
SAFEPIT_EXTRA_ARGS=
# Secrets belong in this 0600 file, never on the command line:
# SAFEPIT_DATABASE_URL=
# SAFEPIT_PREVIEW_SECRET=
# SAFEPIT_CLUSTER_SECRET=
# SAFEPIT_JOIN_TOKEN=
EOF
  }

  install_unit() {
    unit=$1
    fetch "$BASE/$unit" "$TMP/$unit" || die "failed to download $SHOWN/$unit"
    verify_file "$unit" "$TMP/$unit"
    STAGED="$UNITDIR/$unit.tmp.$$"
    privileged cp "$TMP/$unit" "$STAGED"
    privileged chmod 0644 "$STAGED"
    privileged mv -f "$STAGED" "$UNITDIR/$unit"
    STAGED=""
    log "installed unit $UNITDIR/$unit"
  }

  # env_value <file> <name>: the value systemd reads for name, or nothing.
  env_value() {
    privileged sed -n "s/^$2=//p" "$1" 2>/dev/null | tail -n 1 |
      sed -e 's/^"\(.*\)"$/\1/' -e "s/^'\(.*\)'\$/\1/"
  }

  # run_doctor <env file> <default data directory>: check what the service
  # will use, as the user it runs as.
  DOCTOR_OK=1
  run_doctor() {
    ddir=$(env_value "$1" SAFEPIT_DATA_DIR)
    if [ -n "$ddir" ]; then
      ddir="$ROOT$ddir"
    else
      ddir=$2
    fi
    rt=$(env_value "$1" SAFEPIT_RUNTIME)
    # Values that Safepit reads as true, and the flag itself.
    nojail=""
    case "$(env_value "$1" SAFEPIT_NO_JAILER)" in
      1 | t | T | true | TRUE | True) nojail=" --no-jailer" ;;
    esac
    case " $(env_value "$1" SAFEPIT_EXTRA_ARGS) " in
      *" --no-jailer "*) nojail=" --no-jailer" ;;
    esac
    log ""
    log "--- sp doctor --data-dir $ddir --runtime ${rt:-auto}$nojail ---"
    if privileged "$BINDIR/sp" doctor --data-dir "$ddir" --runtime "${rt:-auto}" ${nojail:+"--no-jailer"}; then
      :
    else
      rc=$?
      [ "$rt" = "local" ] || DOCTOR_OK=0
      log "note: sp doctor reported issues (exit $rc)"
    fi
  }

  # --- uninstall -------------------------------------------------------

  if [ "$MODE" = "uninstall" ]; then
    have_sd=0
    if systemd_available; then
      have_sd=1
    fi
    if [ -e "$BINDIR/sp" ] && dir_needs_sudo "$BINDIR"; then
      add_need "remove $BINDIR/sp"
    fi
    if [ "$have_sd" -eq 1 ] && [ -d "$UNITDIR" ] && dir_needs_sudo "$UNITDIR"; then
      add_need "remove systemd units from $UNITDIR"
    fi
    if [ -n "$NEED_ROOT" ]; then
      if ! command -v sudo >/dev/null 2>&1; then
        die "need root privileges to $NEED_ROOT, but sudo is not installed; run as root"
      fi
      SUDO=1
      log "note: using sudo to $NEED_ROOT"
    fi
    if [ "$have_sd" -eq 1 ]; then
      # One at a time: with a unit that is not installed among them, systemctl
      # leaves the others running.
      for unit in safepit-server.service safepit-node.service; do
        privileged systemctl disable --now "$unit" >/dev/null 2>&1 || true
      done
      # "disable" takes no globs: stop the replicas by pattern, then disable
      # the template, which drops the links of all its instances.
      privileged systemctl stop 'safepit-gateway@*.service' >/dev/null 2>&1 || true
      privileged systemctl disable 'safepit-gateway@.service' >/dev/null 2>&1 || true
    fi
    # A stopped node leaves its Firecracker VMs running for its next start;
    # without one, nothing would ever stop them.
    if [ -x "$BINDIR/sp" ]; then
      for spec in "server.env:$DATADIR" "node.env:$NODEDATADIR"; do
        ddir=$(env_value "$ETCDIR/${spec%%:*}" SAFEPIT_DATA_DIR)
        if [ -n "$ddir" ]; then ddir="$ROOT$ddir"; else ddir=${spec#*:}; fi
        [ -d "$ddir" ] || continue
        privileged "$BINDIR/sp" node stop-sandboxes --data-dir "$ddir" ||
          err "could not stop the sandboxes left running in $ddir: stop the service, then run sp node stop-sandboxes --data-dir $ddir"
      done
    fi
    removed=0
    for unit in safepit-server.service safepit-node.service safepit-gateway@.service; do
      if [ -e "$UNITDIR/$unit" ]; then
        privileged rm -f "$UNITDIR/$unit"
        log "removed unit $UNITDIR/$unit"
        removed=1
      fi
    done
    if [ "$have_sd" -eq 1 ]; then
      privileged systemctl daemon-reload >/dev/null 2>&1 || true
    fi
    if [ -e "$BINDIR/sp" ]; then
      privileged rm -f "$BINDIR/sp"
      log "removed binary $BINDIR/sp"
    fi
    if [ "$removed" -eq 0 ] && [ ! -e "$BINDIR/sp" ]; then
      log "nothing installed at $BINDIR/sp or $UNITDIR"
    fi
    log "kept configuration in $ETCDIR (env files with any secrets)"
    log "kept data in $DATADIR (server/gateway) and $NODEDATADIR (node); data was not removed"
    exit 0
  fi

  # --- install/upgrade -------------------------------------------------

  if [ -z "${SAFEPIT_DOWNLOAD_URL:-}" ]; then
    err "SAFEPIT_DOWNLOAD_URL is not set"
    err "There is no public release location yet; set SAFEPIT_DOWNLOAD_URL to the base URL of the release directory (https)."
    exit 1
  fi
  BASE=$SAFEPIT_DOWNLOAD_URL
  while [ "${BASE%/}" != "$BASE" ]; do
    BASE=${BASE%/}
  done
  # A directory on this machine is for the release only: a gateway is a server.
  case "$BASE" in
    file:///?*) ;;
    file:*) die "SAFEPIT_DOWNLOAD_URL: a local release directory is file:// and an absolute path (file:///srv/safepit)" ;;
    *) check_url SAFEPIT_DOWNLOAD_URL "$BASE" ;;
  esac
  SHOWN=$(shown_url "$BASE")
  if [ "$MODE" = "join" ]; then
    check_url "--join <url>" "$JOIN_URL"
    # "sp join" refuses these too, but only once the service starts.
    case "$JOIN_URL" in
      *[@?#]*) die "--join <url> must not contain a user name, password, query or fragment" ;;
    esac
  fi

  # Read and validate the join token before touching the system. It comes
  # from the environment or a file, never from argv, and is never printed.
  JOIN_TOKEN=""
  if [ "$MODE" = "join" ] && ! env_exists "$ETCDIR/node.env"; then
    if [ -n "$TOKEN_FILE" ]; then
      [ -f "$TOKEN_FILE" ] || die "join token file not found: $TOKEN_FILE"
      if [ ! -r "$TOKEN_FILE" ]; then
        die "join token file is not readable: $TOKEN_FILE"
      fi
      JOIN_TOKEN=$(tr -d '\r\n' < "$TOKEN_FILE")
    else
      JOIN_TOKEN="${SAFEPIT_JOIN_TOKEN:-}"
      JOIN_TOKEN=$(printf '%s' "$JOIN_TOKEN" | tr -d '\r\n')
    fi
    if [ -z "$JOIN_TOKEN" ]; then
      die "--join needs a join token: set SAFEPIT_JOIN_TOKEN or pass --join-token-file PATH (never on the command line)"
    fi
    case "$JOIN_TOKEN" in
      *[!A-Za-z0-9._~+/=-]*)
        die "the join token contains whitespace or unsupported characters"
        ;;
    esac
    unset SAFEPIT_JOIN_TOKEN SAFEPIT_JOIN_TOKEN_FILE 2>/dev/null || true
  fi

  os=$(uname -s 2>/dev/null || printf 'unknown')
  case "$os" in
    Linux) ;;
    *)
      die "unsupported OS '$os': this installer supports Linux servers only"
      ;;
  esac
  machine=$(uname -m 2>/dev/null || printf 'unknown')
  case "$machine" in
    x86_64|amd64) ARCH=amd64 ;;
    aarch64|arm64) ARCH=arm64 ;;
    *)
      die "unsupported architecture '$machine' (want x86_64/amd64 or aarch64/arm64)"
      ;;
  esac
  BIN_NAME="safepit-linux-$ARCH"

  TMPBASE="${TMPDIR:-/tmp}"
  TMPBASE="${TMPBASE%/}"
  TMP=$(mktemp -d "$TMPBASE/safepit-install.XXXXXX") || die "cannot create a temporary directory"

  log "downloading Safepit $ARCH from $SHOWN"
  fetch "$BASE/$BIN_NAME" "$TMP/$BIN_NAME" || die "failed to download $SHOWN/$BIN_NAME"
  fetch "$BASE/SHA256SUMS" "$TMP/SHA256SUMS" || die "failed to download $SHOWN/SHA256SUMS"
  verify_file "$BIN_NAME" "$TMP/$BIN_NAME"

  # Decide what needs sudo before touching anything.
  if dir_needs_sudo "$BINDIR"; then
    add_need "install the binary to $BINDIR"
  fi
  SERVICE=0
  if [ "$MODE" = "server" ] || [ "$MODE" = "join" ]; then
    SERVICE=1
    if systemd_available; then
      if dir_needs_sudo "$UNITDIR"; then
        add_need "install systemd units in $UNITDIR"
      fi
      if dir_needs_sudo "$ETCDIR"; then
        add_need "write configuration in $ETCDIR"
      fi
      if [ "$MODE" = "server" ]; then
        if dir_needs_sudo "$DATADIR"; then
          add_need "create the data directory $DATADIR"
        fi
      else
        if dir_needs_sudo "$NODEDATADIR"; then
          add_need "create the data directory $NODEDATADIR"
        fi
      fi
    fi
  fi
  if [ -n "$NEED_ROOT" ]; then
    if ! command -v sudo >/dev/null 2>&1; then
      die "need root privileges to $NEED_ROOT, but sudo is not installed; run as root"
    fi
    SUDO=1
    log "note: using sudo to $NEED_ROOT"
  fi

  # The binary is tried next to its final place: $TMP may be mounted noexec.
  privileged mkdir -p "$BINDIR"
  STAGED="$BINDIR/sp.tmp.$$"
  if ! privileged cp "$TMP/$BIN_NAME" "$STAGED" || ! privileged chmod 0755 "$STAGED"; then
    die "failed to write $STAGED"
  fi
  if ! "$STAGED" version > "$TMP/version.out" 2> "$TMP/version.err"; then
    if [ -s "$TMP/version.err" ]; then
      cat "$TMP/version.err" >&2
    fi
    die "the downloaded $BIN_NAME failed to run 'version'; the installed binary was not changed"
  fi
  RUNNING=$(running_units)
  privileged mv -f "$STAGED" "$BINDIR/sp" || die "failed to install $BINDIR/sp"
  STAGED=""
  log "installed $BINDIR/sp"
  "$BINDIR/sp" version || die "installed binary failed to run 'sp version'"

  if [ "$SERVICE" -eq 0 ]; then
    if [ -n "$(env_value "$ETCDIR/node.env" SAFEPIT_DATA_DIR)" ] &&
      [ -z "$(env_value "$ETCDIR/server.env" SAFEPIT_DATA_DIR)" ]; then
      run_doctor "$ETCDIR/node.env" "$NODEDATADIR"
    else
      run_doctor "$ETCDIR/server.env" "$DATADIR"
    fi
    report_running
    exit 0
  fi

  if ! systemd_available; then
    err "systemd is not available (no $SYSTEMD_RUN or no systemctl): no service was installed or started"
    err "the Safepit binary was installed at $BINDIR/sp; run it manually or use a systemd-based distribution"
    exit 1
  fi

  # --- service modes ---------------------------------------------------

  if [ "$MODE" = "server" ]; then
    ensure_dir "$UNITDIR" 0755
    ensure_dir "$ETCDIR" 0700
    install_env_once "$ETCDIR/server.env" "$(server_env_content)"
    install_env_once "$ETCDIR/gateway.env" "$(gateway_env_content)"
    ensure_data_dir "$DATADIR"
    install_unit safepit-server.service
    install_unit 'safepit-gateway@.service'
    privileged systemctl daemon-reload
    run_doctor "$ETCDIR/server.env" "$DATADIR"
    start_unit safepit-server.service "$ETCDIR/server.env"
    log "HA gateway template installed: enable safepit-gateway@N units after editing $ETCDIR/gateway.env"
    report_running
    exit 0
  fi

  if [ "$MODE" = "join" ]; then
    ensure_dir "$UNITDIR" 0755
    ensure_dir "$ETCDIR" 0700
    if ! env_exists "$ETCDIR/node.env"; then
      NODE_ENV="# sp node configuration, read by safepit-node.service (mode 0600).
# Contains the join token: keep this file 0600.
SAFEPIT_GATEWAY_URL=$JOIN_URL
SAFEPIT_JOIN_TOKEN=$JOIN_TOKEN
SAFEPIT_DATA_DIR=/var/lib/safepit-node
SAFEPIT_RUNTIME=auto
# On Linux, Firecracker needs its jailer (same release archive) and root. Without
# it a guest that breaks out of its VM has root on this host; to accept that:
# SAFEPIT_NO_JAILER=1
SAFEPIT_NODE_ID=
SAFEPIT_SNAPSHOTS=
# More \"sp join\" flags, split on spaces.
SAFEPIT_EXTRA_ARGS=
"
      JOIN_TOKEN=""
      install_env_once "$ETCDIR/node.env" "$NODE_ENV"
    else
      log "keeping existing configuration $ETCDIR/node.env"
      log "note: the URL and token given now were not written; to join another gateway edit SAFEPIT_GATEWAY_URL and SAFEPIT_JOIN_TOKEN there"
    fi
    ensure_data_dir "$NODEDATADIR"
    install_unit safepit-node.service
    privileged systemctl daemon-reload
    run_doctor "$ETCDIR/node.env" "$NODEDATADIR"
    start_unit safepit-node.service "$ETCDIR/node.env"
    report_running
    exit 0
  fi
}

if true; then main "$@"; fi
