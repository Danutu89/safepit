#!/bin/sh
# Test scripts/install.sh on a development machine (macOS/Linux) without
# touching the system: a loopback HTTP server, temporary SAFEPIT_INSTALL_ROOT
# prefixes and fake uname/systemctl/sudo/safepit through PATH.
#
# Run with:  sh scripts/test-install.sh
#            SAFEPIT_TEST_SH=/bin/dash /bin/dash scripts/test-install.sh

set -eu

ROOT=$(cd "$(dirname "$0")/.." && pwd)
INSTALL="$ROOT/scripts/install.sh"
TEST_SH="${SAFEPIT_TEST_SH:-sh}"

command -v python3 >/dev/null 2>&1 || { echo "SKIP: python3 is needed for the loopback HTTP server" >&2; exit 0; }

WORK=$(mktemp -d "${TMPDIR:-/tmp}/safepit-test-install.XXXXXX")
SERVER_PIDS=""
FAKE_SAFEPIT_LOG="$WORK/safepit.log"
FAKE_SYSTEMCTL_LOG="$WORK/systemctl.log"
FAKE_SUDO_LOG="$WORK/sudo.log"
export FAKE_SAFEPIT_LOG FAKE_SYSTEMCTL_LOG FAKE_SUDO_LOG

cleanup() {
  for p in $SERVER_PIDS; do
    kill "$p" 2>/dev/null || true
  done
  rm -rf "$WORK"
}
trap cleanup EXIT
trap 'exit 130' HUP INT TERM

fail() {
  printf 'FAIL: %s\n' "$*" >&2
  if [ -n "${RUN_OUT:-}" ] && [ -f "$RUN_OUT" ]; then
    printf -- '--- last output (%s) ---\n' "$RUN_OUT" >&2
    cat "$RUN_OUT" >&2
  fi
  exit 1
}

ok() {
  printf 'ok - %s\n' "$*"
}

assert_file() {
  [ -f "$1" ] || fail "expected file to exist: $1"
}

assert_no_file() {
  [ ! -e "$1" ] || fail "expected file NOT to exist: $1"
}

assert_dir() {
  [ -d "$1" ] || fail "expected directory to exist: $1"
}

assert_contains() {
  file=$1
  needle=$2
  grep -F -- "$needle" "$file" >/dev/null 2>&1 || fail "expected '$needle' in $file"
}

assert_not_contains() {
  file=$1
  needle=$2
  if grep -F -- "$needle" "$file" >/dev/null 2>&1; then
    fail "did NOT expect '$needle' in $file"
  fi
}

assert_eq() {
  [ "$1" = "$2" ] || fail "$3: got '$1', want '$2'"
}

mode_of() {
  if stat -c '%a' "$1" >/dev/null 2>&1; then
    stat -c '%a' "$1"
  else
    stat -f '%Lp' "$1"
  fi
}

reset_logs() {
  : > "$FAKE_SAFEPIT_LOG"
  : > "$FAKE_SYSTEMCTL_LOG"
  : > "$FAKE_SUDO_LOG"
}

# --- fixtures -----------------------------------------------------------

FAKEBIN="$WORK/bin"
mkdir -p "$FAKEBIN"
cat > "$FAKEBIN/uname" <<'EOF'
#!/bin/sh
case "${1:-}" in
  -s) echo Linux ;;
  -m) echo "${FAKE_ARCH:-x86_64}" ;;
  *) echo Linux ;;
esac
EOF
cat > "$FAKEBIN/systemctl" <<'EOF'
#!/bin/sh
# Keeps which units are enabled and running under the prefix, with the real
# systemctl's habits: "disable" takes no globs and says so with exit code 0,
# "stop" takes them, "enable --now" does not restart a running unit.
printf 'systemctl %s\n' "$*" >> "${FAKE_SYSTEMCTL_LOG:-/dev/null}"
# Without dbus only root reaches the real one; sudo below sets the variable.
if [ -n "${FAKE_SYSTEMCTL_ROOT_ONLY:-}" ] && [ -z "${FAKE_AS_ROOT:-}" ]; then
  echo "Failed to connect to bus: No such file or directory" >&2
  exit 1
fi
state="$SAFEPIT_INSTALL_ROOT/fake-systemd"
mkdir -p "$state/enabled" "$state/active"
cmd=$1
shift
now=0
units=""
for a; do
  case "$a" in
    --now) now=1 ;;
    -*) ;;
    *) units="$units $a" ;;
  esac
done
set -f
rc=0
case "$cmd" in
  enable)
    for u in $units; do
      : > "$state/enabled/$u"
      if [ "$now" -eq 1 ] && [ -z "${FAKE_SYSTEMCTL_CRASH:-}" ] && [ ! -e "$state/active/$u" ]; then
        echo started > "$state/active/$u"
      fi
    done
    ;;
  disable)
    for u in $units; do
      case "$u" in
        *'*'*) echo "Glob pattern passed to disable, but globs are not supported for this." >&2; continue ;;
        *@.service) set +f; rm -f "$state/enabled/${u%.service}"*; set -f; continue ;;
      esac
      [ -e "$state/enabled/$u" ] || rc=5
      rm -f "$state/enabled/$u"
      [ "$now" -eq 0 ] || rm -f "$state/active/$u"
    done
    ;;
  stop)
    set +f
    for u in $units; do (cd "$state/active" && rm -f $u); done
    ;;
  is-active)
    for u in $units; do [ -e "$state/active/$u" ] || rc=3; done
    ;;
  list-units)
    set +f
    cd "$state/active"
    for u in $units; do
      for f in $u; do [ ! -e "$f" ] || echo "$f loaded active running fake"; done
    done
    ;;
esac
exit "$rc"
EOF
# The installer waits whole seconds for a service to settle; tests do not.
cat > "$FAKEBIN/sleep" <<'EOF'
#!/bin/sh
[ "$1" = 1 ] || exec /bin/sleep "$@"
EOF
chmod +x "$FAKEBIN/sleep"
cat > "$FAKEBIN/sudo" <<'EOF'
#!/bin/sh
printf 'sudo %s\n' "$*" >> "${FAKE_SUDO_LOG:-/dev/null}"
export FAKE_AS_ROOT=1
exec "$@"
EOF
chmod +x "$FAKEBIN/uname" "$FAKEBIN/systemctl" "$FAKEBIN/sudo"
PATH="$FAKEBIN:$PATH"
export PATH
export FAKE_ARCH=x86_64

mkdir -p "$WORK/srv" "$WORK/srv2" "$WORK/srvbad"
mk_binary() {
  target=$1
  label=$2
  cat > "$target" <<EOF
#!/bin/sh
printf 'Safepit %s\n' "\$*" >> "\${FAKE_SAFEPIT_LOG:-/dev/null}"
printf '%s\n' "\$0" >> "$WORK/safepit.paths"
if [ "\$1" = "\${FAKE_SAFEPIT_SIGNAL_AT:-}" ]; then
  kill -TERM "\$PPID"
  exit 0
fi
case "\$1" in
  version) echo "safepit $label" ;;
  doctor)
    present=missing
    [ ! -d "\$3" ] || present=present
    echo "doctor: fake $label \$* (data dir \$present)"
    exit "\${FAKE_DOCTOR_RC:-0}"
    ;;
  *) exit 0 ;;
esac
EOF
  chmod 0755 "$target"
}
mk_binary "$WORK/srv/safepit-linux-amd64" "0.1.0-test-amd64"
mk_binary "$WORK/srv/safepit-linux-arm64" "0.1.0-test-arm64"
mk_binary "$WORK/srv2/safepit-linux-amd64" "0.2.0-test-amd64"
mk_binary "$WORK/srv2/safepit-linux-arm64" "0.2.0-test-arm64"
cp "$WORK/srv/safepit-linux-amd64" "$WORK/srvbad/safepit-linux-amd64"
cp "$WORK/srv/safepit-linux-arm64" "$WORK/srvbad/safepit-linux-arm64"
for s in "$WORK/srv" "$WORK/srv2"; do
  cp "$ROOT"/deploy/systemd/*.service "$s/"
  (
    cd "$s"
    if command -v sha256sum >/dev/null 2>&1; then
      sha256sum safepit-linux-amd64 safepit-linux-arm64 safepit-server.service safepit-node.service 'safepit-gateway@.service' > SHA256SUMS
    else
      shasum -a 256 safepit-linux-amd64 safepit-linux-arm64 safepit-server.service safepit-node.service 'safepit-gateway@.service' > SHA256SUMS
    fi
  )
done
# Corrupted binary with valid-looking sums from the good release.
cp "$WORK/srv/SHA256SUMS" "$WORK/srvbad/SHA256SUMS"
cp "$ROOT"/deploy/systemd/*.service "$WORK/srvbad/"
printf '#!/bin/sh\necho corrupted\n' > "$WORK/srvbad/safepit-linux-amd64"

cat > "$WORK/server.py" <<'EOF'
import http.server
import socketserver
import sys

class Handler(http.server.SimpleHTTPRequestHandler):
    def __init__(self, *args, **kwargs):
        super().__init__(*args, directory=sys.argv[1], **kwargs)
    def log_message(self, *args):
        pass

class Server(socketserver.ThreadingTCPServer):
    allow_reuse_address = True

with Server(("127.0.0.1", 0), Handler) as srv:
    with open(sys.argv[2], "w") as f:
        f.write(str(srv.server_address[1]))
    srv.serve_forever()
EOF

start_server() {
  dir=$1
  portfile=$2
  rm -f "$portfile"
  python3 "$WORK/server.py" "$dir" "$portfile" >"$WORK/server.log" 2>&1 &
  SERVER_PIDS="$SERVER_PIDS $!"
  i=0
  while [ ! -s "$portfile" ] && [ "$i" -lt 100 ]; do
    sleep 0.1
    i=$((i + 1))
  done
  if [ ! -s "$portfile" ]; then
    cat "$WORK/server.log" >&2 || true
    fail "HTTP server did not start for $dir"
  fi
  SERVER_PORT=$(cat "$portfile")
}
start_server "$WORK/srv" "$WORK/port1"
URL1="http://127.0.0.1:$SERVER_PORT"
start_server "$WORK/srv2" "$WORK/port2"
URL2="http://127.0.0.1:$SERVER_PORT"
start_server "$WORK/srvbad" "$WORK/port3"
URLBAD="http://127.0.0.1:$SERVER_PORT"

COUNTER=0
new_prefix() {
  COUNTER=$((COUNTER + 1))
  PREFIX="$WORK/prefix.$COUNTER"
  mkdir -p "$PREFIX"
  export SAFEPIT_INSTALL_ROOT="$PREFIX"
  export SAFEPIT_DOWNLOAD_URL="$URL1"
  reset_logs
}

fake_systemd() {
  mkdir -p "$PREFIX/run/systemd/system"
}

run_sp() {
  RUN_OUT="$WORK/last.out"
  set +e
  "$TEST_SH" "$INSTALL" "$@" > "$RUN_OUT" 2>&1
  RUN_RC=$?
  set -e
}

# --- 1. help ------------------------------------------------------------
new_prefix
run_sp --help
assert_eq "$RUN_RC" "0" "--help exit code"
assert_contains "$RUN_OUT" "Safepit installer"
ok "help"

# --- 2. both architectures, default mode, version and doctor shown ------
new_prefix
export FAKE_ARCH=x86_64
run_sp
assert_eq "$RUN_RC" "0" "amd64 install exit code"
assert_file "$PREFIX/usr/local/bin/sp"
cmp "$PREFIX/usr/local/bin/sp" "$WORK/srv/safepit-linux-amd64" || fail "installed amd64 binary differs"
assert_contains "$RUN_OUT" "safepit 0.1.0-test-amd64"
assert_contains "$RUN_OUT" "doctor: fake 0.1.0-test-amd64"
assert_no_file "$PREFIX/etc/safepit/server.env"
assert_no_file "$PREFIX/etc/systemd/system/safepit-server.service"
assert_no_file "$PREFIX/var/lib/safepit"
[ ! -s "$FAKE_SUDO_LOG" ] || fail "sudo must not be called for a writable prefix"
ok "default install (amd64), version and doctor output"

new_prefix
export FAKE_ARCH=aarch64
run_sp
assert_eq "$RUN_RC" "0" "arm64 install exit code"
cmp "$PREFIX/usr/local/bin/sp" "$WORK/srv/safepit-linux-arm64" || fail "installed arm64 binary differs"
assert_contains "$RUN_OUT" "safepit 0.1.0-test-arm64"
export FAKE_ARCH=x86_64
ok "default install (arm64)"

# --- 3. missing URL / plain http refused --------------------------------
new_prefix
unset SAFEPIT_DOWNLOAD_URL
run_sp
assert_eq "$RUN_RC" "1" "missing URL exit code"
assert_contains "$RUN_OUT" "SAFEPIT_DOWNLOAD_URL is not set"
assert_no_file "$PREFIX/usr/local/bin/sp"
export SAFEPIT_DOWNLOAD_URL="$URL1"
ok "missing SAFEPIT_DOWNLOAD_URL is a clear error"

new_prefix
export SAFEPIT_DOWNLOAD_URL="http://example.com/release"
run_sp
assert_eq "$RUN_RC" "1" "plain http exit code"
assert_contains "$RUN_OUT" "must use https://"
assert_no_file "$PREFIX/usr/local/bin/sp"
export SAFEPIT_DOWNLOAD_URL="$URL1"
ok "plain http download URL refused"

# --- 4. --server installs units, env 0600, data dir ---------------------
new_prefix
fake_systemd
run_sp --server
assert_eq "$RUN_RC" "0" "--server exit code"
assert_file "$PREFIX/usr/local/bin/sp"
assert_file "$PREFIX/etc/systemd/system/safepit-server.service"
assert_file "$PREFIX/etc/systemd/system/safepit-gateway@.service"
assert_no_file "$PREFIX/etc/systemd/system/safepit-node.service"
assert_file "$PREFIX/etc/safepit/server.env"
assert_file "$PREFIX/etc/safepit/gateway.env"
assert_eq "$(mode_of "$PREFIX/etc/safepit/server.env")" "600" "server.env mode"
assert_eq "$(mode_of "$PREFIX/etc/safepit/gateway.env")" "600" "gateway.env mode"
assert_contains "$PREFIX/etc/safepit/server.env" "SAFEPIT_DATA_DIR=/var/lib/safepit"
assert_contains "$PREFIX/etc/safepit/server.env" "SAFEPIT_RUNTIME=auto"
assert_dir "$PREFIX/var/lib/safepit"
assert_contains "$FAKE_SYSTEMCTL_LOG" "systemctl daemon-reload"
assert_contains "$FAKE_SYSTEMCTL_LOG" "systemctl enable --now safepit-server.service"
assert_contains "$RUN_OUT" "enabled and started safepit-server.service"
[ ! -s "$FAKE_SUDO_LOG" ] || fail "sudo must not be called for a writable prefix"
ok "--server installs units and configuration"

# --- 5. re-run upgrades in place and keeps env files --------------------
printf '\nCUSTOM_KEEP=1\n' >> "$PREFIX/etc/safepit/server.env"
printf '\nCUSTOM_GATEWAY=1\n' >> "$PREFIX/etc/safepit/gateway.env"
reset_logs
export SAFEPIT_DOWNLOAD_URL="$URL2"
run_sp --server
assert_eq "$RUN_RC" "0" "upgrade --server exit code"
assert_contains "$PREFIX/etc/safepit/server.env" "CUSTOM_KEEP=1"
assert_contains "$PREFIX/etc/safepit/gateway.env" "CUSTOM_GATEWAY=1"
cmp "$PREFIX/usr/local/bin/sp" "$WORK/srv2/safepit-linux-amd64" || fail "binary was not upgraded"
assert_contains "$RUN_OUT" "keeping existing configuration"
export SAFEPIT_DOWNLOAD_URL="$URL1"
ok "re-run --server upgrades binary and keeps env files"

# --- 6. --join with token from env --------------------------------------
TOKEN="spj_env_secret_token_12345"
new_prefix
fake_systemd
export SAFEPIT_JOIN_TOKEN="$TOKEN"
run_sp --join "https://safepit.example.com"
unset SAFEPIT_JOIN_TOKEN
assert_eq "$RUN_RC" "0" "--join env token exit code"
assert_file "$PREFIX/etc/systemd/system/safepit-node.service"
assert_file "$PREFIX/etc/safepit/node.env"
assert_eq "$(mode_of "$PREFIX/etc/safepit/node.env")" "600" "node.env mode"
assert_contains "$PREFIX/etc/safepit/node.env" "SAFEPIT_JOIN_TOKEN=$TOKEN"
assert_contains "$PREFIX/etc/safepit/node.env" "SAFEPIT_GATEWAY_URL=https://safepit.example.com"
assert_contains "$PREFIX/etc/safepit/node.env" "SAFEPIT_DATA_DIR=/var/lib/safepit-node"
assert_dir "$PREFIX/var/lib/safepit-node"
assert_contains "$FAKE_SYSTEMCTL_LOG" "systemctl enable --now safepit-node.service"
assert_not_contains "$RUN_OUT" "$TOKEN"
assert_not_contains "$FAKE_SYSTEMCTL_LOG" "$TOKEN"
assert_not_contains "$FAKE_SAFEPIT_LOG" "$TOKEN"
assert_not_contains "$FAKE_SUDO_LOG" "$TOKEN"
ok "--join with token from SAFEPIT_JOIN_TOKEN (never in argv or output)"

# --- 7. --join upgrade without re-supplying the token, keeps node.env ---
printf '\nCUSTOM_NODE=1\n' >> "$PREFIX/etc/safepit/node.env"
reset_logs
export SAFEPIT_DOWNLOAD_URL="$URL2"
run_sp --join "https://safepit.example.com"
assert_eq "$RUN_RC" "0" "upgrade --join exit code"
assert_contains "$PREFIX/etc/safepit/node.env" "CUSTOM_NODE=1"
assert_contains "$PREFIX/etc/safepit/node.env" "SAFEPIT_JOIN_TOKEN=$TOKEN"
cmp "$PREFIX/usr/local/bin/sp" "$WORK/srv2/safepit-linux-amd64" || fail "node binary was not upgraded"
assert_contains "$RUN_OUT" "keeping existing configuration"
export SAFEPIT_DOWNLOAD_URL="$URL1"
ok "re-run --join upgrades binary and keeps node.env"

# --- 8. --join with token from a file -----------------------------------
TOKEN2="spj_file_secret_token_67890"
new_prefix
fake_systemd
printf '%s\n' "$TOKEN2" > "$WORK/token.txt"
chmod 0600 "$WORK/token.txt"
run_sp --join "https://safepit.example.com" --join-token-file "$WORK/token.txt"
assert_eq "$RUN_RC" "0" "--join token file exit code"
assert_file "$PREFIX/etc/safepit/node.env"
assert_contains "$PREFIX/etc/safepit/node.env" "SAFEPIT_JOIN_TOKEN=$TOKEN2"
assert_contains "$PREFIX/etc/safepit/node.env" "SAFEPIT_GATEWAY_URL=https://safepit.example.com"
assert_not_contains "$RUN_OUT" "$TOKEN2"
assert_not_contains "$FAKE_SYSTEMCTL_LOG" "$TOKEN2"
assert_not_contains "$FAKE_SAFEPIT_LOG" "$TOKEN2"
assert_not_contains "$FAKE_SUDO_LOG" "$TOKEN2"
ok "--join with token from --join-token-file (never in argv or output)"

# --- 9. --join without a token is refused before installing -------------
new_prefix
fake_systemd
unset SAFEPIT_JOIN_TOKEN SAFEPIT_JOIN_TOKEN_FILE
run_sp --join "https://safepit.example.com"
assert_eq "$RUN_RC" "1" "--join missing token exit code"
assert_contains "$RUN_OUT" "join token"
assert_no_file "$PREFIX/usr/local/bin/sp"
assert_no_file "$PREFIX/etc/safepit/node.env"
ok "--join without a token fails clearly"

# --- 10. corrupted binary leaves the old version in place ---------------
new_prefix
fake_systemd
run_sp --server
assert_eq "$RUN_RC" "0" "pre-corrupt install exit code"
cp "$PREFIX/usr/local/bin/sp" "$WORK/old-safepit"
printf '\nKEEP_CONFIG=1\n' >> "$PREFIX/etc/safepit/server.env"
reset_logs
export SAFEPIT_DOWNLOAD_URL="$URLBAD"
run_sp --server
assert_eq "$RUN_RC" "1" "corrupt binary exit code"
assert_contains "$RUN_OUT" "checksum mismatch"
cmp "$PREFIX/usr/local/bin/sp" "$WORK/old-safepit" || fail "old binary was replaced despite checksum mismatch"
assert_contains "$PREFIX/etc/safepit/server.env" "KEEP_CONFIG=1"
for leftover in "$PREFIX/usr/local/bin"/safepit.tmp.*; do
  [ -e "$leftover" ] && fail "temporary binary left behind: $leftover"
done
export SAFEPIT_DOWNLOAD_URL="$URL1"
ok "corrupted binary refused; old binary and config kept"

# --- 11. truncated script runs nothing ----------------------------------
SIZE=$(wc -c < "$INSTALL" | tr -d ' ')
MAIN_LINE=$(awk '/^main\(\) \{/ { print NR; exit }' "$INSTALL")
MAIN_BYTE=$(head -n "$MAIN_LINE" "$INSTALL" | wc -c | tr -d ' ')
for cut in $((MAIN_BYTE + 50)) $((MAIN_BYTE + 400)) $((SIZE / 2)) $((SIZE - 25)) $((SIZE - 6)); do
  new_prefix
  fake_systemd
  TRUNC="$WORK/trunc.$cut.sh"
  dd if="$INSTALL" of="$TRUNC" bs=1 count="$cut" 2>/dev/null || fail "dd truncate $cut"
  RUN_OUT="$WORK/last.out"
  set +e
  "$TEST_SH" "$TRUNC" --server > "$RUN_OUT" 2>&1
  RUN_RC=$?
  set -e
  [ "$RUN_RC" -ne 0 ] || fail "truncated script at byte $cut exited 0"
  assert_no_file "$PREFIX/usr/local/bin/sp"
  assert_no_file "$PREFIX/etc/systemd/system/safepit-server.service"
  assert_no_file "$PREFIX/etc/safepit/server.env"
  [ ! -s "$FAKE_SAFEPIT_LOG" ] || fail "truncated script at byte $cut ran Safepit"
  [ ! -s "$FAKE_SYSTEMCTL_LOG" ] || fail "truncated script at byte $cut ran systemctl"
done
ok "truncated installer at 5 points runs nothing"

# --- 12. no systemd: clear error, binary still installs -----------------
new_prefix
run_sp --server
assert_eq "$RUN_RC" "1" "no systemd exit code"
assert_contains "$RUN_OUT" "systemd is not available"
assert_contains "$RUN_OUT" "$PREFIX/usr/local/bin/sp"
assert_file "$PREFIX/usr/local/bin/sp"
assert_no_file "$PREFIX/etc/systemd/system/safepit-server.service"
assert_no_file "$PREFIX/etc/safepit/server.env"
assert_no_file "$PREFIX/var/lib/safepit"
ok "without systemd: clear error and binary still installed"

# --- 13. uninstall removes binary and units, keeps data and config ------
new_prefix
fake_systemd
run_sp --server
assert_eq "$RUN_RC" "0" "pre-uninstall install exit code"
mkdir -p "$PREFIX/var/lib/safepit"
printf 'important data\n' > "$PREFIX/var/lib/safepit/data.marker"
reset_logs
unset SAFEPIT_DOWNLOAD_URL
run_sp --uninstall
assert_eq "$RUN_RC" "0" "uninstall exit code"
assert_no_file "$PREFIX/usr/local/bin/sp"
assert_no_file "$PREFIX/etc/systemd/system/safepit-server.service"
assert_no_file "$PREFIX/etc/systemd/system/safepit-gateway@.service"
assert_file "$PREFIX/etc/safepit/server.env"
assert_file "$PREFIX/var/lib/safepit/data.marker"
assert_contains "$RUN_OUT" "kept data"
assert_contains "$RUN_OUT" "$PREFIX/var/lib/safepit"
# Together they fail on a machine that has only one, and both go on running.
for unit in safepit-server.service safepit-node.service; do
  grep -qx "systemctl disable --now $unit" "$FAKE_SYSTEMCTL_LOG" || fail "uninstall does not stop $unit by itself"
done
assert_contains "$FAKE_SYSTEMCTL_LOG" "systemctl daemon-reload"
# The VMs the stopped node left running for its next start go too.
assert_contains "$FAKE_SAFEPIT_LOG" "Safepit node stop-sandboxes --data-dir $PREFIX/var/lib/safepit"
[ ! -s "$FAKE_SUDO_LOG" ] || fail "sudo must not be called for a writable prefix"
ok "--uninstall removes binary and units, keeps data and config"

# --- 14. uninstall on a prefix with only data still works ----------------
new_prefix
unset SAFEPIT_DOWNLOAD_URL
run_sp --uninstall
assert_eq "$RUN_RC" "0" "empty uninstall exit code"
assert_contains "$RUN_OUT" "nothing installed"
ok "--uninstall is quiet when nothing is installed"


# --- 15. downloads never leave https through a redirect -----------------
# $1 = release URL to redirect to, $2 = port file, $3 (optional) = PEM with
# certificate and key: serve https instead of http.
cat > "$WORK/redirect.py" <<'EOF'
import http.server
import ssl
import sys

class Handler(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        self.send_response(302)
        self.send_header("Location", sys.argv[1] + self.path)
        self.send_header("Content-Length", "0")
        self.end_headers()
    def log_message(self, *args):
        pass

srv = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Handler)
if len(sys.argv) > 3:
    ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    ctx.load_cert_chain(sys.argv[3])
    srv.socket = ctx.wrap_socket(srv.socket, server_side=True)
with open(sys.argv[2], "w") as f:
    f.write(str(srv.server_address[1]))
srv.serve_forever()
EOF
start_redirect() {
  portfile="$WORK/port.redirect.$1"
  shift
  python3 "$WORK/redirect.py" "$URL1" "$portfile" "$@" >"$WORK/redirect.log" 2>&1 &
  SERVER_PIDS="$SERVER_PIDS $!"
  i=0
  while [ ! -s "$portfile" ] && [ "$i" -lt 100 ]; do
    sleep 0.1
    i=$((i + 1))
  done
  [ -s "$portfile" ] || fail "redirect server did not start: $(cat "$WORK/redirect.log")"
  SERVER_PORT=$(cat "$portfile")
}

if command -v openssl >/dev/null 2>&1; then
  cat > "$WORK/openssl.cnf" <<'EOF'
[req]
distinguished_name = dn
x509_extensions = ext
prompt = no
[dn]
CN = localhost
[ext]
subjectAltName = DNS:localhost
basicConstraints = critical,CA:TRUE
EOF
  openssl req -x509 -newkey rsa:2048 -nodes -days 2 -config "$WORK/openssl.cnf" \
    -keyout "$WORK/tls.key" -out "$WORK/tls.crt" >/dev/null 2>&1 || fail "openssl could not make a test certificate"
  cat "$WORK/tls.crt" "$WORK/tls.key" > "$WORK/tls.pem"
  start_redirect https "$WORK/tls.pem"
  new_prefix
  export SAFEPIT_DOWNLOAD_URL="https://localhost:$SERVER_PORT"
  export CURL_CA_BUNDLE="$WORK/tls.crt"
  # The certificate must be accepted, or the refusal below proves nothing.
  curl -fsS -o /dev/null "$SAFEPIT_DOWNLOAD_URL/SHA256SUMS" || fail "test https server is not reachable"
  run_sp
  unset CURL_CA_BUNDLE
  assert_eq "$RUN_RC" "1" "https to http redirect exit code"
  assert_contains "$RUN_OUT" "failed to download"
  assert_no_file "$PREFIX/usr/local/bin/sp"
  [ ! -s "$FAKE_SAFEPIT_LOG" ] || fail "a binary fetched over a downgraded connection was run"
  ok "https download redirected to plain http is refused"
else
  echo "SKIP: openssl is missing, the https to http redirect was not tested" >&2
fi

start_redirect http
URLREDIR="http://127.0.0.1:$SERVER_PORT"

# The same tools as now, but without curl.
NOCURL="$WORK/nocurl"
mkdir -p "$NOCURL"
OLD_IFS=$IFS
IFS=:
for d in $PATH; do
  [ "$d" != "$FAKEBIN" ] && [ -d "$d" ] || continue
  for f in "$d"/*; do
    n=${f##*/}
    [ "$n" = curl ] || [ -e "$NOCURL/$n" ] || [ ! -x "$f" ] || ln -s "$f" "$NOCURL/$n"
  done
done
IFS=$OLD_IFS
WITH_CURL=$PATH
new_prefix
PATH="$FAKEBIN:$NOCURL"
command -v curl >/dev/null 2>&1 && fail "curl is still in PATH"
if ! command -v wget >/dev/null 2>&1; then
  run_sp
  assert_eq "$RUN_RC" "1" "no download tool exit code"
  assert_contains "$RUN_OUT" "need curl"
  ok "without curl and wget: clear error"
elif wget --help 2>&1 | grep -q -e --max-redirect; then
  run_sp
  assert_eq "$RUN_RC" "0" "wget install exit code"
  assert_file "$PREFIX/usr/local/bin/sp"
  new_prefix
  export SAFEPIT_DOWNLOAD_URL="$URLREDIR"
  run_sp
  assert_eq "$RUN_RC" "1" "wget redirect exit code"
  assert_no_file "$PREFIX/usr/local/bin/sp"
  ok "GNU wget installs and refuses redirects"
else
  run_sp
  assert_eq "$RUN_RC" "1" "busybox wget exit code"
  assert_contains "$RUN_OUT" "install curl"
  assert_no_file "$PREFIX/usr/local/bin/sp"
  ok "a wget that cannot refuse redirects is not used"
fi
PATH=$WITH_CURL

# --- 16. a sudo user re-runs over a root-only /etc/safepit --------------------
# The installer creates /etc/safepit as 0700 root, so a plain [ -f ] by a normal
# user says the env files are missing. The fake sudo opens the directory only
# for the command it runs.
if [ "$(id -u)" -eq 0 ]; then
  echo "SKIP: running as root, the sudo re-run was not tested" >&2
else
  SUDOBIN="$WORK/sudobin"
  mkdir -p "$SUDOBIN"
  cat > "$SUDOBIN/sudo" <<'EOF'
#!/bin/sh
printf 'sudo %s\n' "$*" >> "${FAKE_SUDO_LOG:-/dev/null}"
etc="$SAFEPIT_INSTALL_ROOT/etc/safepit"
[ ! -d "$etc" ] || chmod 0700 "$etc"
FAKE_AS_ROOT=1 "$@"
rc=$?
[ ! -d "$etc" ] || chmod 0000 "$etc"
exit "$rc"
EOF
  chmod +x "$SUDOBIN/sudo"
  WITHOUT_SUDO=$PATH

  new_prefix
  fake_systemd
  run_sp --server
  assert_eq "$RUN_RC" "0" "install before the sudo re-run"
  printf 'SAFEPIT_CLUSTER_SECRET=keepme\n' >> "$PREFIX/etc/safepit/server.env"
  printf 'SAFEPIT_CLUSTER_SECRET=keepme\n' >> "$PREFIX/etc/safepit/gateway.env"
  chmod 0000 "$PREFIX/etc/safepit"
  PATH="$SUDOBIN:$PATH"
  run_sp --server
  PATH=$WITHOUT_SUDO
  chmod 0700 "$PREFIX/etc/safepit"
  assert_eq "$RUN_RC" "0" "sudo re-run --server exit code"
  assert_contains "$PREFIX/etc/safepit/server.env" "SAFEPIT_CLUSTER_SECRET=keepme"
  assert_contains "$PREFIX/etc/safepit/gateway.env" "SAFEPIT_CLUSTER_SECRET=keepme"

  new_prefix
  fake_systemd
  export SAFEPIT_JOIN_TOKEN="$TOKEN2"
  run_sp --join "https://safepit.example.com"
  unset SAFEPIT_JOIN_TOKEN
  assert_eq "$RUN_RC" "0" "join before the sudo re-run"
  chmod 0000 "$PREFIX/etc/safepit"
  PATH="$SUDOBIN:$PATH"
  run_sp --join "https://safepit.example.com"
  PATH=$WITHOUT_SUDO
  chmod 0700 "$PREFIX/etc/safepit"
  assert_eq "$RUN_RC" "0" "sudo re-run --join without the token exit code"
  assert_contains "$PREFIX/etc/safepit/node.env" "SAFEPIT_JOIN_TOKEN=$TOKEN2"
  ok "re-run through sudo keeps the env files it cannot see itself"
fi

# --- 17. nothing is readable by other users, not even for a moment -------
# A cp that notes the mode a file had right after it was created.
CPBIN="$WORK/cpbin"
mkdir -p "$CPBIN"
REAL_CP=$(command -v cp)
cat > "$CPBIN/cp" <<EOF
#!/bin/sh
"$REAL_CP" "\$@" || exit 1
for dst; do :; done
ls -ld "\$dst" | awk '{print \$1, \$NF}' >> "$WORK/cp.log"
EOF
chmod +x "$CPBIN/cp"
new_prefix
fake_systemd
: > "$WORK/cp.log"
WITHOUT_CP=$PATH
PATH="$CPBIN:$PATH"
OLD_UMASK=$(umask)
umask 000
run_sp --server
umask "$OLD_UMASK"
PATH=$WITHOUT_CP
assert_eq "$RUN_RC" "0" "install with umask 000 exit code"
assert_contains "$WORK/cp.log" "server.env.tmp"
if grep '\.env\.tmp' "$WORK/cp.log" | grep -v '^-rw-------'; then
  fail "an env file was created with an open mode"
fi
ok "env files are 0600 from the moment they are created"

# --- 18. data directories are private, whatever the caller's umask --------
# They hold the database, cluster-secret, node-token and sandbox disks.
assert_eq "$(mode_of "$PREFIX/var/lib/safepit")" "700" "server data dir mode with umask 000"
assert_eq "$(mode_of "$PREFIX/usr/local/bin")" "755" "bin dir mode with umask 000"
chmod 0755 "$PREFIX/var/lib/safepit"
run_sp --server
assert_eq "$(mode_of "$PREFIX/var/lib/safepit")" "700" "server data dir mode after a re-run"
assert_contains "$RUN_OUT" "was open to other users"
chmod 0750 "$PREFIX/var/lib/safepit"
run_sp --server
assert_eq "$(mode_of "$PREFIX/var/lib/safepit")" "750" "a mode closed to others is left alone"
new_prefix
fake_systemd
export SAFEPIT_JOIN_TOKEN="$TOKEN2"
run_sp --join "https://safepit.example.com"
unset SAFEPIT_JOIN_TOKEN
assert_eq "$(mode_of "$PREFIX/var/lib/safepit-node")" "700" "node data dir mode"
ok "data directories are 0700"

# --- 19. a signal stops the installer -------------------------------------
new_prefix
fake_systemd
TMPDIR_BEFORE=${TMPDIR:-}
mkdir -p "$WORK/sigtmp"
export TMPDIR="$WORK/sigtmp"
export FAKE_SAFEPIT_SIGNAL_AT=version
run_sp --server
unset FAKE_SAFEPIT_SIGNAL_AT
if [ -n "$TMPDIR_BEFORE" ]; then export TMPDIR="$TMPDIR_BEFORE"; else unset TMPDIR; fi
assert_eq "$RUN_RC" "143" "exit code after SIGTERM"
assert_no_file "$PREFIX/usr/local/bin/sp"
assert_no_file "$PREFIX/etc/safepit/server.env"
[ ! -s "$FAKE_SYSTEMCTL_LOG" ] || fail "systemctl was called after SIGTERM"
for leftover in "$WORK/sigtmp"/* "$PREFIX/usr/local/bin"/safepit.tmp.*; do
  [ ! -e "$leftover" ] || fail "left behind after SIGTERM: $leftover"
done
ok "SIGTERM stops the installer and leaves nothing behind"

# --- 20. the downloaded binary is not run from the temporary directory ----
# /tmp is mounted noexec on hardened servers: the check has to run where the
# binary will live.
new_prefix
: > "$WORK/safepit.paths"
run_sp
assert_eq "$RUN_RC" "0" "install exit code"
assert_contains "$WORK/safepit.paths" "$PREFIX/usr/local/bin/sp"
assert_not_contains "$WORK/safepit.paths" "safepit-install."

# A binary with a good checksum that does not run must not replace the old one.
mkdir -p "$WORK/srvbroken"
printf '#!/bin/sh\necho "cannot run here" >&2\nexit 1\n' > "$WORK/srvbroken/safepit-linux-amd64"
(
  cd "$WORK/srvbroken"
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum safepit-linux-amd64 > SHA256SUMS
  else
    shasum -a 256 safepit-linux-amd64 > SHA256SUMS
  fi
)
start_server "$WORK/srvbroken" "$WORK/port4"
export SAFEPIT_DOWNLOAD_URL="http://127.0.0.1:$SERVER_PORT"
run_sp
assert_eq "$RUN_RC" "1" "broken binary exit code"
assert_contains "$RUN_OUT" "cannot run here"
cmp "$PREFIX/usr/local/bin/sp" "$WORK/srv/safepit-linux-amd64" || fail "a binary that does not run replaced the old one"
for leftover in "$PREFIX/usr/local/bin"/safepit.tmp.*; do
  [ ! -e "$leftover" ] || fail "temporary binary left behind: $leftover"
done
export SAFEPIT_DOWNLOAD_URL="$URL1"
ok "the new binary is checked next to its final place"

# --- 21. uninstall also stops HA gateway replicas -------------------------
new_prefix
fake_systemd
run_sp --server
assert_eq "$RUN_RC" "0" "install before the replica uninstall"
systemctl enable --now safepit-gateway@1.service safepit-gateway@2.service
run_sp --uninstall
assert_eq "$RUN_RC" "0" "uninstall with replicas exit code"
for left in "$PREFIX/fake-systemd/active"/* "$PREFIX/fake-systemd/enabled"/*; do
  [ ! -e "$left" ] || fail "still there after uninstall: ${left#"$PREFIX/fake-systemd/"}"
done
ok "--uninstall stops and disables gateway replicas"

# --- 22. upgrade while services run ---------------------------------------
# "enable --now" leaves a running service on the old binary, and restarting
# it ends its sandboxes: the installer must say so and leave the choice.
new_prefix
fake_systemd
run_sp --server
assert_eq "$RUN_RC" "0" "install before the running upgrade"
assert_contains "$RUN_OUT" "enabled and started safepit-server.service"
assert_not_contains "$RUN_OUT" "previous version"
systemctl enable --now safepit-gateway@1.service safepit-gateway@2.service
export SAFEPIT_DOWNLOAD_URL="$URL2"
run_sp --server
assert_eq "$RUN_RC" "0" "upgrade over a running server exit code"
assert_not_contains "$RUN_OUT" "enabled and started safepit-server.service"
assert_contains "$RUN_OUT" "safepit-server.service still runs the previous version"
assert_contains "$RUN_OUT" "systemctl restart safepit-server.service"
assert_contains "$RUN_OUT" "systemctl restart safepit-gateway@1.service"
assert_contains "$RUN_OUT" "systemctl restart safepit-gateway@2.service"
assert_not_contains "$FAKE_SYSTEMCTL_LOG" "systemctl restart"
run_sp
assert_eq "$RUN_RC" "0" "binary-only upgrade over a running server exit code"
assert_contains "$RUN_OUT" "safepit-server.service still runs the previous version"
ok "an upgrade says which services still run the previous version"

# --- 23. doctor sees what the service will use ----------------------------
new_prefix
fake_systemd
run_sp --server
assert_contains "$RUN_OUT" "doctor --data-dir $PREFIX/var/lib/safepit --runtime auto (data dir present)"
sed -e 's|^SAFEPIT_DATA_DIR=.*|SAFEPIT_DATA_DIR="/srv/safepit data"|' -e 's|^SAFEPIT_RUNTIME=.*|SAFEPIT_RUNTIME=gvisor|' \
  "$PREFIX/etc/safepit/server.env" > "$WORK/server.env"
cp "$WORK/server.env" "$PREFIX/etc/safepit/server.env"
run_sp --server
assert_contains "$RUN_OUT" "doctor --data-dir $PREFIX/srv/safepit data --runtime gvisor"
run_sp
assert_contains "$RUN_OUT" "doctor --data-dir $PREFIX/srv/safepit data --runtime gvisor"
ok "doctor checks the data directory and runtime of the env file, after they exist"

for line in 'SAFEPIT_NO_JAILER=1' 'SAFEPIT_NO_JAILER="true"' 'SAFEPIT_EXTRA_ARGS=-v --no-jailer'; do
  new_prefix
  fake_systemd
  run_sp --server
  assert_not_contains "$RUN_OUT" "no-jailer"
  { grep -v "^${line%%=*}=" "$PREFIX/etc/safepit/server.env"; printf '%s\n' "$line"; } > "$WORK/server.env"
  cp "$WORK/server.env" "$PREFIX/etc/safepit/server.env"
  run_sp --server
  assert_contains "$RUN_OUT" "doctor --data-dir $PREFIX/var/lib/safepit --runtime auto --no-jailer"
done
for line in 'SAFEPIT_NO_JAILER=0' 'SAFEPIT_NO_JAILER=' 'SAFEPIT_EXTRA_ARGS=--no-jailer=false'; do
  { grep -v "^${line%%=*}=" "$PREFIX/etc/safepit/server.env" | grep -v '^SAFEPIT_EXTRA_ARGS='; printf '%s\n' "$line"; } > "$WORK/server.env"
  cp "$WORK/server.env" "$PREFIX/etc/safepit/server.env"
  run_sp --server
  assert_not_contains "$RUN_OUT" "no-jailer"
done
ok "doctor knows when the node runs Firecracker without its jailer"

# --- 24. a service that does not stay up is an error ----------------------
new_prefix
fake_systemd
export FAKE_SYSTEMCTL_CRASH=1 FAKE_DOCTOR_RC=1
run_sp --server
assert_eq "$RUN_RC" "1" "--server with a service that exits"
assert_not_contains "$RUN_OUT" "enabled and started"
assert_contains "$RUN_OUT" "safepit-server.service does not stay up"
assert_contains "$RUN_OUT" "journalctl -u safepit-server.service"
assert_contains "$RUN_OUT" "no production runtime"
assert_contains "$RUN_OUT" "runsc"
assert_contains "$RUN_OUT" "jailer"
assert_contains "$PREFIX/etc/safepit/server.env" "SAFEPIT_RUNTIME=auto"
new_prefix
fake_systemd
export FAKE_DOCTOR_RC=0
SAFEPIT_JOIN_TOKEN="$TOKEN" run_sp --join "https://safepit.example.com"
unset FAKE_SYSTEMCTL_CRASH FAKE_DOCTOR_RC
assert_eq "$RUN_RC" "1" "--join with a service that exits"
assert_contains "$RUN_OUT" "safepit-node.service does not stay up"
assert_contains "$RUN_OUT" "SAFEPIT_GATEWAY_URL"
assert_not_contains "$RUN_OUT" "no production runtime"
ok "a service that does not stay up fails the install and says why"

# --- 25. URLs with characters that change an env file or shell command ----
# shellcheck disable=SC2016 # literal on purpose
for bad in 'https://safepit.example.com/"x' "https://safepit.example.com/'x" 'https://safepit.example.com/\x' \
  'https://safepit.example.com/$HOME' 'https://safepit.example.com/`id`' 'https://safepit.example.com/<x>'; do
  new_prefix
  fake_systemd
  SAFEPIT_JOIN_TOKEN="$TOKEN" run_sp --join "$bad"
  assert_eq "$RUN_RC" "1" "--join $bad exit code"
  assert_contains "$RUN_OUT" "characters that do not belong in a URL"
  assert_no_file "$PREFIX/usr/local/bin/sp"
done
ok "--join refuses URLs with quotes, backslashes, \$ and the like"

# --- 26. --join over an existing node.env says it was not changed ---------
new_prefix
fake_systemd
SAFEPIT_JOIN_TOKEN="$TOKEN" run_sp --join "https://safepit.example.com"
assert_eq "$RUN_RC" "0" "first --join exit code"
SAFEPIT_JOIN_TOKEN="another-token" run_sp --join "https://other.example.com"
assert_eq "$RUN_RC" "0" "second --join exit code"
assert_contains "$PREFIX/etc/safepit/node.env" "SAFEPIT_GATEWAY_URL=https://safepit.example.com"
assert_contains "$RUN_OUT" "the URL and token given now were not written"
assert_not_contains "$RUN_OUT" "another-token"
ok "--join over an existing node.env says the new URL and token were not used"

# --- 27. units: real flags only, and room for the ones not listed ---------
for unit in "$ROOT"/deploy/systemd/*.service; do
  line=$(grep '^ExecStart=' "$unit")
  for flag in $(printf '%s\n' "$line" | tr ' ' '\n' | sed -n 's/^--\([a-z-]*\).*/\1/p'); do
    grep -q "(\"$flag\"," "$ROOT/cmd/sp/main.go" || fail "$unit passes --$flag, which Safepit does not have"
  done
  # shellcheck disable=SC2016 # literal on purpose
  # Its own word without braces: systemd splits it and drops it when empty.
  case "$line " in
    *' $SAFEPIT_EXTRA_ARGS '*) ;;
    *) fail "$unit has no \$SAFEPIT_EXTRA_ARGS: --tls and the other flags cannot be set without editing the unit" ;;
  esac
  # Env files written by an older installer do not have the variable.
  grep -q '^Environment=SAFEPIT_EXTRA_ARGS=$' "$unit" || fail "$unit has no default for SAFEPIT_EXTRA_ARGS"
done
new_prefix
fake_systemd
run_sp --server
assert_contains "$PREFIX/etc/safepit/server.env" "# SAFEPIT_NO_JAILER=1"
for f in server.env gateway.env; do
  assert_contains "$PREFIX/etc/safepit/$f" "SAFEPIT_EXTRA_ARGS="
  assert_contains "$PREFIX/etc/safepit/$f" "# SAFEPIT_STORE=postgres"
  assert_contains "$PREFIX/etc/safepit/$f" "SAFEPIT_EXTRA_ARGS=--tls=files"
done
new_prefix
fake_systemd
SAFEPIT_JOIN_TOKEN="$TOKEN" run_sp --join "https://safepit.example.com"
assert_contains "$PREFIX/etc/safepit/node.env" "SAFEPIT_EXTRA_ARGS="
assert_contains "$PREFIX/etc/safepit/node.env" "# SAFEPIT_NO_JAILER=1"
ok "units pass only flags Safepit has, plus SAFEPIT_EXTRA_ARGS from the env file"

# --- 28. a normal user cannot ask systemctl without a bus -----------------
# On minimal servers only root reaches systemd; the state of the services
# must be asked through sudo, or a healthy one looks dead.
if [ "$(id -u)" -eq 0 ]; then
  echo "SKIP: running as root, systemctl through sudo was not tested" >&2
else
  new_prefix
  fake_systemd
  mkdir -p "$PREFIX/etc/systemd/system"
  chmod 0555 "$PREFIX/etc/systemd/system"
  cat > "$SUDOBIN/sudo" <<'EOF'
#!/bin/sh
units="$SAFEPIT_INSTALL_ROOT/etc/systemd/system"
chmod 0755 "$units"
FAKE_AS_ROOT=1 "$@"
rc=$?
chmod 0555 "$units"
exit "$rc"
EOF
  export FAKE_SYSTEMCTL_ROOT_ONLY=1
  PATH="$SUDOBIN:$PATH"
  run_sp --server
  assert_eq "$RUN_RC" "0" "--server through sudo without a bus"
  assert_contains "$RUN_OUT" "enabled and started safepit-server.service"
  run_sp --server
  PATH=$WITHOUT_SUDO
  unset FAKE_SYSTEMCTL_ROOT_ONLY
  chmod 0755 "$PREFIX/etc/systemd/system"
  assert_eq "$RUN_RC" "0" "upgrade through sudo without a bus"
  assert_contains "$RUN_OUT" "safepit-server.service still runs the previous version"
  ok "service state is asked through sudo"
fi

# --- 29. no runtime advice when local was chosen --------------------------
new_prefix
fake_systemd
export FAKE_DOCTOR_RC=1
run_sp --server
assert_eq "$RUN_RC" "0" "install before the local runtime run"
sed 's|^SAFEPIT_RUNTIME=.*|SAFEPIT_RUNTIME=local|' "$PREFIX/etc/safepit/server.env" > "$WORK/server.env"
cp "$WORK/server.env" "$PREFIX/etc/safepit/server.env"
systemctl disable --now safepit-server.service
FAKE_SYSTEMCTL_CRASH=1 run_sp --server
# Some shells keep an assignment made before a function.
unset FAKE_DOCTOR_RC FAKE_SYSTEMCTL_CRASH
assert_eq "$RUN_RC" "1" "--server with local and a service that exits"
assert_contains "$RUN_OUT" "safepit-server.service does not stay up"
assert_not_contains "$RUN_OUT" "refuses to start without one"
ok "SAFEPIT_RUNTIME=local is not blamed on a missing production runtime"

# --- 30. k3s manifests: only flags and env variables Safepit reads ------------
for m in "$ROOT"/deploy/k3s/*.yaml; do
  # shellcheck disable=SC2013 # one name per word
  for flag in $(sed -n 's/^ *- --\([a-z-]*\).*/\1/p' "$m"); do
    grep -q "(\"$flag\"," "$ROOT/cmd/sp/main.go" || fail "$m passes --$flag, which Safepit does not have"
  done
  # shellcheck disable=SC2013 # one name per word
  for var in $(sed -n 's/^ *- name: \([A-Z][A-Z0-9_]*\)$/\1/p' "$m"); do
    grep -q "\$($var)" "$m" || grep -rq "Getenv(\"$var\")" "$ROOT/cmd" "$ROOT/internal" ||
      fail "$m sets $var, which Safepit never reads"
  done
done
# Without --ha replicas do not share quota, rate limits or node tokens.
assert_contains "$ROOT/deploy/k3s/gateway.yaml" "- --ha"
# Traefik asks whether a replica takes requests, the kubelet whether it lives.
assert_contains "$ROOT/deploy/k3s/gateway.yaml" "path: /readyz"
assert_contains "$ROOT/deploy/k3s/gateway.yaml" "path: /healthz"
assert_contains "$ROOT/deploy/k3s/gateway.yaml" "maxUnavailable: 0"
# The default id is the hostname, which in a DaemonSet is a new pod name each time.
assert_contains "$ROOT/deploy/k3s/node.yaml" "- --id=\$(NODE_NAME)"
ok "k3s manifests use only flags and variables Safepit reads"

# --- 31. plain http only reaches this machine -----------------------------
# "localhost:x@host" is a password for another host, not a port.
for bad in "http://localhost:x@127.0.0.1:${URL1##*:}" "http://127.0.0.1:80@localhost:${URL1##*:}" \
  "http://[::1]:x@127.0.0.1:${URL1##*:}" 'http://localhost:80a'; do
  new_prefix
  export SAFEPIT_DOWNLOAD_URL="$bad"
  run_sp
  assert_eq "$RUN_RC" "1" "SAFEPIT_DOWNLOAD_URL=$bad exit code"
  assert_contains "$RUN_OUT" "must use https://"
  assert_no_file "$PREFIX/usr/local/bin/sp"
  export SAFEPIT_DOWNLOAD_URL="$URL1"
  fake_systemd
  SAFEPIT_JOIN_TOKEN=tok run_sp --join "$bad"
  assert_eq "$RUN_RC" "1" "--join $bad exit code"
  assert_contains "$RUN_OUT" "must use https://"
done
ok "plain http is refused for a host hidden behind a loopback user name"

# --- 32. a password in SAFEPIT_DOWNLOAD_URL is not printed --------------------
for hidden in 'https://me:sesame@127.0.0.1:1/r' 'https://sesame@127.0.0.1:1' \
  'https://me:ses/sesame@127.0.0.1:1' 'https://127.0.0.1:1/r?key=sesame' 'https://127.0.0.1:1/r#sesame' \
  'https://me:p?sesame@127.0.0.1:1' 'https://127.0.0.1:1/r?key=x@sesame'; do
  new_prefix
  export SAFEPIT_DOWNLOAD_URL="$hidden"
  run_sp
  assert_eq "$RUN_RC" "1" "unreachable $hidden exit code"
  assert_contains "$RUN_OUT" "failed to download https://"
  assert_not_contains "$RUN_OUT" "sesame"
  assert_not_contains "$RUN_OUT" "me:ses"
done
export SAFEPIT_DOWNLOAD_URL="$URL1"
ok "a password or key in SAFEPIT_DOWNLOAD_URL stays out of the output"

# --- 33. --join refuses the URLs "sp join" refuses -----------------------
for bad in 'https://me:sesame@safepit.example.com' 'https://sesame@safepit.example.com/' \
  'https://safepit.example.com/?key=sesame' 'https://safepit.example.com/#sesame'; do
  new_prefix
  fake_systemd
  SAFEPIT_JOIN_TOKEN=tok run_sp --join "$bad"
  assert_eq "$RUN_RC" "1" "--join $bad exit code"
  assert_contains "$RUN_OUT" "must not contain"
  assert_not_contains "$RUN_OUT" "sesame"
  assert_no_file "$PREFIX/usr/local/bin/sp"
  assert_no_file "$PREFIX/etc/safepit/node.env"
done
ok "--join refuses a URL with a password, query or fragment before installing"

# --- 34. an unknown argument may be a secret ------------------------------
for bad in '--join-token=sesame' '--token=sesame' 'sesame'; do
  new_prefix
  run_sp --join https://safepit.example.com "$bad"
  assert_eq "$RUN_RC" "1" "unknown argument exit code"
  assert_contains "$RUN_OUT" "unknown argument"
  assert_not_contains "$RUN_OUT" "sesame"
done
run_sp --join-token=sesame
assert_contains "$RUN_OUT" "unknown argument: --join-token "
ok "the value of an unknown argument is not printed"

# --- 35. a signal while a file is being put in place ----------------------
mkdir -p "$WORK/sigbin"
cat > "$WORK/sigbin/chmod" <<'EOS'
#!/bin/sh
case "$*" in *"$SIGNAL_AT".tmp.*) kill -TERM "$PPID" ;; esac
exec /bin/chmod "$@"
EOS
chmod +x "$WORK/sigbin/chmod"
WITHOUT_SIGNAL=$PATH
for at in etc/safepit/node.env etc/systemd/system/safepit-node.service; do
  new_prefix
  fake_systemd
  export SIGNAL_AT="$at" SAFEPIT_JOIN_TOKEN=sesame
  PATH="$WORK/sigbin:$PATH"
  run_sp --join https://safepit.example.com
  PATH=$WITHOUT_SIGNAL
  unset SIGNAL_AT SAFEPIT_JOIN_TOKEN
  assert_eq "$RUN_RC" "143" "exit code after SIGTERM at $at"
  assert_no_file "$PREFIX/$at"
  for leftover in "$PREFIX/$at".tmp.*; do
    [ ! -e "$leftover" ] || fail "left behind after SIGTERM: $leftover"
  done
done
ok "a signal leaves no copy of the join token or of a unit behind"

# --- 36. the reader of the output goes away -------------------------------
new_prefix
fake_systemd
mkdir -p "$WORK/pipetmp"
TMPDIR="$WORK/pipetmp" "$TEST_SH" "$INSTALL" --server 2>/dev/null | head -n 1 > "$WORK/pipe.out"
assert_contains "$WORK/pipe.out" "downloading Safepit"
for leftover in "$WORK/pipetmp"/* "$PREFIX/usr/local/bin"/safepit.tmp.* "$PREFIX/etc/safepit"/*.tmp.*; do
  [ ! -e "$leftover" ] || fail "left behind after SIGPIPE: $leftover"
done
ok "install.sh | head leaves no temporary files"

# --- 37. a signal while /etc/safepit is being created -------------------------
cat > "$WORK/sigbin/chmod" <<'EOS'
#!/bin/sh
case "$*" in *etc/safepit) kill -TERM "$PPID"; exit 1 ;; esac
exec /bin/chmod "$@"
EOS
chmod +x "$WORK/sigbin/chmod"
new_prefix
fake_systemd
PATH="$WORK/sigbin:$PATH"
run_sp --server
PATH=$WITHOUT_SIGNAL
run_sp --server
assert_eq "$RUN_RC" "0" "second run exit code"
case "$(ls -ld "$PREFIX/etc/safepit")" in
  drwx------*) ;;
  *) fail "/etc/safepit is open to other users: $(ls -ld "$PREFIX/etc/safepit")" ;;
esac
ok "a signal never leaves /etc/safepit open to other users"

# --- 38. a release directory on this machine ------------------------------
# With curl and wget refusing to run: nothing goes through the network.
mkdir -p "$WORK/nonet"
for tool in curl wget; do
  printf '#!/bin/sh\necho "$0 was called" >&2\nexit 7\n' > "$WORK/nonet/$tool"
  chmod +x "$WORK/nonet/$tool"
done
WITH_NET=$PATH
PATH="$WORK/nonet:$PATH"
cp -R "$WORK/srv" "$WORK/local release %41"
new_prefix
fake_systemd
export SAFEPIT_DOWNLOAD_URL="file://$WORK/local release %41/"
run_sp --server
assert_eq "$RUN_RC" "0" "file:// install exit code"
cmp "$PREFIX/usr/local/bin/sp" "$WORK/srv/safepit-linux-amd64" || fail "file:// installed another binary"
assert_file "$PREFIX/etc/systemd/system/safepit-server.service"
assert_not_contains "$RUN_OUT" "was called"
ok "installs from a directory on this machine without a download tool"

new_prefix
export SAFEPIT_DOWNLOAD_URL="file://$WORK/srvbad"
run_sp
assert_eq "$RUN_RC" "1" "file:// with a wrong checksum exit code"
assert_contains "$RUN_OUT" "checksum mismatch"
assert_no_file "$PREFIX/usr/local/bin/sp"
for bad in "file://$WORK/absent" "file://localhost$WORK/srv" "file:$WORK/srv" "file://" "file:///"; do
  new_prefix
  export SAFEPIT_DOWNLOAD_URL="$bad"
  run_sp
  assert_eq "$RUN_RC" "1" "$bad exit code"
  assert_no_file "$PREFIX/usr/local/bin/sp"
done
new_prefix
fake_systemd
SAFEPIT_JOIN_TOKEN=tok run_sp --join "file://$WORK/srv"
assert_eq "$RUN_RC" "1" "--join file:// exit code"
assert_contains "$RUN_OUT" "must start with https://"
PATH=$WITH_NET
ok "file:// keeps the checksum check, wants an absolute path and is not for --join"

printf 'all install tests passed (%s)\n' "$TEST_SH"
