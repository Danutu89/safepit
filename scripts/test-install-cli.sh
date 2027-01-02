#!/bin/sh
# Test scripts/install-cli.sh on a development machine (macOS/Linux) without
# touching it: a loopback HTTP server, a temporary HOME for every case, and fake
# uname, sysctl and (for GitHub) curl through PATH.
#
# Run with:  sh scripts/test-install-cli.sh
#            SAFEPIT_TEST_SH=/bin/dash /bin/dash scripts/test-install-cli.sh

set -eu

ROOT=$(cd "$(dirname "$0")/.." && pwd)
INSTALL="$ROOT/scripts/install-cli.sh"
TEST_SH="${SAFEPIT_TEST_SH:-sh}"

command -v python3 >/dev/null 2>&1 || { echo "SKIP: python3 is needed for the loopback HTTP server" >&2; exit 0; }
CURL=$(command -v curl) || { echo "SKIP: curl is needed" >&2; exit 0; }

WORK=$(mktemp -d "${TMPDIR:-/tmp}/safepit-test-cli.XXXXXX")
SERVER_PID=""
RUN_OUT="$WORK/last.out"
LAUNCH=""
RC=0
cleanup() {
  [ -z "$SERVER_PID" ] || kill "$SERVER_PID" 2>/dev/null || true
  chmod -R u+w "$WORK" 2>/dev/null || true
  rm -rf "$WORK"
}
trap cleanup EXIT
trap 'exit 130' HUP INT TERM

fail() {
  printf 'FAIL: %s\n' "$*" >&2
  if [ -f "$RUN_OUT" ]; then
    printf -- '--- last output ---\n' >&2
    cat "$RUN_OUT" >&2
  fi
  exit 1
}
ok() { printf 'ok - %s\n' "$*"; }
eq() { [ "$1" = "$2" ] || fail "$3: got '$1', want '$2'"; }
has() { grep -F -- "$2" "$1" >/dev/null 2>&1 || fail "expected '$2' in $1"; }
has_not() { ! grep -F -- "$2" "$1" >/dev/null 2>&1 || fail "did NOT expect '$2' in $1"; }
is_gone() { [ ! -e "$1" ] && [ ! -L "$1" ] || fail "expected no $1"; }
mode_of() { stat -c '%a' "$1" 2>/dev/null || stat -f '%Lp' "$1"; }
sum() {
  if command -v sha256sum >/dev/null 2>&1; then sha256sum "$1"; else shasum -a 256 "$1"; fi | awk '{print $1}'
}

# --- fixtures -----------------------------------------------------------

FAKEBIN="$WORK/bin"
mkdir "$FAKEBIN"
cat > "$FAKEBIN/uname" <<'EOF'
#!/bin/sh
case "${1:-}" in
  -m) echo "${FAKE_ARCH:-x86_64}" ;;
  *) echo "${FAKE_OS:-Linux}" ;;
esac
EOF
cat > "$FAKEBIN/sysctl" <<'EOF'
#!/bin/sh
[ "$*" = "-n sysctl.proc_translated" ] && [ -n "${FAKE_ROSETTA:-}" ] && echo "$FAKE_ROSETTA"
EOF
# https is a file in $FAKE_WEB, or a redirect if its name ends in .to; the
# loopback server is asked for real.
cat > "$FAKEBIN/curl" <<'EOF'
#!/bin/sh
for a; do url=$a; done
case "$url" in https://*) ;; *) printf 'curl %s\n' "$url" >> "$FAKE_LOG"; exec "$REAL_CURL" "$@" ;; esac
follow="" fail="" max=50 out=/dev/stdout format="" limited="" limited_to=""
while [ "$#" -gt 1 ]; do
  case "$1" in
    -fsSL) follow=1 fail=1 ;;
    -sS) ;;
    --proto) limited=$2; shift ;;
    --proto-redir) limited_to=$2; shift ;;
    --max-redirs) max=$2; shift ;;
    --retry|--connect-timeout) shift ;;
    -o) out=$2; shift ;;
    -w) format=$2; shift ;;
    *) echo "fake curl: unexpected $1" >&2; exit 2 ;;
  esac
  shift
done
[ "$limited" = "=https" ] || { echo "fake curl: a download that is not limited to https" >&2; exit 2; }
[ -z "$follow" ] || [ "$limited_to" = "=https" ] || { echo "fake curl: redirects that are not limited to https" >&2; exit 2; }
code="" to="" hops=0
while [ -z "$code" ]; do
  printf 'curl %s\n' "$url" >> "$FAKE_LOG"
  f="$FAKE_WEB/$(printf '%s' "$url" | tr '/:?' '___')"
  if [ -f "$f.to" ]; then
    to=$(cat "$f.to")
    if [ -z "$follow" ]; then code=302; break; fi
    case "$to" in https://*) ;; *) echo "curl: (1) protocol not allowed" >&2; exit 1 ;; esac
    hops=$((hops + 1))
    [ "$hops" -le "$max" ] || { echo "curl: (47) too many redirects" >&2; exit 47; }
    url=$to to=""
  elif [ -f "$f" ]; then
    code=200
  else
    code=404
  fi
done
case "$format" in
  "") ;;
  '%{http_code}') printf '%s' "$code" ;;
  '%{http_code} %{redirect_url}') printf '%s %s' "$code" "$to" ;;
  *) exit 2 ;;
esac
[ "$code" != 404 ] || [ -z "$fail" ] || { echo "curl: (22) 404" >&2; exit 22; }
[ "$code" != 200 ] || cat "$f" > "$out"
EOF
# A shell in the background ignores SIGINT, and so would the script under test.
cat > "$FAKEBIN/with-sigint" <<'EOF'
#!/usr/bin/env python3
import os, signal, sys
signal.signal(signal.SIGINT, signal.SIG_DFL)
os.execvp(sys.argv[1], sys.argv[1:])
EOF
chmod +x "$FAKEBIN"/*
export REAL_CURL="$CURL" FAKE_LOG="$WORK/log" FAKE_WEB="$WORK/web"
mkdir "$FAKE_WEB"
BASE_PATH=$PATH
TEST_PATH="$FAKEBIN:$PATH"

# make_release <dir> <version>
make_release() {
  mkdir -p "$1"
  for p in linux-amd64 linux-arm64 darwin-amd64 darwin-arm64; do
    cat > "$1/safepit-$p" <<EOF
#!/bin/sh
# $p
[ "\${FAKE_SP_RC:-0}" = 0 ] || exit "\$FAKE_SP_RC"
if [ -n "\${FAKE_SIGNAL:-}" ]; then kill -"\$FAKE_SIGNAL" "\$PPID"; exit 0; fi
if [ "\${1:-}" = connect ]; then
  printf 'connect %s\n' "\$2" >> "\$FAKE_LOG"
  exit "\${FAKE_CONNECT_RC:-0}"
fi
if [ "\${1:-}" = skills ]; then
  printf '%s\n' "\$*" >> "\$FAKE_LOG"
  exit "\${FAKE_SKILLS_RC:-0}"
fi
if [ "\${1:-}" = mcp ]; then
  printf '%s, key "%s"%s\n' "\$*" "\${SAFEPIT_API_KEY:-}" "\$([ -t 0 ] && echo ', a terminal')" >> "\$FAKE_LOG"
  [ "\$2" != check ] || { echo "checked by the agent"; exit "\${FAKE_CHECK_RC:-0}"; }
  exit "\${FAKE_MCP_RC:-0}"
fi
if [ "\${1:-}" = login ]; then
  printf '%s, key %s, in its environment "%s"\n' "\$*" "\$(cat)" "\${SAFEPIT_API_KEY:-}" >> "\$FAKE_LOG"
  exit "\${FAKE_LOGIN_RC:-0}"
fi
echo "\${FAKE_SP_SAYS:-safepit $2}"
EOF
  done
  cp "$INSTALL" "$1/install-cli.sh"
  seal "$1"
}
seal() {
  (cd "$1" && rm -f SHA256SUMS && for f in *; do printf '%s  %s\n' "$(sum "$f")" "$f"; done > "$WORK/sums" && mv "$WORK/sums" SHA256SUMS)
}
make_release "$WORK/srv/a" 0.1.0
make_release "$WORK/srv/b" 0.2.0
make_release "$WORK/srv/bad" 0.3.0
echo '# corrupted' >> "$WORK/srv/bad/safepit-linux-amd64"
make_release "$WORK/srv/old" 0.0.1
rm "$WORK/srv/old/safepit-linux-amd64"
seal "$WORK/srv/old"

cat > "$WORK/server.py" <<'EOF'
import functools, http.server, sys
class Handler(http.server.SimpleHTTPRequestHandler):
    def log_message(self, *args):
        pass
    def do_GET(self):
        if self.path.startswith("/redirect/"):
            self.send_response(302)
            self.send_header("Location", "http://127.0.0.1:%d/a/%s" % (self.server.server_port, self.path.split("/")[-1]))
            self.end_headers()
            return
        super().do_GET()
srv = http.server.ThreadingHTTPServer(("127.0.0.1", 0), functools.partial(Handler, directory=sys.argv[1]))
with open(sys.argv[2] + ".tmp", "w") as f:
    f.write(str(srv.server_port))
import os
os.rename(sys.argv[2] + ".tmp", sys.argv[2])
srv.serve_forever()
EOF
python3 "$WORK/server.py" "$WORK/srv" "$WORK/port" > "$WORK/server.log" 2>&1 &
SERVER_PID=$!
i=0
while [ ! -s "$WORK/port" ]; do
  i=$((i + 1))
  [ "$i" -le 100 ] || fail "the HTTP server did not start: $(cat "$WORK/server.log")"
  sleep 0.1
done
URL="http://127.0.0.1:$(cat "$WORK/port")"

# new_home: an empty HOME, and the defaults of the cases below.
N=0
new_home() {
  N=$((N + 1))
  H="$WORK/home.$N"
  mkdir "$H" "$H.tmp"
  : > "$FAKE_LOG"
  SHELL_IS=/bin/bash
  OS_IS=Linux
  ARCH_IS=x86_64
  FROM="$URL/a"
  SP="$H/.safepit/bin/sp"
}
# run [NAME=value...] [-- arguments]: the script, in a clean environment.
run() {
  [ "$#" -gt 0 ] || set -- --
  case " $* " in *" -- "*) ;; *) set -- "$@" -- ;; esac
  # The "--" becomes the script, between its variables and its arguments.
  for a; do
    shift
    if [ "$a" = -- ]; then set -- "$@" ${LAUNCH:+"$LAUNCH"} "$TEST_SH" "$INSTALL"; else set -- "$@" "$a"; fi
  done
  RC=0
  env -i PATH="$TEST_PATH" HOME="$H" SHELL="$SHELL_IS" TMPDIR="$H.tmp" FAKE_OS="$OS_IS" FAKE_ARCH="$ARCH_IS" \
    FAKE_LOG="$FAKE_LOG" FAKE_WEB="$FAKE_WEB" REAL_CURL="$REAL_CURL" SAFEPIT_DOWNLOAD_URL="$FROM" \
    "$@" > "$RUN_OUT" 2>&1 || RC=$?
  # Whatever happened, no temporary file is left.
  eq "$(ls -A "$H.tmp")" "" "temporary files"
  eq "$(find "$H" -name '.sp.*' -o -name '*rc.??????' -o -name '*profile.??????')" "" "staged files"
}
run_ok() { run "$@"; eq "$RC" 0 "exit code"; }
run_bad() { run "$@"; [ "$RC" -ne 0 ] || fail "expected a failure"; }
installed() { eq "$("$SP" version)" "safepit $1" "installed version"; }

# --- the script as people run it ----------------------------------------

new_home
env -i PATH="$BASE_PATH" "$TEST_SH" -c 'true' || fail "$TEST_SH does not run"
RC=0
env -i PATH="$TEST_PATH" HOME="$H" SHELL=/bin/bash TMPDIR="$H.tmp" FAKE_LOG="$FAKE_LOG" REAL_CURL="$REAL_CURL" \
  SAFEPIT_DOWNLOAD_URL="$URL/a" RUN_SH="$TEST_SH" \
  "$TEST_SH" -c 'curl -fsSL "$SAFEPIT_DOWNLOAD_URL/install-cli.sh" | "$RUN_SH"' > "$RUN_OUT" 2>&1 || RC=$?
eq "$RC" 0 "exit code of curl | sh"
installed 0.1.0
has "$RUN_OUT" "installed $SP: safepit 0.1.0"
has "$RUN_OUT" "sp login"
has "$RUN_OUT" "sp upgrade"
eq "$(mode_of "$SP")" 755 "mode of the binary"
# The default data directory of a local server, too: it holds keys.
eq "$(mode_of "$H/.safepit")" 700 "mode of ~/.safepit"
# What a new terminal finds.
# shellcheck disable=SC2016 # expanded by the inner shell
eq "$(env -i PATH=/usr/bin:/bin HOME="$H" sh -c '. "$HOME/.bashrc"; command -v sp')" "$SP" "sp in a new shell"
ok "curl | sh installs sp and puts it in PATH"

# Cut anywhere before its last line, the script does nothing.
new_home
size=$(wc -c < "$INSTALL")
for n in 2000 8000 $((size - 30)) $((size - 10)) $((size - 5)) $((size - 3)); do
  RC=0
  head -c "$n" "$INSTALL" | env -i PATH="$TEST_PATH" HOME="$H" TMPDIR="$H.tmp" FAKE_LOG="$FAKE_LOG" REAL_CURL="$REAL_CURL" \
    SAFEPIT_DOWNLOAD_URL="$URL/a" "$TEST_SH" > "$RUN_OUT" 2>&1 || RC=$?
  eq "$(ls -A "$H")" "" "HOME after a script cut after $n bytes"
  eq "$(cat "$FAKE_LOG")" "" "downloads of a script cut after $n bytes"
done
ok "a truncated script does nothing"

new_home
run_ok -- --help
has "$RUN_OUT" "--uninstall"
eq "$(ls -A "$H")" "" "HOME after --help"
for bad in --server --token-file --key=hush main v1/../x 'v1?x'; do
  run_bad -- "$bad"
  has_not "$RUN_OUT" hush
done
run_bad -- v0.1.0 v0.2.0
run_bad SAFEPIT_INSTALL=relative
run_bad "SAFEPIT_INSTALL=$H/a\"b"
run_bad "SAFEPIT_INSTALL=$H/a\$b"
run_bad "SAFEPIT_INSTALL=$H/a:b"
eq "$(ls -A "$H")" "" "HOME after bad arguments"
ok "help and bad arguments"

# As the summary of selfhost.sh has it: piped, and what comes after sp connect
# still runs, so that one does not read the script.
new_home
RC=0
env -i PATH="$TEST_PATH" HOME="$H" SHELL=/bin/bash TMPDIR="$H.tmp" FAKE_LOG="$FAKE_LOG" REAL_CURL="$REAL_CURL" \
  SAFEPIT_DOWNLOAD_URL="$URL/a" RUN_SH="$TEST_SH" \
  "$TEST_SH" -c 'curl -fsSL "$SAFEPIT_DOWNLOAD_URL/install-cli.sh" | "$RUN_SH" -s -- --server me@vps' > "$RUN_OUT" 2>&1 || RC=$?
eq "$RC" 0 "exit code of curl | sh -s -- --server"
has "$FAKE_LOG" "connect me@vps"
eq "$(tail -n 2 "$RUN_OUT" | head -n 1 | cut -c 1-39)" "Before you use sp, open a new terminal," "the end of the output"
has_not "$RUN_OUT" "sp login"
has "$RUN_OUT" "sp upgrade"
run_bad FAKE_CONNECT_RC=1 -- --server me@vps
has "$RUN_OUT" "sp is installed, but not linked"
installed 0.1.0
run_bad -- --server
run_bad -- --server ""
run_bad -- --server -oProxyCommand=x
run_bad -- --server "me@vps x"
run_bad -- --uninstall --server me@vps
has "$SP" "safepit 0.1.0" # still there
ok "--server links sp to a server"

# --- the skill for coding agents, and the login -------------------------

new_home
run_ok
eq "$(grep -c '^skills install --auto$' "$FAKE_LOG")" 1 "the skill, by default"
: > "$FAKE_LOG"
run_ok # again: sp is up to date, and its skill may not be
has "$FAKE_LOG" "skills install --auto"
: > "$FAKE_LOG"
run_ok -- --no-skills
has_not "$FAKE_LOG" skills
run_ok FAKE_SKILLS_RC=1
has "$RUN_OUT" "warning: the skill for coding agents was not installed"
installed 0.1.0
ok "the skill: by default, not with --no-skills, and never a reason to fail"

new_home
run_ok SAFEPIT_API_KEY=hush -- --url https://api.example.com
has "$FAKE_LOG" 'login --keep --url https://api.example.com, key hush, in its environment ""'
has_not "$RUN_OUT" hush
has_not "$RUN_OUT" "sp connect"
run_bad SAFEPIT_API_KEY=hush FAKE_LOGIN_RC=1 -- --url https://api.example.com
has "$RUN_OUT" "sp is installed, but not logged in"
has_not "$RUN_OUT" hush
new_home
run_bad -- --url https://api.example.com
has "$RUN_OUT" SAFEPIT_API_KEY
for bad in "" api.example.com -x file:///x "https://a b"; do
  run_bad SAFEPIT_API_KEY=hush -- --url "$bad"
  has "$RUN_OUT" "--url needs"
done
run_bad SAFEPIT_API_KEY=hush -- --url
run_bad SAFEPIT_API_KEY=hush -- --url https://a --server me@vps
run_bad SAFEPIT_API_KEY=hush -- --uninstall --url https://a
is_gone "$SP"
ok "--url logs in with the key of SAFEPIT_API_KEY, which is in no argument"

# --- a coding agent and its MCP server ----------------------------------

K=SAFEPIT_API_KEY=hush
API=https://api.example.com
new_home
run_ok "$K" -- --url "$API" --mcp claude
# In this order: the key that sp mcp install saves was tried by the login.
eq "$(grep -v '^curl' "$FAKE_LOG")" "$(printf '%s\n' 'skills install --auto' \
  "login --keep --url $API, key hush, in its environment \"\"" \
  "mcp install claude --url $API --save-key, key \"hush\"")" "what sp was asked for"
has_not "$RUN_OUT" hush
has_not "$RUN_OUT" "mcp check"
: > "$FAKE_LOG"
run_ok "$K" -- --no-skills --sandbox sb_1-x --mcp opencode --url "$API"
has "$FAKE_LOG" "mcp install opencode --url $API --save-key --sandbox sb_1-x --no-skills, key \"hush\""
: > "$FAKE_LOG"
run_ok "$K" -- --url "$API" --mcp codex --sandbox sb1
has_not "$FAKE_LOG" skills
run_bad "$K" FAKE_MCP_RC=1 -- --url "$API" --mcp codex --sandbox sb1 --check
has "$RUN_OUT" "To try again: $SP mcp install codex --url $API --sandbox sb1"
has_not "$RUN_OUT" hush
has_not "$FAKE_LOG" "mcp check"
ok "--mcp adds the MCP server to an agent, and the key stays out of sight"

new_home
for bad in "--mcp" "--mcp vim" "--mcp claude --sandbox" "--mcp claude --sandbox ../x" "--mcp claude --sandbox -x" "--sandbox sb1" "--check"; do
  # shellcheck disable=SC2086 # several words
  run_bad "$K" -- --url "$API" $bad
  has "$RUN_OUT" " needs "
done
run_bad "$K" -- --url "$API" --mcp claude --sandbox ""
run_bad "$K" -- --mcp claude
has "$RUN_OUT" "--mcp needs the URL"
run_bad -- --url "$API" --mcp claude
has "$RUN_OUT" SAFEPIT_API_KEY
eq "$(ls -A "$H")" "" "HOME after bad arguments"
ok "--mcp, --sandbox and --check that make no sense together"

# Without a terminal it says what to run, and the agents that sp doesn't start
# need none.
new_home
run_ok "$K" -- --url "$API" --mcp claude --sandbox sb1 --check
has "$RUN_OUT" "There is no terminal here to start claude in"
eq "$(tail -n 1 "$RUN_OUT")" "  $SP mcp check claude --sandbox sb1" "the last line"
has_not "$FAKE_LOG" "mcp check"
run_ok "$K" -- --url "$API" --mcp cursor --check
has "$FAKE_LOG" 'mcp check cursor, key ""'
ok "--check without a terminal"

# As people run it: the script is on stdin, and the agent gets the terminal.
cat > "$WORK/on-a-terminal.py" <<'EOF'
import os, pty, sys
pid, terminal = pty.fork()
if pid == 0:
    os.execvp(sys.argv[1], sys.argv[1:])
while True:
    try:
        said = os.read(terminal, 1024)
    except OSError:  # how Linux says that the other end is closed
        break
    if not said:
        break
    sys.stdout.buffer.write(said)
sys.exit(1 if os.waitpid(pid, 0)[1] else 0)
EOF
on_a_terminal() { # [NAME=value...]
  : > "$FAKE_LOG"
  RC=0
  env -i PATH="$TEST_PATH" HOME="$H" SHELL=/bin/bash TMPDIR="$H.tmp" FAKE_LOG="$FAKE_LOG" REAL_CURL="$REAL_CURL" \
    SAFEPIT_DOWNLOAD_URL="$URL/a" RUN_SH="$TEST_SH" API="$API" "$@" python3 "$WORK/on-a-terminal.py" "$TEST_SH" -c \
    'curl -fsSL "$SAFEPIT_DOWNLOAD_URL/install-cli.sh" | SAFEPIT_API_KEY=hush "$RUN_SH" -s -- --url "$API" --mcp claude --check' \
    < /dev/null > "$RUN_OUT" 2>&1 || RC=$?
  eq "$RC" 0 "exit code on a terminal"
  has "$FAKE_LOG" 'mcp check claude, key "", a terminal'
  has_not "$RUN_OUT" hush
  eq "$(ls -A "$H.tmp")" "" "temporary files"
}
new_home
on_a_terminal
eq "$(tail -n 1 "$RUN_OUT" | tr -d '\r')" "checked by the agent" "the last line"
on_a_terminal FAKE_CHECK_RC=3
has "$RUN_OUT" "warning: the check of claude ended with an error; to run it again: $SP mcp check claude"
ok "--check gives the agent the terminal, also when the script is piped"

# --- platforms ----------------------------------------------------------

for p in "Linux x86_64 linux-amd64" "Linux aarch64 linux-arm64" "Darwin x86_64 darwin-amd64" "Darwin arm64 darwin-arm64"; do
  new_home
  # shellcheck disable=SC2086 # three words
  set -- $p
  OS_IS=$1 ARCH_IS=$2
  run_ok
  has "$SP" "# $3"
done
new_home
OS_IS=Darwin
run_ok FAKE_ROSETTA=1
has "$SP" "# darwin-arm64"
new_home
OS_IS=Darwin
run_ok FAKE_ROSETTA=0
has "$SP" "# darwin-amd64"
for os in MINGW64_NT-10.0 MSYS_NT-10.0 CYGWIN_NT-10.0; do
  new_home
  OS_IS=$os
  run_bad
  has "$RUN_OUT" WSL
done
OS_IS=FreeBSD
run_bad
has "$RUN_OUT" "unsupported system"
OS_IS=Linux ARCH_IS=riscv64
run_bad
has "$RUN_OUT" "unsupported architecture"
eq "$(ls -A "$H")" "" "HOME on an unsupported machine"
ok "platforms, Rosetta, Windows"

# --- upgrade, failures --------------------------------------------------

new_home
run_ok
run_ok
has "$RUN_OUT" "is already safepit 0.1.0"
has_not "$RUN_OUT" downloading
FROM="$URL/b/"
run_ok
has "$RUN_OUT" "safepit 0.2.0 (it was safepit 0.1.0)"
installed 0.2.0
FROM="file://$WORK/srv/a"
run_ok -- v0.1.0
installed 0.1.0
run_bad -- v0.2.0
has "$RUN_OUT" "holds safepit 0.1.0, not v0.2.0"
FROM="file://$WORK/srv/b"
run_bad -- v0.3.0
has "$RUN_OUT" "not v0.3.0"
installed 0.1.0
ok "upgrade, a chosen version, a local directory"

# Each of these leaves the installed sp and the startup file as they were.
rc_before=$(sum "$H/.bashrc")
FROM="$URL/bad"
run_bad
has "$RUN_OUT" "checksum mismatch"
installed 0.1.0
FROM="$URL/old"
run_bad
has "$RUN_OUT" "has no safepit-linux-amd64"
FROM="$URL/none"
run_bad
has "$RUN_OUT" "failed to download"
FROM="$URL/redirect"
run_bad
has "$RUN_OUT" "failed to download"
FROM="$URL/b"
run_bad FAKE_SP_RC=1
has "$RUN_OUT" "does not run here"
run_bad FAKE_SP_SAYS=hello
has "$RUN_OUT" "does not answer"
LAUNCH=with-sigint
for s in HUP:129 INT:130 TERM:143; do
  run_bad "FAKE_SIGNAL=${s%:*}"
  eq "$RC" "${s#*:}" "exit code after ${s%:*}"
done
LAUNCH=""
installed 0.1.0
eq "$(sum "$H/.bashrc")" "$rc_before" "startup file after failures"
if [ "$(id -u)" -ne 0 ]; then
  chmod 0555 "$H/.safepit/bin"
  run_bad
  has "$RUN_OUT" "cannot write to $H/.safepit/bin"
  chmod 0755 "$H/.safepit/bin"
  installed 0.1.0
fi
for bad in http://example.com/r http://localhost:hush@example.com/r ftp://example.com/r file://srv/r 'https://example.com/a b'; do
  FROM=$bad
  run_bad
  has "$RUN_OUT" SAFEPIT_DOWNLOAD_URL
  has_not "$RUN_OUT" hush
done
installed 0.1.0
ok "a failure or a signal keeps the installed sp"

# --- startup files ------------------------------------------------------

count() { grep -c -F "$2" "$1" || true; }
new_home
printf 'alias ll="ls -l"' > "$H/.zshrc" # no newline at the end
chmod 0600 "$H/.zshrc"
SHELL_IS=/usr/bin/zsh
run_ok
run_ok
run_ok
eq "$(count "$H/.zshrc" .safepit)" 1 "lines in .zshrc after three runs"
eq "$(head -n 1 "$H/.zshrc")" 'alias ll="ls -l"' "the user's line"
eq "$(mode_of "$H/.zshrc")" 600 "mode of .zshrc"
is_gone "$H/.bashrc"
# Another place replaces the lines; the user's stay.
echo 'export AFTER=1' >> "$H/.zshrc"
run_ok "SAFEPIT_INSTALL=$H/my tools/"
eq "$(count "$H/.zshrc" 'export PATH=')" 1 "PATH lines in .zshrc"
# shellcheck disable=SC2016 # as written in the file
has "$H/.zshrc" 'export PATH="$HOME/my tools/bin:$PATH"'
has "$H/.zshrc" 'export AFTER=1'
eq "$("$H/my tools/bin/sp" version)" "safepit 0.1.0" "sp in another place"
ok "startup file of zsh: once, moved with the install, the rest kept"

new_home
SHELL_IS=/opt/homebrew/bin/fish
run_ok
# shellcheck disable=SC2016 # as written in the file
has "$H/.config/fish/config.fish" 'set -gx PATH "$HOME/.safepit/bin" $PATH'
new_home
SHELL_IS=/bin/zsh
mkdir "$H/dot"
echo '# mine' > "$H/dot/zshrc"
ln -s dot/zshrc "$H/.zshrc"
run_ok
[ -L "$H/.zshrc" ] || fail ".zshrc is not a link any more"
has "$H/dot/zshrc" "# safepit start"
has "$H/dot/zshrc" "# mine"
new_home
run_ok "ZDOTDIR=$H/z" SHELL=/bin/zsh
has "$H/z/.zshrc" "# safepit start"
is_gone "$H/.zshrc"
ok "fish, a linked startup file, ZDOTDIR"

# bash on macOS: the login file that is there, never a new one that hides it.
for f in .bash_profile .bash_login .profile; do
  new_home
  OS_IS=Darwin
  echo '# mine' > "$H/$f"
  run_ok
  has "$H/$f" "# safepit start"
  eq "$(find "$H" -maxdepth 1 -type f | wc -l | tr -d ' ')" 1 "startup files with $f"
done
new_home
OS_IS=Darwin
run_ok
has "$H/.bash_profile" "# safepit start"
ok "bash on macOS"

new_home
run_ok -- --no-modify-path
is_gone "$H/.bashrc"
# shellcheck disable=SC2016 # as printed
has "$RUN_OUT" 'export PATH="$HOME/.safepit/bin:$PATH"'
new_home
SHELL_IS=/bin/tcsh
run_ok
# shellcheck disable=SC2016 # as printed
has "$RUN_OUT" 'export PATH="$HOME/.safepit/bin:$PATH"'
eq "$(ls -A "$H")" .safepit "HOME with an unknown shell"
new_home
run_ok "PATH=$H/.safepit/bin:$TEST_PATH"
is_gone "$H/.bashrc"
new_home
printf 'before\n# safepit start\nmine, after a damaged block\n' > "$H/.bashrc"
rc_before=$(sum "$H/.bashrc")
run_ok
has "$RUN_OUT" "it was not changed"
eq "$(sum "$H/.bashrc")" "$rc_before" "startup file with a damaged block"
installed 0.1.0
run_ok -- --uninstall
eq "$(sum "$H/.bashrc")" "$rc_before" "the same, after --uninstall"
if [ "$(id -u)" -ne 0 ]; then
  new_home
  echo '# read-only' > "$H/.bashrc"
  chmod 0444 "$H/.bashrc"
  run_ok
  has "$RUN_OUT" "cannot write $H/.bashrc"
  has_not "$H/.bashrc" safepit
fi
ok "startup files that must stay as they are"

new_home
mkdir "$H/other"
printf '#!/bin/sh\n' > "$H/other/sp"
chmod +x "$H/other/sp"
run_ok "PATH=$H/other:$TEST_PATH"
has "$RUN_OUT" "there is another sp, at $H/other/sp"
ok "another sp in PATH is reported"

# --- uninstall ----------------------------------------------------------

new_home
printf '# mine\n' > "$H/.bashrc"
cp "$H/.bashrc" "$WORK/bashrc"
run_ok
SHELL_IS=/bin/zsh
run_ok
echo data > "$H/.safepit/safepit.db"
echo mine > "$H/.safepit/bin/other"
run_ok -- --uninstall
is_gone "$SP"
cmp "$H/.bashrc" "$WORK/bashrc" || fail ".bashrc is not what it was"
has_not "$H/.zshrc" safepit
eq "$(cat "$H/.safepit/safepit.db" "$H/.safepit/bin/other")" "$(printf 'data\nmine')" "files that are not ours"
run_ok -- --uninstall
has "$RUN_OUT" "there is no $SP"
ok "uninstall removes the binary and our lines only"

# A binary that a server's unit runs is left to install.sh.
new_home
mkdir -p "$H/etc/systemd/system"
run_ok "SAFEPIT_INSTALL=$H/usr"
printf '[Service]\nExecStart=%s server --listen=:8080\n' "$H/usr/bin/sp" > "$H/etc/systemd/system/safepit-server.service"
FROM="$URL/b"
for a in v0.2.0 --uninstall; do
  run_bad "SAFEPIT_INSTALL=$H/usr" "SAFEPIT_INSTALL_ROOT=$H" -- "$a"
  has "$RUN_OUT" "run by safepit-server.service"
done
eq "$("$H/usr/bin/sp" version)" "safepit 0.1.0" "sp of a server"
ok "the sp of a server is refused"

# --- the releases on GitHub ---------------------------------------------

REPO=https://github.com/Danutu89/safepit
LATEST="$REPO/releases/latest"
ASSETS=https://release-assets.githubusercontent.com
key() { printf '%s/%s' "$FAKE_WEB" "$(printf '%s' "$1" | tr '/:?' '___')"; }
redirect() { printf '%s\n' "$2" > "$(key "$1").to"; } # <url> <to>
# publish <tag> <dir>: as GitHub does it, the files are on another host.
publish() {
  for f in "$2"/*; do
    cp "$f" "$(key "$ASSETS/$1/${f##*/}?sig=1")"
    redirect "$REPO/releases/download/$1/${f##*/}" "$ASSETS/$1/${f##*/}?sig=1"
  done
}
latest() { # <tag>
  redirect "$LATEST" "$REPO/releases/tag/$1"
  redirect "$LATEST/download/install-cli.sh" "$REPO/releases/download/$1/install-cli.sh"
}
asked() { grep -c -F "$1" "$FAKE_LOG" || true; }

# No repository yet, or a private one: GitHub says 404 to both.
new_home
FROM=""
run_bad
has "$RUN_OUT" "$REPO was not found"
run_bad -- v0.1.0
has "$RUN_OUT" "there is no release v0.1.0"
# No final release: the address leads to the list of releases.
redirect "$LATEST" "$REPO/releases"
run_bad
has "$RUN_OUT" "has no final release yet"
make_release "$WORK/rc" 0.3.0-rc1
publish v0.3.0-rc1 "$WORK/rc"
publish v0.1.0 "$WORK/srv/a"
publish v0.2.0 "$WORK/srv/b"
publish v0.3.0 "$WORK/srv/bad"
publish v0.0.1 "$WORK/srv/old"
run_bad
has "$RUN_OUT" "has no final release yet"
eq "$(ls -A "$H")" "" "HOME after failures"
run_ok -- v0.3.0-rc1
installed 0.3.0-rc1
ok "GitHub: no repository, no final release, a prerelease by its version"

# The script of a release installs that one, unless told otherwise.
new_home
FROM=""
latest v0.2.0
sed 's/^  RELEASE=""$/  RELEASE="v0.3.0-rc1"/' "$INSTALL" > "$WORK/stamped.sh"
UNSTAMPED=$INSTALL
INSTALL="$WORK/stamped.sh"
run_ok
installed 0.3.0-rc1
eq "$(asked "$LATEST")" 0 "requests for the latest release"
run_ok -- latest
installed 0.2.0
run_ok -- v0.1.0
installed 0.1.0
FROM="$URL/b"
run_ok
installed 0.2.0
INSTALL=$UNSTAMPED
ok "GitHub: the script of a release installs that release"

new_home
FROM=""
latest v0.2.0
RC=0
env -i PATH="$TEST_PATH" HOME="$H" SHELL=/bin/bash TMPDIR="$H.tmp" FAKE_LOG="$FAKE_LOG" FAKE_WEB="$FAKE_WEB" RUN_SH="$TEST_SH" \
  "$TEST_SH" -c 'curl -fsSL --proto "=https" --proto-redir "=https" https://github.com/Danutu89/safepit/releases/latest/download/install-cli.sh | "$RUN_SH"' \
  > "$RUN_OUT" 2>&1 || RC=$?
eq "$RC" 0 "exit code of curl | sh from GitHub"
installed 0.2.0
# The tag is asked for once, and every file is of that tag.
eq "$(grep -c "releases/latest\$" "$FAKE_LOG")" 1 "requests for the latest release"
eq "$(asked "$REPO/releases/download/v0.2.0/")" 3 "files of v0.2.0"
eq "$(asked "$ASSETS/v0.2.0/")" 3 "files from the other host"
: > "$FAKE_LOG"
run_ok
has "$RUN_OUT" "is already safepit 0.2.0"
eq "$(asked safepit-linux)" 0 "downloads of an sp that is up to date"
run_ok -- 0.1.0
has "$RUN_OUT" "it was safepit 0.2.0"
installed 0.1.0
redirect "$LATEST" https://github.com/Danutu89/renamed/releases/latest
redirect https://github.com/Danutu89/renamed/releases/latest https://github.com/Danutu89/renamed/releases/tag/v0.2.0
run_ok
installed 0.2.0
ok "GitHub: the latest release, a given one, a renamed repository"

latest v0.3.0
run_bad
has "$RUN_OUT" "checksum mismatch"
latest v0.0.1
run_bad
has "$RUN_OUT" "has no safepit-linux-amd64"
run_bad -- v9.9.9
has "$RUN_OUT" "there is no release v9.9.9"
for tag in nightly v1%2F2 'v1?x'; do
  latest "$tag"
  run_bad
  has "$RUN_OUT" "not a version"
done
redirect "$LATEST" "http://github.com/Danutu89/safepit/releases/tag/v0.1.0"
run_bad
has "$RUN_OUT" "not https"
redirect "$LATEST" "$LATEST"
: > "$FAKE_LOG"
run_bad
has "$RUN_OUT" "too many redirects"
eq "$(asked "$LATEST")" 6 "requests when the latest release leads to itself"
latest v0.1.0
redirect "$REPO/releases/download/v0.1.0/safepit-linux-amd64" "http://files.example.com/safepit-linux-amd64"
run_bad
has "$RUN_OUT" "failed to download $REPO/releases/download/v0.1.0/safepit-linux-amd64"
redirect "$REPO/releases/download/v0.1.0/safepit-linux-amd64" "$REPO/releases/download/v0.1.0/safepit-linux-amd64"
: > "$FAKE_LOG"
run_bad
eq "$(asked safepit-linux-amd64)" 6 "requests in a redirect loop"
installed 0.2.0
ok "GitHub: bad files, tags and redirects keep the installed sp"

echo "all install-cli.sh tests passed"
