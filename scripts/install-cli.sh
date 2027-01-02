#!/bin/sh
# Installs the Safepit CLI, sp, for the current user on macOS or Linux:
#
#   curl -fsSL https://github.com/Danutu89/safepit/releases/latest/download/install-cli.sh | sh
#
# or, for a given release, with "sh -s -- v0.2.0" at the end. With "sh -s --
# --server user@server" it also links sp to a server made by selfhost.sh. With
# "sh -s -- --url URL --mcp claude --check", and an API key in SAFEPIT_API_KEY of
# that sh, it also sets up a coding agent and starts it to try the MCP server.
#
# No root and no service: a server is installed by install.sh or selfhost.sh.
# See usage below and "The CLI on your computer" in docs/INSTALL.md.
#
# SAFEPIT_INSTALL_ROOT is a test-only prefix of the systemd units it looks for.
#
# The whole body is a function called on the last line, so a truncated
# download executes nothing.

main() {
  set -eu
  # The caller's umask must not decide who can write the binary.
  umask 022

  REPO=https://github.com/Danutu89/safepit

  # "make release" writes its tag here: the script of a release installs that
  # release. Empty: the latest one.
  RELEASE=""

  # The lines around what this script writes to a shell's startup file.
  MARK_START='# safepit start'
  MARK_END='# safepit end'

  WANT=""
  SERVER=""
  LOGIN=""
  MCP=""
  SANDBOX=""
  CHECK=0
  SKILLS=1
  EDIT_PATH=1
  UNINSTALL=0
  TMP=""
  STAGED=""
  RC_TMP=""

  log() { printf '%s\n' "$*"; }
  warn() { printf 'warning: %s\n' "$*" >&2; }
  err() { printf 'error: %s\n' "$*" >&2; }
  die() { err "$*"; exit 1; }

  cleanup() {
    [ -z "$STAGED" ] || rm -f "$STAGED"
    [ -z "$RC_TMP" ] || rm -f "$RC_TMP"
    [ -z "$TMP" ] || rm -rf "$TMP"
  }
  # A signal must end the run: a trap that only cleans up would let the
  # script go on without its temporary directory.
  trap cleanup EXIT
  trap 'exit 129' HUP
  trap 'exit 130' INT
  trap 'exit 141' PIPE
  trap 'exit 143' TERM

  usage() {
    cat <<'EOF'
Installs the Safepit CLI, sp, for the current user. Run it again to upgrade, or
use "sp upgrade".

Usage:
  URL=https://github.com/Danutu89/safepit/releases/latest/download/install-cli.sh
  curl -fsSL "$URL" | sh
  curl -fsSL "$URL" | sh -s -- [options] [version]

Arguments:
  version             a release, like v0.2.0 or v0.2.0-rc1, or "latest". Default:
                      the release this script came with, else the latest final one

Options:
  --server USER@HOST  then link sp to the server that selfhost.sh installed there
                      ("sp connect"): key and SSH, with the ssh you use for it
  --url URL           then log sp in to the server at URL with the API key in
                      SAFEPIT_API_KEY. A login to another server stays as it is
  --mcp AGENT         then add the MCP server of --url to a coding agent ("sp mcp
                      install"): claude, codex, cursor, vscode, opencode or gemini
  --sandbox ID        with --mcp: only this sandbox, with a token that opens nothing
                      else. Then no agent is taught to use sp, which can do more
  --check             with --mcp: at the end start that agent, and have it try the
                      MCP server ("sp mcp check")
  --no-skills         do not teach the coding agents on this computer to use sp
                      (by default "sp skills install" does: one file for each of
                      ~/.claude and ~/.agents, and never over one you changed)
  --no-modify-path    leave the startup file of your shell alone
  --uninstall         remove sp and the lines added to startup files, nothing else
  -h, --help          this help

Environment:
  SAFEPIT_API_KEY       the key for --url
  SAFEPIT_INSTALL       install to $SAFEPIT_INSTALL/bin (default: ~/.safepit)
  SAFEPIT_DOWNLOAD_URL  a release directory to use instead of GitHub: https, or
                        file:///absolute/path for one on this machine
EOF
  }

  # --- arguments -------------------------------------------------------

  while [ "$#" -gt 0 ]; do
    case "$1" in
      --server)
        [ "$#" -ge 2 ] || die "--server needs user@server, as for ssh"
        case "$2" in
          ""|-*|*[[:space:]]*) die "--server needs user@server, as for ssh" ;;
        esac
        SERVER=$2
        shift
        ;;
      --url)
        [ "$#" -ge 2 ] || die "--url needs the URL of a server"
        case "$2" in
          *[[:space:]]*) die "--url needs the URL of a server" ;;
          https://?*|http://?*) ;;
          *) die "--url needs the URL of a server, with https://" ;;
        esac
        LOGIN=$2
        shift
        ;;
      --mcp)
        [ "$#" -ge 2 ] || die "--mcp needs an agent: claude, codex, cursor, vscode, opencode or gemini"
        case "$2" in
          claude|codex|cursor|vscode|opencode|gemini) MCP=$2 ;;
          *) die "--mcp needs an agent: claude, codex, cursor, vscode, opencode or gemini" ;;
        esac
        shift
        ;;
      --sandbox)
        [ "$#" -ge 2 ] && [ -n "$2" ] && [ -z "$(printf '%s' "$2" | LC_ALL=C tr -d 'A-Za-z0-9_-')" ] ||
          die "--sandbox needs the id of a sandbox"
        case "$2" in
          -*) die "--sandbox needs the id of a sandbox" ;;
        esac
        SANDBOX=$2
        shift
        ;;
      --check) CHECK=1 ;;
      --no-skills) SKILLS=0 ;;
      --no-modify-path) EDIT_PATH=0 ;;
      --uninstall) UNINSTALL=1 ;;
      -h|--help) usage; exit 0 ;;
      # Not the value: it may be a secret meant for another command.
      -*=*) die "unknown argument: ${1%%=*} (see --help)" ;;
      -*) die "unknown argument: $1 (see --help)" ;;
      *)
        [ -z "$WANT" ] || die "give one version at most (see --help)"
        case "$1" in
          latest) WANT=latest ;;
          v[0-9]*) WANT=$1 ;;
          [0-9]*) WANT="v$1" ;;
          *) die "the version must look like v1.2.3 (see --help)" ;;
        esac
        # It becomes a part of a URL.
        [ -z "$(printf '%s' "$WANT" | LC_ALL=C tr -d 'A-Za-z0-9.-')" ] ||
          die "the version must look like v1.2.3 (see --help)"
        ;;
    esac
    shift
  done
  [ "$UNINSTALL" -eq 0 ] || [ -z "$SERVER$LOGIN" ] || die "--uninstall takes no --server and no --url"
  [ -z "$SERVER" ] || [ -z "$LOGIN" ] || die "give --server or --url, not both"
  [ -z "$MCP" ] || [ -n "$LOGIN" ] || die "--mcp needs the URL of the server in --url, and its API key in SAFEPIT_API_KEY"
  [ -n "$MCP" ] || [ -z "$SANDBOX" ] || die "--sandbox needs --mcp"
  [ -n "$MCP" ] || [ "$CHECK" -eq 0 ] || die "--check needs --mcp"
  [ -z "$LOGIN" ] || [ -n "${SAFEPIT_API_KEY:-}" ] || die "--url needs the API key in the variable SAFEPIT_API_KEY of this script"
  if [ -z "$WANT" ] && [ -z "${SAFEPIT_DOWNLOAD_URL:-}" ] && [ "$UNINSTALL" -eq 0 ]; then
    WANT=$RELEASE
  fi
  [ "$WANT" != latest ] || WANT=""

  HOME="${HOME:-}"
  case "$HOME" in
    /*) ;;
    *) die "HOME is not set to a directory" ;;
  esac
  PREFIX="${SAFEPIT_INSTALL:-$HOME/.safepit}"
  while [ "${PREFIX%/}" != "$PREFIX" ]; do
    PREFIX=${PREFIX%/}
  done
  case "$PREFIX" in
    /*) ;;
    *) die "SAFEPIT_INSTALL must be an absolute path" ;;
  esac
  BINDIR="$PREFIX/bin"
  BIN="$BINDIR/sp"
  # The path goes in double quotes in a startup file, and in PATH.
  case "$PREFIX" in
    *'
'*) die "the install path must not contain a newline" ;;
  esac
  [ -z "$(printf '%s' "$PREFIX" | LC_ALL=C tr -dc '"$`\\:')" ] ||
    die "the install path must not contain any of these: \" \$ \` \\ :"

  # --- the startup file of the shell -----------------------------------

  real_path() {
    p=$1
    n=0
    while [ -L "$p" ] && [ "$n" -lt 40 ]; do
      link=$(readlink "$p") || return 1
      case "$link" in
        /*) p=$link ;;
        *) p="$(dirname "$p")/$link" ;;
      esac
      n=$((n + 1))
    done
    printf '%s' "$p"
  }

  # blocks <keep> <file>: the lines of our blocks (keep=1), or all the others
  # (keep=0). It fails on a block without an end: what follows is the user's.
  blocks() {
    LC_ALL=C awk -v keep="$1" -v s="$MARK_START" -v e="$MARK_END" '
      !inside && $0 == s { inside = 1; if (keep) print; next }
      inside { if (keep) print; if ($0 == e) inside = 0; next }
      !keep { print }
      END { if (inside) exit 3 }' "$2"
  }

  # write_rc <file> <new content>. By rename, so that a full disk or a signal
  # cannot leave half of it. A link stays a link, and the mode is kept.
  write_rc() {
    real=$(real_path "$1") || return 1
    if [ -e "$real" ]; then
      [ -f "$real" ] && [ -w "$real" ] || return 1
      RC_TMP=$(mktemp "$real.XXXXXX" 2>/dev/null) || { RC_TMP=""; return 1; }
      cp -p "$real" "$RC_TMP" || return 1
    else
      mkdir -p "$(dirname "$real")" 2>/dev/null || return 1
      RC_TMP=$(mktemp "$real.XXXXXX" 2>/dev/null) || { RC_TMP=""; return 1; }
      chmod 0644 "$RC_TMP" || return 1
    fi
    cat "$2" > "$RC_TMP" && mv -f "$RC_TMP" "$real" || return 1
    RC_TMP=""
  }

  ZSHRC="${ZDOTDIR:-$HOME}/.zshrc"
  FISHRC="${XDG_CONFIG_HOME:-$HOME/.config}/fish/config.fish"

  # find_rc sets RC to the file that the user's shell reads in a new terminal,
  # and PATH_LINE to what puts sp in its PATH.
  find_rc() {
    case "$BINDIR" in
      "$HOME"/*) dir="\$HOME/${BINDIR#"$HOME"/}" ;;
      *) dir=$BINDIR ;;
    esac
    PATH_LINE="export PATH=\"$dir:\$PATH\""
    RC=""
    shell=${SHELL:-}
    case "${shell##*/}" in
      zsh) RC=$ZSHRC ;;
      fish)
        RC=$FISHRC
        PATH_LINE="set -gx PATH \"$dir\" \$PATH"
        ;;
      bash)
        RC="$HOME/.bashrc"
        # Terminals on macOS open login shells. bash reads the first of these
        # that exists: a new .bash_profile would hide the user's .profile.
        if [ "$OS" = darwin ]; then
          RC="$HOME/.bash_profile"
          for f in .bash_profile .bash_login .profile; do
            if [ -e "$HOME/$f" ]; then
              RC="$HOME/$f"
              break
            fi
          done
        fi
        ;;
    esac
  }

  setup_path() {
    find_rc
    case ":$PATH:" in
      *":$BINDIR:"*) return 0 ;;
    esac
    if [ "$EDIT_PATH" -eq 0 ] || [ -z "$RC" ]; then
      log ""
      log "$BINDIR is not in your PATH. Add this line to the startup file of your shell:"
      log "  $PATH_LINE"
      return 0
    fi
    printf '%s\n' "$MARK_START" "$PATH_LINE" "$MARK_END" > "$TMP/block"
    : > "$TMP/rc"
    if [ -e "$RC" ]; then
      if ! blocks 1 "$RC" > "$TMP/old" 2>/dev/null || ! blocks 0 "$RC" > "$TMP/rc" 2>/dev/null; then
        warn "$RC cannot be read, or has \"$MARK_START\" without \"$MARK_END\"; it was not changed. Add this line to it:"
        log "  $PATH_LINE"
        return 0
      fi
    fi
    if [ ! -e "$RC" ] || ! cmp -s "$TMP/old" "$TMP/block"; then
      cat "$TMP/block" >> "$TMP/rc"
      if ! write_rc "$RC" "$TMP/rc"; then
        warn "cannot write $RC; add this line to the startup file of your shell:"
        log "  $PATH_LINE"
        return 0
      fi
      log "added $BINDIR to PATH in $RC"
    fi
    NEW_TERMINAL=1
  }

  # The binary that a systemd unit of install.sh runs is not this script's: a
  # new one needs a restart, which ends sandboxes.
  refuse_server_binary() {
    for unit in "${SAFEPIT_INSTALL_ROOT:-}"/etc/systemd/system/safepit-*.service; do
      [ -f "$unit" ] || continue
      if grep -F "ExecStart=$BIN " "$unit" >/dev/null 2>&1; then
        die "$BIN is run by ${unit##*/}, a Safepit server: use install.sh or selfhost.sh for it"
      fi
    done
  }

  # --- platform --------------------------------------------------------

  machine=$(uname -m 2>/dev/null || printf 'unknown')
  case "$(uname -s 2>/dev/null || printf 'unknown')" in
    Darwin)
      OS=darwin
      # A shell under Rosetta says x86_64 on Apple silicon.
      if [ "$machine" = x86_64 ] && [ "$(sysctl -n sysctl.proc_translated 2>/dev/null || true)" = 1 ]; then
        machine=arm64
      fi
      ;;
    Linux) OS=linux ;;
    MINGW*|MSYS*|CYGWIN*|Windows*)
      die "sp has no Windows build: run this command inside WSL (https://learn.microsoft.com/windows/wsl/install)"
      ;;
    *) die "unsupported system '$(uname -s)': sp runs on macOS and Linux" ;;
  esac
  case "$machine" in
    x86_64|amd64) ARCH=amd64 ;;
    aarch64|arm64) ARCH=arm64 ;;
    *) die "unsupported architecture '$machine': sp runs on x86_64 and arm64" ;;
  esac
  NAME="safepit-$OS-$ARCH"

  TMPBASE="${TMPDIR:-/tmp}"
  TMP=$(mktemp -d "${TMPBASE%/}/safepit-cli.XXXXXX") || die "cannot create a temporary directory"

  # --- uninstall -------------------------------------------------------

  if [ "$UNINSTALL" -eq 1 ]; then
    [ -z "$WANT" ] || die "--uninstall takes no version"
    refuse_server_binary
    if [ -f "$BIN" ] || [ -L "$BIN" ]; then
      rm -f "$BIN" || die "cannot remove $BIN"
      log "removed $BIN"
    else
      log "there is no $BIN"
    fi
    for f in "$ZSHRC" "$HOME/.bashrc" "$HOME/.bash_profile" "$HOME/.bash_login" "$HOME/.profile" "$FISHRC"; do
      [ -f "$f" ] && grep -Fx "$MARK_START" "$f" >/dev/null 2>&1 || continue
      if blocks 0 "$f" > "$TMP/rc" && write_rc "$f" "$TMP/rc"; then
        log "removed the Safepit lines from $f"
      else
        warn "remove the lines after \"$MARK_START\" from $f yourself: it has no \"$MARK_END\", or cannot be written"
      fi
    done
    log "everything else was kept: the login of sp, safepit/SKILL.md in the skills folders of coding agents, and what a local server wrote to its data directory"
    exit 0
  fi

  # --- downloads -------------------------------------------------------

  # is_loopback, check_url and shown_url are those of install.sh.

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
      *) die "$what must start with https://" ;;
    esac
    case "$url" in
      *'
'*) die "$what must not contain a newline" ;;
    esac
    # tr, not a case pattern: busybox ash reads escapes inside [...] its own way.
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

  need_curl() {
    command -v curl >/dev/null 2>&1 || die "curl is needed to download files"
  }

  # find_latest sets WANT to the tag of the release GitHub calls the latest: the
  # address that /releases/latest leads to. The API would say it too, but only 60
  # times an hour for one IP address. All the files are taken from this tag: a
  # release published in the meantime cannot mix two versions.
  find_latest() {
    url="$REPO/releases/latest"
    hops=0
    while :; do
      answer=$(curl -sS --proto '=https' --retry 3 --connect-timeout 20 \
        -w '%{http_code} %{redirect_url}' -o /dev/null "$url") ||
        die "cannot reach GitHub to find the latest release; run the script again to retry"
      url=${answer#* }
      case "${answer%% *}" in
        301|302|303|307|308) ;;
        404) die "$REPO was not found: the repository does not exist, or it is not public" ;;
        *) die "cannot find the latest release: GitHub answered with HTTP ${answer%% *}; run the script again later" ;;
      esac
      case "$url" in
        https://*/releases/tag/v[0-9]*)
          WANT=${url##*/releases/tag/}
          [ -z "$(printf '%s' "$WANT" | LC_ALL=C tr -d 'A-Za-z0-9.-')" ] || break
          return 0
          ;;
        https://*/releases/tag/*) break ;;
        https://*/releases)
          die "$REPO has no final release yet; a prerelease is installed by its version, like v1.2.3-rc1"
          ;;
        https://?*) ;; # a repository that was renamed
        *) die "GitHub redirected to an address that is not https; nothing was changed" ;;
      esac
      hops=$((hops + 1))
      [ "$hops" -le 5 ] || die "too many redirects from GitHub"
    done
    die "cannot find the latest release: its tag is not a version like v1.2.3"
  }

  # fetch <name>: a file of the release, into $TMP. Not checked yet.
  fetch() {
    case "$BASE" in
      file://*)
        # Not curl's own file://: it would decode %xx.
        cp "${BASE#file://}/$1" "$TMP/$1" || die "cannot read $SHOWN/$1"
        ;;
      *)
        # GitHub keeps the files on another host. https to the end, also after a
        # redirect from a loopback test URL.
        case "$BASE" in
          https://*) proto='=https' ;;
          *) proto='=http,https' ;;
        esac
        # curl 8.14.1, which macOS has, exits with 0 after a 404 when it was told
        # to retry: the status counts too.
        got=0
        CODE=$(curl -fsSL --proto "$proto" --proto-redir '=https' --max-redirs 5 --retry 3 --connect-timeout 20 \
          -w '%{http_code}' -o "$TMP/$1" "$BASE/$1") || got=1
        if [ "$got" -ne 0 ] || [ "$CODE" != 200 ]; then
          [ "$CODE$1" != 404SHA256SUMS ] || [ -z "$FROM_GITHUB" ] ||
            die "there is no release $WANT with a SHA256SUMS at $REPO, or that is not public; nothing was changed"
          die "failed to download $SHOWN/$1"
        fi
        ;;
    esac
  }

  sha256_of() {
    if command -v sha256sum >/dev/null 2>&1; then
      sha256sum "$1" | awk '{print $1}'
    elif command -v shasum >/dev/null 2>&1; then
      shasum -a 256 "$1" | awk '{print $1}'
    elif command -v openssl >/dev/null 2>&1; then
      openssl dgst -sha256 "$1" | awk '{print $NF}'
    else
      die "need sha256sum, shasum or openssl to verify downloads"
    fi
  }

  # check_mcp starts the agent, which has the terminal from then on. Everything is
  # installed by now, so nothing here fails the run.
  check_mcp() {
    # Nothing may be left to do when the agent ends: it can take hours.
    cleanup
    TMP=""
    again="$BIN mcp check $MCP${SANDBOX:+ --sandbox $SANDBOX}"
    log ""
    # This script may be on stdin, so the agent gets the terminal that is on stdout.
    # By its own name: on macOS, Claude Code and Codex end at once with /dev/tty,
    # which kqueue refuses. cursor and vscode are not started from here, and need none.
    input=/dev/null
    terminal=""
    [ ! -t 1 ] || { terminal=$(tty <&3) || terminal=""; } 3>&1
    # shellcheck disable=SC2188 # only whether it opens
    if [ -n "$terminal" ] && ( < "$terminal" ) 2>/dev/null; then
      input=$terminal
    elif [ "$MCP" != cursor ] && [ "$MCP" != vscode ]; then
      log "There is no terminal here to start $MCP in. To check its MCP server, run this in one:"
      log "  $again"
      return 0
    fi
    set -- "$MCP"
    [ -z "$SANDBOX" ] || set -- "$@" --sandbox "$SANDBOX"
    # Without the key of this script: sp has what the agent is to get.
    SAFEPIT_API_KEY="" "$BIN" mcp check "$@" < "$input" ||
      warn "the check of $MCP ended with an error; to run it again: $again"
  }

  # --- install or upgrade ----------------------------------------------

  refuse_server_binary
  [ ! -d "$BIN" ] || die "$BIN is a directory"

  FROM_GITHUB=""
  BASE="${SAFEPIT_DOWNLOAD_URL:-}"
  if [ -n "$BASE" ]; then
    while [ "${BASE%/}" != "$BASE" ]; do
      BASE=${BASE%/}
    done
    case "$BASE" in
      file:///?*) ;;
      file:*) die "SAFEPIT_DOWNLOAD_URL: a local release directory is file:// and an absolute path (file:///srv/safepit)" ;;
      *) check_url SAFEPIT_DOWNLOAD_URL "$BASE"; need_curl ;;
    esac
    SHOWN=$(shown_url "$BASE")
    log "Safepit CLI for $OS/$ARCH, from $SHOWN"
  else
    need_curl
    [ -n "$WANT" ] || find_latest
    FROM_GITHUB=1
    BASE="$REPO/releases/download/$WANT"
    SHOWN=$BASE
    log "Safepit CLI $WANT for $OS/$ARCH, from $REPO"
  fi

  fetch SHA256SUMS
  want=$(awk -v n="$NAME" '{ f=$2; sub(/^\*/, "", f); if (f == n) { print $1; exit } }' "$TMP/SHA256SUMS")
  [ -n "$want" ] || die "this release has no $NAME (it is not in SHA256SUMS); nothing was changed"

  if [ -f "$BIN" ] && [ -x "$BIN" ] && [ "$(sha256_of "$BIN")" = "$want" ]; then
    got=$("$BIN" version) || die "$BIN does not run"
    [ -z "$WANT" ] || [ "$got" = "safepit ${WANT#v}" ] ||
      die "the release directory holds $got, not $WANT; nothing was changed"
    log "$BIN is already $got"
  else
    log "downloading $NAME"
    fetch "$NAME"
    got=$(sha256_of "$TMP/$NAME")
    [ "$got" = "$want" ] || die "checksum mismatch for $NAME: expected $want, got $got; nothing was changed"

    old=""
    [ ! -x "$BIN" ] || old=$("$BIN" version 2>/dev/null) || old=""
    # ~/.safepit is also the default data directory of "sp server", which holds
    # keys: nobody else looks into it, whoever creates it first.
    if [ ! -d "$PREFIX" ] && [ -z "${SAFEPIT_INSTALL:-}" ]; then
      mkdir -m 0700 "$PREFIX" || die "cannot create $PREFIX"
    fi
    mkdir -p "$BINDIR" || die "cannot create $BINDIR; choose another place with SAFEPIT_INSTALL"
    # The binary is tried next to its final place: $TMP may be mounted noexec.
    STAGED=$(mktemp "$BINDIR/.sp.XXXXXX") || { STAGED=""; die "cannot write to $BINDIR; choose another place with SAFEPIT_INSTALL"; }
    cat "$TMP/$NAME" > "$STAGED" && chmod 0755 "$STAGED" || die "cannot write to $BINDIR"
    got=$("$STAGED" version) || die "the downloaded $NAME does not run here; nothing was changed"
    case "$got" in
      "safepit "?*) ;;
      *) die "the downloaded $NAME does not answer \"version\" like sp; nothing was changed" ;;
    esac
    [ -z "$WANT" ] || [ "$got" = "safepit ${WANT#v}" ] ||
      die "the downloaded $NAME says it is $got, not $WANT; nothing was changed"
    mv -f "$STAGED" "$BIN" || die "cannot replace $BIN"
    STAGED=""
    if [ -n "$old" ] && [ "$old" != "$got" ]; then
      log "installed $BIN: $got (it was $old)"
    else
      log "installed $BIN: $got"
    fi
  fi

  NEW_TERMINAL=0
  setup_path
  found=$(command -v sp 2>/dev/null || true)
  if [ -n "$found" ] && [ "$found" != "$BIN" ]; then
    log ""
    log "note: there is another sp, at $found; until PATH is changed, that one runs"
  fi
  # sp says what it wrote. Without the skill sp works as well. An agent that gets
  # one sandbox isn't taught what the whole key can do.
  if [ "$SKILLS" -eq 1 ] && [ -z "$SANDBOX" ]; then
    "$BIN" skills install --auto < /dev/null ||
      warn "the skill for coding agents was not installed; to try again: $BIN skills install"
  fi
  log ""
  if [ -n "$LOGIN" ]; then
    # On stdin: an argument can be seen by others on this computer.
    printf '%s\n' "$SAFEPIT_API_KEY" | SAFEPIT_API_KEY="" "$BIN" login --keep --url "$LOGIN" ||
      die "sp is installed, but not logged in (above). To try again: $BIN login --url $LOGIN"
    if [ -n "$MCP" ]; then
      log ""
      set -- "$MCP" --url "$LOGIN" --save-key
      [ -z "$SANDBOX" ] || set -- "$@" --sandbox "$SANDBOX"
      [ "$SKILLS" -eq 1 ] || set -- "$@" --no-skills
      # The key is in the environment of this script only, so sp keeps a copy.
      "$BIN" mcp install "$@" < /dev/null ||
        die "sp is installed, but $MCP has no MCP server of Safepit yet (above). To try again: $BIN mcp install $MCP --url $LOGIN${SANDBOX:+ --sandbox $SANDBOX}"
      log ""
    fi
  elif [ -n "$SERVER" ]; then
    # This script may be on stdin, and sp asks on it for a password of sudo.
    answers=/dev/null
    # shellcheck disable=SC2188 # only whether it opens
    if ( < /dev/tty ) 2>/dev/null; then answers=/dev/tty; fi
    "$BIN" connect "$SERVER" < "$answers" ||
      die "sp is installed, but not linked to the server (above). To try again: $BIN connect $SERVER"
  else
    log "Next, link it to your Safepit server:"
    log "  sp connect user@server       # one installed by selfhost.sh, over SSH"
    log "  sp login --url https://safepit.example.com       # any other, with an API key"
  fi
  log "Later, to update it:"
  log "  sp upgrade"
  # Last, where it is seen: without it the commands above are not found.
  if [ "$NEW_TERMINAL" -eq 1 ]; then
    log ""
    log "Before you use sp, open a new terminal, or run this in the current one:"
    log "  $PATH_LINE"
  fi
  [ "$CHECK" -eq 0 ] || check_mcp
}

if true; then main "$@"; fi
