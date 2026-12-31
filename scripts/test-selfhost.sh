#!/bin/sh
# Test scripts/selfhost.sh on a development machine (macOS/Linux) without
# touching the system: a temporary SAFEPIT_INSTALL_ROOT, a fake network and
# fake uname/id/sudo/systemctl/tailscale/sp through PATH. install.sh is the real
# one. Only the pinned checksums are replaced, in a copy of the script, with
# those of the small archives made here.
#
# Run with:  sh scripts/test-selfhost.sh
#            SAFEPIT_TEST_SH=/bin/dash /bin/dash scripts/test-selfhost.sh

set -eu

ROOT=$(cd "$(dirname "$0")/.." && pwd)
TEST_SH="${SAFEPIT_TEST_SH:-sh}"

WORK=$(mktemp -d "${TMPDIR:-/tmp}/safepit-test-selfhost.XXXXXX")
WORK=$(cd "$WORK" && pwd -P)
trap 'rm -rf "$WORK"' EXIT
trap 'exit 130' HUP INT TERM

RUN_OUT="$WORK/last.out"
FAKE_LOG="$WORK/calls.log"
FAKE_WEB="$WORK/web"
FAKE_TS="$WORK/tailscale"
RUN_PID="$WORK/run.pid"
export FAKE_LOG FAKE_WEB FAKE_TS RUN_PID
: > "$RUN_OUT"

fail() {
  printf 'FAIL: %s\n' "$*" >&2
  printf -- '--- last output ---\n' >&2
  cat "$RUN_OUT" >&2
  printf -- '--- calls ---\n' >&2
  cat "$FAKE_LOG" >&2
  exit 1
}
ok() { printf 'ok - %s\n' "$*"; }
has() { grep -F -- "$2" "$1" >/dev/null 2>&1 || fail "expected '$2' in $1"; }
has_not() { ! grep -F -- "$2" "$1" >/dev/null 2>&1 || fail "did NOT expect '$2' in $1"; }
is_file() { [ -f "$1" ] || fail "expected file: $1"; }
is_gone() { [ ! -e "$1" ] || fail "expected NOT to exist: $1"; }
is_link() { [ -L "$1" ] && [ "$(readlink "$1")" = "$2" ] || fail "expected $1 to be a link to $2"; }
eq() { [ "$1" = "$2" ] || fail "$3: got '$1', want '$2'"; }
mode_of() { stat -c '%a' "$1" 2>/dev/null || stat -f '%Lp' "$1"; }
sum() { # <256|512> <file>
  if command -v "sha$1sum" >/dev/null 2>&1; then "sha$1sum" "$2"; else shasum -a "$1" "$2"; fi | awk '{print $1}'
}

# --- fakes --------------------------------------------------------------

FAKEBIN="$WORK/bin"
TSBIN="$WORK/tsbin"
mkdir -p "$FAKEBIN" "$TSBIN" "$FAKE_WEB"

cat > "$FAKEBIN/uname" <<'EOF'
#!/bin/sh
case "${1:-}" in
  -m) echo "${FAKE_ARCH:-x86_64}" ;;
  -r) echo "${FAKE_RELEASE:-6.12.1-test}" ;;
  -n) echo testhost ;;
  *) echo "${FAKE_OS:-Linux}" ;;
esac
EOF
cat > "$FAKEBIN/id" <<'EOF'
#!/bin/sh
[ -n "${FAKE_AS_ROOT:-}" ] && echo 0 || echo 1000
EOF
cat > "$FAKEBIN/sudo" <<'EOF'
#!/bin/sh
printf 'sudo %s\n' "$*" >> "$FAKE_LOG"
export FAKE_AS_ROOT=1
exec "$@"
EOF
for c in chown sleep; do printf '#!/bin/sh\nexit 0\n' > "$FAKEBIN/$c"; done
cat > "$FAKEBIN/df" <<'EOF'
#!/bin/sh
echo "Filesystem 1024-blocks Used Available Capacity Mounted on"
echo "/dev/fake 99999999 1 ${FAKE_FREE_KB:-41943040} 1% /"
EOF
cat > "$FAKEBIN/truncate" <<'EOF'
#!/bin/sh
printf 'truncate %s\n' "$*" >> "$FAKE_LOG"
: > "$3"
EOF
# The "image" is the list of what the directory holds.
cat > "$FAKEBIN/mkfs.ext4" <<'EOF'
#!/bin/sh
printf 'mkfs.ext4 %s\n' "$*" >> "$FAKE_LOG"
[ -z "${FAKE_MKFS_RC:-}" ] || exit "$FAKE_MKFS_RC"
while [ "$#" -gt 1 ]; do
  [ "$1" != -d ] || dir=$2
  shift
done
(cd "$dir" && find . -type f -exec cat {} +) > "$1"
EOF
# unshare -m sh -c <script> sh <root> <program>: the mounts and the chroot can't be
# done here. The program of the fixture gets the root as its argument.
cat > "$FAKEBIN/unshare" <<'EOF'
#!/bin/sh
printf 'unshare %s\n' "$1 $6 $7" >> "$FAKE_LOG"
[ -z "${FAKE_VENDOR_RC:-}" ] || { echo "npm error fake" >&2; exit "$FAKE_VENDOR_RC"; }
exec sh "$6$7" "$6"
EOF
# The .zstd made here is really gzip.
cat > "$FAKEBIN/zstd" <<'EOF'
#!/bin/sh
exec gzip "$@"
EOF
cat > "$FAKEBIN/getent" <<'EOF'
#!/bin/sh
printf 'getent %s\n' "$*" >> "$FAKE_LOG"
[ -n "${FAKE_DNS:-}" ] && echo "$FAKE_DNS STREAM $2"
EOF
cat > "$FAKEBIN/ss" <<'EOF'
#!/bin/sh
[ -z "${FAKE_SS:-}" ] || echo "UNCONN 0      0      $FAKE_SS      0.0.0.0:*"
EOF
cat > "$FAKEBIN/systemctl" <<'EOF'
#!/bin/sh
printf 'systemctl %s\n' "$*" >> "$FAKE_LOG"
state="$SAFEPIT_INSTALL_ROOT/fake-systemd"
mkdir -p "$state"
cmd=$1
shift
rc=0
for u; do
  case "$u" in -*|*'*'*|*@.service) continue ;; esac
  case "$cmd:$u" in
    start:*.mount|enable:*.mount) [ -z "${FAKE_MOUNT_RC:-}" ] || { rc=$FAKE_MOUNT_RC; continue; } ;;
  esac
  case "$cmd" in
    start|enable) echo active > "$state/$u" ;;
    stop|disable) rm -f "$state/$u" ;;
    is-active) [ -e "$state/$u" ] || rc=3 ;;
  esac
done
exit "$rc"
EOF
# The network: https URLs are files in $FAKE_WEB, 127.0.0.1 is the server.
cat > "$FAKEBIN/curl" <<'EOF'
#!/bin/sh
all="$*"
out=/dev/null
url=""
code=""
while [ "$#" -gt 0 ]; do
  case "$1" in
    -o) out=$2; shift ;;
    -w) code=1; shift ;;
    http://*|https://*) url=$1 ;;
  esac
  shift
done
printf 'curl %s\n' "$url" >> "$FAKE_LOG"
case "$url" in
  http://127.0.0.1:*)
    [ -z "${FAKE_PORT_BUSY:-}" ] || exit 0
    [ -e "$SAFEPIT_INSTALL_ROOT/fake-systemd/safepit-server.service" ] || exit 7
    exit 0
    ;;
esac
case "$all" in
  *"--proto =https --proto-redir =https"*) ;;
  *) echo "fake curl: download that is not limited to https" >&2; exit 1 ;;
esac
if [ -n "${FAKE_KILL_AT_URL:-}" ]; then
  case "$url" in *"$FAKE_KILL_AT_URL"*) kill -TERM "$(cat "$RUN_PID")"; exit 0 ;; esac
fi
f="$FAKE_WEB/$(printf '%s' "$url" | tr '/:' '__')"
# GitHub: with -w the status is printed, and an HTTP error is no failure of curl.
if [ -n "$code" ]; then
  [ -z "${FAKE_GITHUB_DOWN:-}" ] || { echo "curl: (7) no connection" >&2; exit 7; }
  if [ -n "${FAKE_GITHUB_LIMIT:-}" ]; then
    echo '{"message":"API rate limit exceeded"}' > "$out"
    printf 403
  elif [ -f "$f" ]; then
    cat "$f" > "$out"
    printf 200
  else
    echo '{"message":"Not Found"}' > "$out"
    printf 404
  fi
  exit 0
fi
[ -f "$f" ] || { echo "curl: (22) 404" >&2; exit 22; }
cat "$f" > "$out"
EOF
cat > "$TSBIN/tailscale" <<'EOF'
#!/bin/sh
printf 'tailscale %s\n' "$*" >> "$FAKE_LOG"
serve="$FAKE_TS/serve.json"
case "$1 ${2:-}" in
  "status --json")
    [ -f "$FAKE_TS/state" ] || { echo "failed to connect to local tailscaled" >&2; exit 1; }
    cat <<X
{
  "Version": "1.92.3",
  "BackendState": "$(cat "$FAKE_TS/state")",
  "Self": {
    "HostName": "box",
    "DNSName": "${FAKE_TS_NAME-box.tail1234.ts.net.}",
    "Online": true,
    "CapMap": {
      "${FAKE_TS_CAP:-https://tailscale.com/cap/is-owner}": null
    }
  }
}
X
    ;;
  "ip -4") echo 100.64.0.7 ;;
  "up "*)
    [ -z "${FAKE_TS_UP_RC:-}" ] || exit "$FAKE_TS_UP_RC"
    echo Running > "$FAKE_TS/state"
    ;;
  "serve status") cat "$serve" 2>/dev/null || echo '{}' ;;
  "serve --bg") printf '{\n  "TCP": {\n    "%s": {\n      "TCPForward": "%s"\n    }\n  }\n}\n' "${3#--tcp=}" "${4#tcp://}" > "$serve" ;;
  "serve --tcp="*) [ "$3" = off ] && rm -f "$serve" ;;
  *) echo "fake tailscale: unexpected: $*" >&2; exit 1 ;;
esac
EOF
chmod +x "$FAKEBIN"/* "$TSBIN/tailscale"

# The Tailscale of the machine that runs this test must stay out of reach: the
# script would log it in and forward a port. A directory of PATH that has it is
# replaced by links to everything else in it.
clean=""
i=0
old_ifs=$IFS
IFS=:
for d in $PATH; do
  if [ -e "$d/tailscale" ] || [ -L "$d/tailscale" ]; then
    i=$((i + 1))
    mkdir "$WORK/path.$i"
    for f in "$d"/*; do
      case "${f##*/}" in tailscale*) ;; *) ln -s "$f" "$WORK/path.$i/" ;; esac
    done
    d="$WORK/path.$i"
  fi
  clean="${clean:+$clean:}$d"
done
IFS=$old_ifs
PATH=$clean
hash -r
! command -v tailscale >/dev/null 2>&1 || fail "the real tailscale is still in PATH"

BASE_PATH="$FAKEBIN:$PATH"
TS_PATH="$TSBIN:$BASE_PATH"
export PATH="$BASE_PATH"
unset SSH_CONNECTION SUDO_USER

# --- fixtures -----------------------------------------------------------

web() { # <url> <file>
  cp "$2" "$FAKE_WEB/$(printf '%s' "$1" | tr '/:' '__')"
}

# The pins of the real script, to serve the same URLs.
pin() { sed -n "s/^ *$1=//p" "$ROOT/scripts/selfhost.sh" | head -n 1; }
FC=$(pin FC_VERSION)
GV=$(pin GV_VERSION)
KV=$(pin KERNEL_VERSION)

mkdir -p "$WORK/fix"
cd "$WORK/fix"
for m in x86_64 aarch64; do
  d="release-$FC-$m"
  mkdir "$d"
  for b in firecracker jailer; do
    printf '#!/bin/sh\necho %s\n' "$b" > "$d/$b-$FC-$m"
    chmod 0755 "$d/$b-$FC-$m"
  done
  echo other > "$d/seccompiler-bin-$FC-$m"
done
tar -czf fc.tgz "release-$FC-x86_64" "release-$FC-aarch64"
mkdir -p gv/gvisor-bin
printf '#!/bin/sh\necho runsc\n' > gv/runsc
echo part > gv/gvisor-bin/part
echo shim > gv/containerd-shim-runsc-v1
chmod 0755 gv/runsc
(cd gv && tar -czf ../gv.zstd . && tar -cf - . | bzip2 -c > ../gv.bz2)
echo "kernel image" > vmlinux
for m in x86_64 aarch64; do
  web "$(pin FC_URL)/$FC/firecracker-$FC-$m.tgz" fc.tgz
  web "$(pin KERNEL_URL)/$m/vmlinux-$KV" vmlinux
  web "$(pin GV_URL)/$GV/$m/gvisor.tar.zstd" gv.zstd
  web "$(pin GV_URL)/$GV/$m/gvisor.tar.bz2" gv.bz2
done

sed -e "s/^\( *FC_SHA256\)=.*/\1=$(sum 256 fc.tgz)/" \
  -e "s/^\( *KERNEL_SHA256\)=.*/\1=$(sum 256 vmlinux)/" \
  -e "s/^\( *GV_SHA512_zstd\)=.*/\1=$(sum 512 gv.zstd)/" \
  -e "s/^\( *GV_SHA512_bz2\)=.*/\1=$(sum 512 gv.bz2)/" \
  "$ROOT/scripts/selfhost.sh" > "$WORK/selfhost.sh"
[ "$(grep -c "=$(sum 256 fc.tgz)\$" "$WORK/selfhost.sh")" = 2 ] || fail "the pins are not where this test looks for them"

# make_bundle <dir> <version> <templates...>: what "make selfhost" writes.
make_bundle() {
  b=$1
  v=$2
  shift 2
  rm -rf "$b"
  mkdir -p "$b"
  for a in amd64 arm64; do
    cat > "$b/safepit-linux-$a" <<EOF
#!/bin/sh
printf 'sp %s\n' "\$*" >> "\$FAKE_LOG"
[ "\$1" != "\${FAKE_SP_FAIL:-}" ] || { echo "fake failure of \$1" >&2; exit 1; }
if [ "\$1" = "\${FAKE_KILL_AT_SP:-}" ]; then kill -TERM "\$(cat "\$RUN_PID")"; fi
case "\$1 \${2:-}" in
  "key ls")
    echo "ID     OWNER  NAME      KEY   CREATED               REVOKED  SANDBOX  POLICY"
    echo "key_1  \${FAKE_OWNER:-dev}    selfhost  sp_…  2026-12-24T00:00:00Z  -        -        -"
    exit 0
    ;;
  "server status")
    [ -n "\${FAKE_HANDOVER:-}" ] || { echo "sp: unknown command" >&2; exit 1; }
    [ "\$FAKE_HANDOVER" != restart ] || { echo '{"version":"$v","restart":"--store=file"}'; exit 0; }
    echo '{"version":"$v","sandboxes":{"running":1}}'
    exit 0
    ;;
  "server upgrade")
    [ -z "\${FAKE_UPGRADE_RC:-}" ] || { echo "sp: the handover failed" >&2; exit "\$FAKE_UPGRADE_RC"; }
    cp "\$0" "\$SAFEPIT_INSTALL_ROOT/usr/local/bin/sp"
    exit 0
    ;;
  "ls ")
    [ -n "\${FAKE_LS:-}" ] || { echo "sp: no answer" >&2; exit 1; }
    echo "ID     STATE       TEMPLATE  NODE  AGE  EXPIRES"
    for state in \$FAKE_LS; do
      [ "\$state" = none ] || printf 'sb1    %-10s  base      box   2m   -\n' "\$state"
    done
    exit 0
    ;;
esac
case "\$1" in
  version) echo "safepit $v" ;;
  key) printf 'key: sp_test_secret_%s\nid: key_1\nowner: dev\nname: selfhost\n' "$v" ;;
  create|rm)
    [ "\$SAFEPIT_API_KEY" = "\$(cat "\$SAFEPIT_INSTALL_ROOT/etc/safepit/api-key")" ] || exit 1
    [ "\$1" = rm ] || echo sb123
    ;;
  exec) shift 3; exec "\$@" ;;
esac
EOF
    chmod 0755 "$b/safepit-linux-$a"
    for t; do
      rm -rf "$WORK/fix/root"
      mkdir -p "$WORK/fix/root/sbin"
      echo "$t agent $v" > "$WORK/fix/root/sbin/guest-agent"
      if [ -n "${WITHOUT_VENDOR:-}" ] && [ "$t" = coding-agent ]; then
        mkdir -p "$WORK/fix/root/usr/local/lib/safepit"
        # shellcheck disable=SC2016 # it runs later
        echo 'mkdir -p "$1/usr/local/lib/agy" && echo "from the vendor" > "$1/usr/local/lib/agy/agy"' \
          > "$WORK/fix/root/usr/local/lib/safepit/vendor-agents"
      fi
      (cd "$WORK/fix/root" && tar -czf "$b/$t-rootfs-$a.tar.gz" .)
    done
  done
  cp "$ROOT/scripts/install.sh" "$ROOT/LICENSE" "$ROOT/deploy/systemd/safepit-server.service" \
    "$ROOT/deploy/systemd/safepit-gateway@.service" "$WORK/selfhost.sh" "$b/"
  reseal "$b"
}
reseal() {
  (cd "$1" && rm -f SHA256SUMS && for f in *; do printf '%s  %s\n' "$(sum 256 "$f")" "$f"; done > "$WORK/sums" && mv "$WORK/sums" SHA256SUMS)
}
make_bundle "$WORK/v1" 1.0 base
make_bundle "$WORK/v2" 2.0 base coding-agent
# As in a release: coding-agent has the script that gets two of the agents.
WITHOUT_VENDOR=1 make_bundle "$WORK/v3" 3.0 base coding-agent
cd "$WORK"

N=0
new_server() { # [kvm]
  N=$((N + 1))
  P="$WORK/server.$N"
  export SAFEPIT_INSTALL_ROOT="$P"
  mkdir -p "$P/run/systemd/system" "$P/sys/fs/cgroup" "$P/proc" "$P/dev"
  echo "cpuset cpu io memory pids" > "$P/sys/fs/cgroup/cgroup.controllers"
  echo "MemTotal:        4028000 kB" > "$P/proc/meminfo"
  [ "${1:-}" != kvm ] || : > "$P/dev/kvm"
  rm -rf "$FAKE_TS"
  mkdir -p "$FAKE_TS"
  export PATH="$BASE_PATH"
  : > "$FAKE_LOG"
  DATA="$P/var/lib/safepit"
  ENVF="$P/etc/safepit/server.env"
  KEY="$P/etc/safepit/api-key"
  ACTIVE="$P/fake-systemd/safepit-server.service"
}

# run <bundle> <args...>; the pid is kept over exec and the fake sudo.
run() {
  script="$1/selfhost.sh"
  shift
  : > "$FAKE_LOG"
  RC=0
  # shellcheck disable=SC2016 # expanded by the inner shell
  "$TEST_SH" -c 'echo $$ > "$RUN_PID"; exec "$@"' run "$TEST_SH" "$script" "$@" > "$RUN_OUT" 2>&1 < /dev/null || RC=$?
}
run_ok() { run "$@"; eq "$RC" 0 "exit code"; has "$RUN_OUT" "Safepit is ready"; }
run_bad() { run "$@"; [ "$RC" -ne 0 ] || fail "expected a failure"; has_not "$RUN_OUT" "Safepit is ready"; }
# with NAME=value... <command>: in sh an assignment before a function can stay.
with() {
  names=""
  old_path=$PATH
  while :; do
    case "$1" in
      FAKE_*=*|PATH=*) export "${1?}"; names="$names ${1%%=*}"; shift ;;
      *) break ;;
    esac
  done
  "$@"
  # shellcheck disable=SC2086 # one name per word
  unset $names
  export PATH="$old_path"
}
# Nothing was installed and the service was not touched.
untouched() {
  is_gone "$P/usr/local/bin/sp"
  is_gone "$P/usr/local/bin/runsc"
  is_gone "$P/usr/local/bin/firecracker"
  is_gone "$ENVF"
  is_gone "$KEY"
  is_gone "$DATA/templates"
  has_not "$FAKE_LOG" "systemctl enable"
}

# --- 1. arguments -------------------------------------------------------

new_server
run "$WORK/v1" --help
eq "$RC" 0 "--help"
has "$RUN_OUT" "--tailscale"
run_bad "$WORK/v1" --frm=secret-value
has "$RUN_OUT" "unknown argument: --frm"
has_not "$RUN_OUT" secret-value
run_bad "$WORK/v1" tskey-secret
has_not "$RUN_OUT" tskey-secret
run_bad "$WORK/v1" --runtime local
has "$RUN_OUT" "no isolation"
for bad in "--runtime docker" "--port 0" "--port 70000" "--port 80a" "--port 9999999999" "--egress https://x.com" \
  "--egress a;b" "--preview-domain example.com" "--install-tailscale" "--from" \
  "--tailscale-auth-key-file /x" "--tailscale --preview-domain Example.com" "--tailscale --preview-domain *.example.com" \
  "--tailscale --preview-domain localhost"; do
  set -f
  # shellcheck disable=SC2086 # one word per argument
  run_bad "$WORK/v1" $bad
  set +f
  has "$RUN_OUT" "error:"
  untouched
done
run_bad "$WORK/v1" --egress ""
run_bad "$WORK/v1" --egress "a.com b.com"
run_bad "$WORK/v1" --egress "a.com
SAFEPIT_NO_JAILER=1"
untouched
ok "arguments are checked and values are not echoed"

# --- 2. platform --------------------------------------------------------

new_server
with FAKE_OS=Darwin run_bad "$WORK/v1"
has "$RUN_OUT" "make selfhost"
with FAKE_ARCH=riscv64 run_bad "$WORK/v1"
with FAKE_RELEASE=5.4.0-generic run_bad "$WORK/v1"
has "$RUN_OUT" "too old"
echo "MemTotal: 500000 kB" > "$P/proc/meminfo"
run_bad "$WORK/v1"
has "$RUN_OUT" "of memory"
echo "MemTotal: 1000000 kB" > "$P/proc/meminfo"
echo "cpuset cpu io pids" > "$P/sys/fs/cgroup/cgroup.controllers"
run_bad "$WORK/v1"
has "$RUN_OUT" "'memory'"
rm "$P/sys/fs/cgroup/cgroup.controllers"
run_bad "$WORK/v1"
has "$RUN_OUT" "cgroup v2 is not mounted"
new_server
with FAKE_FREE_KB=2000000 run_bad "$WORK/v1"
has "$RUN_OUT" "GiB free"
with FAKE_PORT_BUSY=1 run_bad "$WORK/v1" --port 9000
has "$RUN_OUT" "port 9000 is used by another program"
rmdir "$P/run/systemd/system"
run_bad "$WORK/v1"
has "$RUN_OUT" "systemd does not run here"
untouched
ok "an unsuitable machine is refused before any change"

# Only what a minimal system has: no curl, zstd or bzip2.
new_server
mkdir "$WORK/minimal"
for c in uname id sudo df systemctl; do ln -s "$FAKEBIN/$c" "$WORK/minimal/$c"; done
for c in sh dash bash cat sed awk grep tr tail head mkdir rm mv cp chmod dirname tar gzip cut env stat sha256sum sha512sum shasum perl readlink; do
  path=$(command -v "$c") && ln -s "$path" "$WORK/minimal/$c"
done
with PATH="$WORK/minimal" run_bad "$WORK/v1"
has "$RUN_OUT" "missing on this machine: curl zstd"
has "$RUN_OUT" "apt-get install -y curl zstd"
untouched
ok "missing tools are named together"

# --- 3. artifacts -------------------------------------------------------

new_server
mkdir "$WORK/alone"
cp "$WORK/selfhost.sh" "$WORK/alone/"
run_bad "$WORK/alone" --from http://example.com/x
run_bad "$WORK/alone" --from https://user:secret@example.com/x
has_not "$RUN_OUT" secret
run_bad "$WORK/alone" --from "$WORK/alone"
has "$RUN_OUT" "no SHA256SUMS"
for f in safepit-linux-amd64 install.sh safepit-server.service base-rootfs-amd64.tar.gz; do
  rm -rf "$WORK/broken"
  cp -R "$WORK/v1" "$WORK/broken"
  echo changed >> "$WORK/broken/$f"
  run_bad "$WORK/broken"
  has "$RUN_OUT" "checksum mismatch for $f"
  untouched
  rm "$WORK/broken/$f"
  run_bad "$WORK/broken"
  has "$RUN_OUT" "has no $f"
done
run_bad "$WORK/v1" --coding-agent
has "$RUN_OUT" "TEMPLATES='base coding-agent'"
untouched
ok "missing or changed artifacts are refused before any change"

new_server
for f in "$WORK/v1"/*; do web "https://files.example/sp/${f##*/}" "$f"; done
run_ok "$WORK/alone" --from https://files.example/sp/
is_file "$DATA/templates/base/rootfs/sbin/guest-agent"
is_gone "$DATA/selfhost/staging"
ok "artifacts from an https URL"

# The releases on GitHub, with the JSON as its API writes it, and release notes
# that try to look like fields.
REPO=$(pin REPO)
API=$(pin RELEASES_API)
release_json() { # <tag>
  cat <<X
  {
    "url": "$API/1",
    "html_url": "$REPO/releases/tag/$1",
    "author": {
      "login": "dev"
    },
    "body": "notes,\\"tag_name\\": \\"v6.6.6\\",{\\"tag_name\\":\\"v6.6.6\\"}",
    "tag_name": "$1",
    "target_commitish": "main",
    "draft": false,
    "assets": []
  }
X
}
publish() { # <tag> <dir>
  for f in "$2"/*; do
    web "$REPO/releases/download/$1/${f##*/}" "$f"
  done
}
latest() { # <tag>
  release_json "$1" > "$WORK/release.json"
  web "$API/latest" "$WORK/release.json"
}

new_server
run_bad "$WORK/alone"
has "$RUN_OUT" "$REPO was not found"
printf '[]\n' > "$WORK/list.json"
web "$API" "$WORK/list.json"
run_bad "$WORK/alone"
has "$RUN_OUT" "has no release yet"
publish v1.0.0-rc1 "$WORK/v1"
publish v2.0.0 "$WORK/v2"
{
  echo '['
  release_json v1.0.0-rc1
  echo ,
  release_json v0.9.0-rc1
  echo ']'
} > "$WORK/list.json"
web "$API" "$WORK/list.json"
with FAKE_GITHUB_DOWN=1 run_bad "$WORK/alone"
has "$RUN_OUT" "failed to download from GitHub"
with FAKE_GITHUB_LIMIT=1 run_bad "$WORK/alone"
has "$RUN_OUT" "60 questions an hour"
: > "$FAKE_LOG"
for bad in 1.0.0 v1/../x 'v1?x' v main; do
  run_bad "$WORK/alone" --release "$bad"
  has "$RUN_OUT" "--release needs a tag"
done
has_not "$FAKE_LOG" "curl https"
run_bad "$WORK/alone" --release v9.9.9
has "$RUN_OUT" "GitHub has no release v9.9.9"
run_bad "$WORK/alone" --coding-agent
has "$RUN_OUT" "release v1.0.0-rc1 has no coding-agent-rootfs-amd64.tar.gz"
run_bad "$WORK/alone" --build
has "$RUN_OUT" "only for the scripts/selfhost.sh of a checkout"
untouched
# A file that is not the one in SHA256SUMS, and a release without templates.
echo changed > "$WORK/changed"
web "$REPO/releases/download/v1.0.0-rc1/base-rootfs-amd64.tar.gz" "$WORK/changed"
run_bad "$WORK/alone"
has "$RUN_OUT" "base-rootfs-amd64.tar.gz"
make_bundle "$WORK/bare" 0.1
publish v0.1.0 "$WORK/bare"
run_bad "$WORK/alone" --release v0.1.0
has "$RUN_OUT" "release v0.1.0 has no base-rootfs-amd64.tar.gz"
untouched
ok "a release that cannot be used is refused before any change"

publish v1.0.0-rc1 "$WORK/v1"
run_ok "$WORK/alone"
has "$RUN_OUT" "newest prerelease"
has "$RUN_OUT" "Safepit v1.0.0-rc1, from https://github.com/"
has "$RUN_OUT" "installed safepit 1.0"
is_file "$DATA/templates/base/rootfs/sbin/guest-agent"
latest v1.0.0-rc1 # as the final one
run_ok "$WORK/alone"
has "$RUN_OUT" "up to date"
has_not "$RUN_OUT" "newest prerelease"
has_not "$FAKE_LOG" "/safepit-linux-"
latest v2.0.0
run_ok "$WORK/alone" --restart
has "$RUN_OUT" "installed safepit 2.0"
# The script of a release installs that one, unless told otherwise.
mkdir "$WORK/stamped"
sed 's/^  RELEASE=""$/  RELEASE="v1.0.0-rc1"/' "$WORK/selfhost.sh" > "$WORK/stamped/selfhost.sh"
: > "$FAKE_LOG"
run_ok "$WORK/stamped" --restart
has_not "$FAKE_LOG" "api.github.com"
has "$RUN_OUT" "installed safepit 1.0"
run_ok "$WORK/stamped" --restart --release latest
has "$RUN_OUT" "installed safepit 2.0"
# coding-agent from a release; two agents come from their makers.
publish v3.0.0 "$WORK/v3"
with FAKE_VENDOR_RC=1 run_bad "$WORK/alone" --restart --release v3.0.0 --coding-agent
has "$RUN_OUT" "npm error fake"
has "$RUN_OUT" "could not install Claude Code"
is_gone "$DATA/templates/coding-agent"
is_file "$ACTIVE"
run_ok "$WORK/alone" --restart --release v3.0.0 --coding-agent
has "$RUN_OUT" "downloading Claude Code from Anthropic"
eq "$(cat "$DATA/templates/coding-agent/rootfs/usr/local/lib/agy/agy")" "from the vendor" "agent from its maker"
: > "$FAKE_LOG"
run_ok "$WORK/alone" --release v3.0.0
has "$RUN_OUT" "up to date"
has_not "$FAKE_LOG" "unshare"
run "$WORK/alone" --uninstall
eq "$RC" 0 "uninstall by a script that is alone"
is_gone "$P/usr/local/bin/sp"
# Piped into a shell, in a directory with files that look like a release.
new_server
: > "$FAKE_LOG"
RC=0
# shellcheck disable=SC2016 # expanded by the inner shell
(cd "$WORK/v1" && FAKE_AS_ROOT=1 "$TEST_SH" -c 'echo $$ > "$RUN_PID"; exec "$@"' run "$TEST_SH" -s -- --release latest) \
  < "$WORK/selfhost.sh" > "$RUN_OUT" 2>&1 || RC=$?
eq "$RC" 0 "exit code when piped"
has "$RUN_OUT" "installed safepit 2.0"
has "$RUN_OUT" "Safepit is ready"
ok "a release from GitHub: first install, upgrade, a chosen one, coding-agent, uninstall, piped"

# The checkout builds for its own architecture, as the user, before sudo.
new_server
mkdir -p "$WORK/checkout/scripts"
cp "$WORK/selfhost.sh" "$WORK/checkout/scripts/"
: > "$WORK/checkout/go.mod"
: > "$WORK/checkout/Makefile"
mkdir "$WORK/buildbin"
cat > "$WORK/buildbin/make" <<EOF
#!/bin/sh
printf 'make %s root=%s\n' "\$*" "\${FAKE_AS_ROOT:-no}" >> "\$FAKE_LOG"
mkdir -p "\$2/bin" && cp -R "$WORK/v1" "\$2/bin/safepit-selfhost-arm64"
EOF
for c in go docker; do printf '#!/bin/sh\n' > "$WORK/buildbin/$c"; done
chmod +x "$WORK/buildbin"/*
with FAKE_ARCH=aarch64 PATH="$WORK/buildbin:$BASE_PATH" run_ok "$WORK/checkout/scripts" --build
has "$FAKE_LOG" "selfhost ARCH=arm64 TEMPLATES=base root=no"
ok "a checkout builds its own artifacts"

# --- 4. first install ---------------------------------------------------

new_server
run_ok "$WORK/v1"
has "$RUN_OUT" "runtime: gVisor, this machine has no /dev/kvm"
[ ! -e "$P/dev/kvm" ] || fail "the check created /dev/kvm"
has_not "$RUN_OUT" "sp run" # it runs on the laptop, not on the server
has "$FAKE_LOG" "sudo sh"
is_file "$P/usr/local/bin/runsc"
is_link "$P/usr/local/bin/runsc" "$P/usr/local/lib/safepit/gvisor-$GV/runsc"
is_file "$P/usr/local/lib/safepit/gvisor-$GV/gvisor-bin/part"
is_gone "$P/usr/local/bin/gvisor-bin"
is_gone "$P/usr/local/bin/containerd-shim-runsc-v1"
is_gone "$P/usr/local/bin/firecracker"
is_gone "$DATA/vmlinux"
has "$DATA/templates/base/rootfs/sbin/guest-agent" "base agent 1.0"
has "$ENVF" "SAFEPIT_LISTEN=127.0.0.1:8080"
has "$ENVF" "SAFEPIT_PUBLIC_URL=http://localhost:8080"
has "$ENVF" "SAFEPIT_DOMAIN=localhost"
has "$ENVF" "SAFEPIT_RUNTIME=gvisor"
has "$ENVF" "SAFEPIT_DATA_DIR=/var/lib/safepit"
grep -x 'SAFEPIT_EGRESS_ALLOW=' "$ENVF" >/dev/null || fail "egress is not closed by default"
# Every variable of the unit is set.
# shellcheck disable=SC2013 # names, without spaces
for v in $(grep -v '^#' "$ROOT/deploy/systemd/safepit-server.service" | grep -o 'SAFEPIT_[A-Z_]*' | sort -u); do
  grep "^$v=" "$ENVF" >/dev/null || fail "$v is used by the unit and not set in server.env"
done
eq "$(mode_of "$ENVF")" 600 "mode of server.env"
eq "$(mode_of "$KEY")" 600 "mode of the API key"
eq "$(mode_of "$DATA")" 700 "mode of the data directory"
eq "$(cat "$KEY")" sp_test_secret_1.0 "API key"
has_not "$RUN_OUT" sp_test_secret
has_not "$FAKE_LOG" sp_test_secret
! grep -r sp_test_secret "$DATA" >/dev/null || fail "the API key is left in the data directory"
has "$RUN_OUT" "ssh -N -L 8080:127.0.0.1:8080"
has "$RUN_OUT" "internet  none by default"
has_not "$FAKE_LOG" "tailscale"
is_file "$ACTIVE"
is_gone "$DATA/selfhost/staging"
# The key exists before the first start, or the server would print one.
eq "$(grep -n 'sp key create\|systemctl enable' "$FAKE_LOG" | sed 's/^[0-9]*://' | head -n 1 | cut -c 1-13)" "sp key create" "first of key and start"
has "$FAKE_LOG" "sp create --template base"
has "$FAKE_LOG" "sp rm sb123"
ok "first install with gVisor"

for args in "coding|registry.npmjs.org,pypi.org,files.pythonhosted.org,github.com,api.github.com,codeload.github.com" "*|*" "a.com,*.b.com|a.com,*.b.com" "none|"; do
  new_server
  run_ok "$WORK/v1" --egress "${args%%|*}" --port 9001
  grep -Fx "SAFEPIT_EGRESS_ALLOW=${args#*|}" "$ENVF" >/dev/null || fail "egress ${args%%|*} not written"
  has "$ENVF" "SAFEPIT_LISTEN=127.0.0.1:9001"
done
hosts=$(sed -n '/"coding"/,/}/p' "$ROOT/internal/egress/presets.go" | grep -o '"[a-z.]*\.[a-z]*"' | tr -d '"' | sort | tr '\n' ' ')
eq "$(pin 'coding) EGRESS_WANT' | sed 's/ ;;//' | tr , '\n' | sort | tr '\n' ' ')" "$hosts" "hosts of --egress coding"
ok "egress choices"

new_server kvm
run_ok "$WORK/v2" --coding-agent
has "$RUN_OUT" "runtime: Firecracker"
has "$ENVF" "SAFEPIT_RUNTIME=firecracker"
is_file "$P/usr/local/bin/firecracker"
is_file "$P/usr/local/bin/jailer"
# The file keeps the name firecracker: it names jails and cgroups.
is_link "$P/usr/local/bin/firecracker" "$P/usr/local/lib/safepit/firecracker-$FC/firecracker"
is_link "$P/usr/local/bin/jailer" "$P/usr/local/lib/safepit/firecracker-$FC/jailer"
is_gone "$P/usr/local/bin/runsc"
is_file "$DATA/vmlinux"
eq "$(cat "$DATA/templates/base/rootfs.ext4")" "base agent 2.0" "base image"
eq "$(cat "$DATA/templates/coding-agent/rootfs.ext4")" "coding-agent agent 2.0" "coding-agent image"
eq "$(mode_of "$DATA/templates/base/rootfs.ext4")" 644 "mode of the image"
is_gone "$DATA/templates/base/rootfs"
has "$FAKE_LOG" "truncate -s 2G"
has "$FAKE_LOG" "truncate -s 8G"
has "$FAKE_LOG" "-L safepit-coding-a "
ok "first install with Firecracker and coding-agent"

new_server kvm
run_ok "$WORK/v1" --runtime gvisor
has "$ENVF" "SAFEPIT_RUNTIME=gvisor"
new_server
run_bad "$WORK/v1" --runtime firecracker
has "$RUN_OUT" "needs /dev/kvm"
mkdir "$P/dev/kvm" # exists, does not open
run_bad "$WORK/v1" --runtime firecracker
has "$RUN_OUT" "does not open"
untouched
run_ok "$WORK/v1"
has "$RUN_OUT" "exists but does not open"
ok "forced runtime, and /dev/kvm that does not work"

# --- 5. checksums of the runtimes ---------------------------------------

for what in firecracker vmlinux gvisor; do
  if [ "$what" = gvisor ]; then new_server; else new_server kvm; fi
  cp -R "$FAKE_WEB" "$WORK/web.good"
  for f in "$FAKE_WEB"/*"$what"*; do echo changed >> "$f"; done
  run_bad "$WORK/v1"
  has "$RUN_OUT" "checksum mismatch"
  untouched
  is_gone "$DATA/vmlinux"
  rm -rf "$FAKE_WEB"
  mv "$WORK/web.good" "$FAKE_WEB"
  run_ok "$WORK/v1"
done
ok "a changed runtime or kernel is refused, and the next run works"

new_server
for c in curl chown sleep getent truncate; do ln -s "$FAKEBIN/$c" "$WORK/minimal/$c"; done
for c in bzip2 touch ls ln find sort uniq install wc printf mktemp basename date od rmdir test cmp; do
  path=$(PATH="$BASE_PATH" command -v "$c") && case "$path" in /*) ln -s "$path" "$WORK/minimal/$c" ;; esac
done
with PATH="$WORK/minimal" run_ok "$WORK/v1" # with bzip2 and without zstd
has "$FAKE_LOG" "gvisor.tar.bz2"
ok "gVisor from the bzip2 archive"

# --- 6. runtimes and templates of the user ------------------------------

new_server
mkdir -p "$P/usr/bin" "$DATA/templates/base/rootfs"
printf '#!/bin/sh\n' > "$P/usr/bin/runsc"
chmod +x "$P/usr/bin/runsc"
echo mine > "$DATA/templates/base/rootfs/file"
run_ok "$WORK/v1"
is_gone "$P/usr/local/bin/runsc"
has "$RUN_OUT" "keeping the gVisor already on this machine"
has "$RUN_OUT" "keeping the base template"
has "$DATA/templates/base/rootfs/file" mine
new_server kvm
mkdir -p "$P/usr/bin"
printf '#!/bin/sh\n' > "$P/usr/bin/firecracker"
chmod +x "$P/usr/bin/firecracker"
run_bad "$WORK/v1"
has "$RUN_OUT" "no jailer beside it"
ok "what the user installed is kept"

# An earlier version of this script put the runtime in /usr/local/bin. A run
# moves it to the directory of its version while the server goes on: same
# content under the same names, no restart.
new_server kvm
run_ok "$WORK/v1"
LIB="$P/usr/local/lib/safepit"
for b in firecracker jailer; do
  rm -f "$P/usr/local/bin/$b"
  cp "$LIB/firecracker-$FC/$b" "$P/usr/local/bin/$b"
done
rm -rf "$LIB/firecracker-$FC"
run_ok "$WORK/v1"
has "$RUN_OUT" "moved Firecracker $FC to $LIB/firecracker-$FC"
has "$RUN_OUT" "everything is up to date"
has_not "$FAKE_LOG" "systemctl stop"
for b in firecracker jailer; do
  is_link "$P/usr/local/bin/$b" "$LIB/firecracker-$FC/$b"
  eq "$(cat "$LIB/firecracker-$FC/$b")" "$(printf '#!/bin/sh\necho %s' "$b")" "$b that was taken over"
done
# The same for gVisor, whose gvisor-bin stays where the running runsc may look.
new_server
LIB="$P/usr/local/lib/safepit"
run_ok "$WORK/v1"
rm -f "$P/usr/local/bin/runsc"
cp -R "$LIB/gvisor-$GV/runsc" "$LIB/gvisor-$GV/gvisor-bin" "$P/usr/local/bin/"
rm -rf "$LIB/gvisor-$GV"
run_ok "$WORK/v1"
is_link "$P/usr/local/bin/runsc" "$LIB/gvisor-$GV/runsc"
is_file "$LIB/gvisor-$GV/gvisor-bin/part"
is_file "$P/usr/local/bin/gvisor-bin/part"
ok "a runtime in /usr/local/bin is moved to the directory of its version, without a restart"

# A new pinned version gets a directory beside the one before, which the server
# that runs may still use.
new_server kvm
LIB="$P/usr/local/lib/safepit"
run_ok "$WORK/v1"
mv "$LIB/firecracker-$FC" "$LIB/firecracker-v1.0.0"
for b in firecracker jailer; do
  ln -sf "$LIB/firecracker-v1.0.0/$b" "$P/usr/local/bin/$b"
done
echo v1.0.0 > "$DATA/selfhost/runtime-firecracker"
run_ok "$WORK/v1" --restart
is_link "$P/usr/local/bin/firecracker" "$LIB/firecracker-$FC/firecracker"
is_file "$LIB/firecracker-v1.0.0/firecracker"
eq "$(cat "$DATA/selfhost/runtime-firecracker")" "$FC" "stamp of the runtime"
ok "a new version of the runtime keeps the one before"

# --- 7. running again ---------------------------------------------------

new_server
run_ok "$WORK/v1"
echo "# my note" >> "$ENVF"
cp "$ENVF" "$WORK/env.before"
run_ok "$WORK/v1"
has "$RUN_OUT" "everything is up to date"
has_not "$FAKE_LOG" "systemctl stop"
has_not "$FAKE_LOG" "systemctl start"
has_not "$FAKE_LOG" "sp key create"
ok "a second run changes nothing and proves again"

run_bad "$WORK/v2"
has "$RUN_OUT" "--restart"
has "$RUN_OUT" "template base"
has "$RUN_OUT" "Safepit binary"
has_not "$FAKE_LOG" "systemctl stop"
has "$DATA/templates/base/rootfs/sbin/guest-agent" "agent 1.0"
is_file "$ACTIVE"
ok "an upgrade of a running server needs --restart"

echo keep > "$DATA/user-data"
run_ok "$WORK/v2" --restart
has "$RUN_OUT" "installed safepit 2.0"
has "$DATA/templates/base/rootfs/sbin/guest-agent" "agent 2.0"
has "$DATA/user-data" keep
eq "$(cat "$KEY")" sp_test_secret_1.0 "API key after the upgrade"
cmp "$ENVF" "$WORK/env.before" || fail "server.env was changed"
has "$FAKE_LOG" "systemctl stop safepit-server.service"
has_not "$FAKE_LOG" "gvisor.tar"
is_gone "$DATA/templates/coding-agent"
ok "upgrade with --restart keeps the configuration, key and data"

run_ok "$WORK/v2" --port 9100 --egress coding
cmp "$ENVF" "$WORK/env.before" || fail "server.env was changed"
has "$RUN_OUT" "SAFEPIT_LISTEN=127.0.0.1:9100"
has "$RUN_OUT" "SAFEPIT_EGRESS_ALLOW=registry.npmjs.org"
rm "$KEY"
run_ok "$WORK/v2"
has "$FAKE_LOG" "sp key create"
eq "$(mode_of "$KEY")" 600 "mode of the new API key"
ok "options that the kept configuration overrides are reported"

run_ok "$WORK/v2" --restart --coding-agent
is_file "$DATA/templates/coding-agent/rootfs/sbin/guest-agent"
run_ok "$WORK/v1" --restart
has "$RUN_OUT" "coding-agent template installed here is not in these artifacts"
ok "coding-agent added later"

edit_env() { # <NAME> <value>
  awk -v n="$1" -v v="$2" 'index($0, n "=") == 1 {print n "=" v; next} {print}' "$WORK/env.before" > "$ENVF"
}
for bad in "SAFEPIT_RUNTIME|local" "SAFEPIT_STORE|postgres://db" "SAFEPIT_EXTRA_ARGS|--no-jailer" \
  "SAFEPIT_EXTRA_ARGS|--tls=acme" "SAFEPIT_RUNTIME|firecracker"; do
  edit_env "${bad%%|*}" "${bad#*|}"
  run_bad "$WORK/v2" --restart
  has_not "$FAKE_LOG" "systemctl stop"
done
edit_env SAFEPIT_LISTEN :8080
run_ok "$WORK/v1"
has "$RUN_OUT" "answers on every interface"
cp "$WORK/env.before" "$ENVF"
run_bad "$WORK/v1" --runtime firecracker
ok "an existing configuration decides, and an unsafe one is refused"

# A server whose unit has ExecReload and whose process answers sp server status
# hands its sandboxes over: no question, no stop.
new_server
run_ok "$WORK/v1"
with FAKE_HANDOVER=1 FAKE_LS=running run_ok "$WORK/v2"
has "$RUN_OUT" "hands its sandboxes over to the new version"
has "$FAKE_LOG" "sp server upgrade --from $WORK/v2 --unit safepit-server.service"
has_not "$FAKE_LOG" "systemctl stop"
has_not "$RUN_OUT" "--restart"
eq "$("$P/usr/local/bin/sp" version)" "safepit 2.0" "sp after the handover"
eq "$(cat "$DATA/templates/base/rootfs/sbin/guest-agent")" "base agent 2.0" "template after the handover"
is_file "$ACTIVE"
# A handover that fails leaves the binary and the templates as they were.
new_server
run_ok "$WORK/v1"
with FAKE_HANDOVER=1 FAKE_UPGRADE_RC=3 run_bad "$WORK/v2"
has "$RUN_OUT" "the handover failed"
has "$RUN_OUT" "did not finish"
has_not "$FAKE_LOG" "systemctl stop"
eq "$("$P/usr/local/bin/sp" version)" "safepit 1.0" "sp after a failed handover"
eq "$(cat "$DATA/templates/base/rootfs/sbin/guest-agent")" "base agent 1.0" "template after a failed handover"
is_file "$ACTIVE"
# Without ExecReload it is the restart of before, with its question.
new_server
run_ok "$WORK/v1"
unit="$P/etc/systemd/system/safepit-server.service"
sed '/^ExecReload=/d' "$unit" > "$unit.old" && mv "$unit.old" "$unit"
with FAKE_HANDOVER=1 FAKE_LS=running run_bad "$WORK/v2"
has "$RUN_OUT" "run again with --restart"
# Nor for a process that says it can only be restarted.
new_server
run_ok "$WORK/v1"
with FAKE_HANDOVER=restart FAKE_LS=running run_bad "$WORK/v2"
has "$RUN_OUT" "run again with --restart"
ok "a server that can hand over is upgraded without a restart; a failed handover changes nothing"

# --- 8. interruptions ---------------------------------------------------

new_server
with FAKE_KILL_AT_URL=gvisor.tar run_bad "$WORK/v1"
eq "$RC" 143 "exit code after TERM"
untouched
is_gone "$DATA/selfhost/staging"
run_ok "$WORK/v1"
ok "interrupted at a download of the first install"

for at in version create exec doctor; do
  with FAKE_KILL_AT_SP=$at run_bad "$WORK/v2" --restart
  eq "$RC" 143 "exit code after TERM at $at"
  is_file "$ACTIVE"
  is_gone "$DATA/selfhost/staging"
  [ "$at" != exec ] || has "$FAKE_LOG" "sp rm sb123"
  run_ok "$WORK/v2"
  has "$DATA/templates/base/rootfs/sbin/guest-agent" "agent 2.0"
  run_ok "$WORK/v1" --restart
done
ok "interrupted in an upgrade: the service runs again and the next run finishes"

for at in key create exec rm doctor; do
  new_server
  with FAKE_SP_FAIL=$at run_bad "$WORK/v1"
  run_ok "$WORK/v1"
done
new_server kvm
with FAKE_MKFS_RC=1 run_bad "$WORK/v1"
untouched
ok "a failed step is an error, and the next run finishes"

# Killed without a chance to clean up, in the middle of the renames.
new_server
run_ok "$WORK/v1"
echo partial > "$DATA/selfhost/runtime-gvisor"
echo partial > "$DATA/selfhost/template-base-gvisor"
rm -rf "$P/usr/local/lib/safepit/gvisor-$GV/gvisor-bin" "$DATA/templates/base/rootfs" "$ACTIVE"
mkdir -p "$DATA/selfhost/staging/base" "$P/usr/local/bin/.runsc.selfhost" "$P/usr/local/lib/safepit/.gvisor-$GV.selfhost"
run_ok "$WORK/v1"
is_file "$P/usr/local/lib/safepit/gvisor-$GV/gvisor-bin/part"
is_file "$DATA/templates/base/rootfs/sbin/guest-agent"
is_gone "$P/usr/local/bin/.runsc.selfhost"
is_gone "$P/usr/local/lib/safepit/.gvisor-$GV.selfhost"
# Stopped after the directory was renamed, before the links.
new_server kvm
run_ok "$WORK/v1"
echo partial > "$DATA/selfhost/runtime-firecracker"
rm -f "$P/usr/local/bin/jailer" "$ACTIVE"
run_ok "$WORK/v1"
is_link "$P/usr/local/bin/jailer" "$P/usr/local/lib/safepit/firecracker-$FC/jailer"
eq "$(cat "$DATA/selfhost/runtime-firecracker")" "$FC" "stamp of the runtime"
ok "half installed files are installed again"

# --- 9. Tailscale -------------------------------------------------------

new_server
run_bad "$WORK/v1" --tailscale
has "$RUN_OUT" "Tailscale is not installed"
untouched
cat > "$WORK/fix/ts.sh" <<EOF
echo "installer ran" >> "\$FAKE_LOG"
cp "$TSBIN/tailscale" "$FAKEBIN/tailscale"
echo NeedsLogin > "\$FAKE_TS/state"
EOF
web https://tailscale.com/install.sh "$WORK/fix/ts.sh"
run_ok "$WORK/v1" --tailscale --install-tailscale
rm "$FAKEBIN/tailscale"
has "$FAKE_LOG" "installer ran"
has "$FAKE_LOG" "tailscale up --timeout=10m"
has "$RUN_OUT" "log in"
ok "Tailscale missing"

new_server
export PATH="$TS_PATH"
run_bad "$WORK/v1" --tailscale
has "$RUN_OUT" "does not answer"
echo NeedsLogin > "$FAKE_TS/state"
with FAKE_TS_UP_RC=1 run_bad "$WORK/v1" --tailscale
untouched
printf 'tskey-auth-secret\n' > "$WORK/authkey"
(cd "$WORK" && run_ok "$WORK/v1" --tailscale --tailscale-auth-key-file authkey) || exit 1
has "$FAKE_LOG" "--auth-key=file:$WORK/authkey"
has_not "$FAKE_LOG" tskey-auth
has_not "$RUN_OUT" tskey-auth
run_bad "$WORK/v1" --tailscale --tailscale-auth-key-file "$WORK/no-such-file"
ok "Tailscale not logged in"

new_server
export PATH="$TS_PATH"
echo Running > "$FAKE_TS/state"
run_ok "$WORK/v1" --tailscale
has_not "$FAKE_LOG" "tailscale up"
has "$FAKE_LOG" "tailscale serve --bg --tcp=8080 tcp://127.0.0.1:8080"
has_not "$FAKE_LOG" funnel
has "$ENVF" "SAFEPIT_LISTEN=127.0.0.1:8080"
has "$ENVF" "SAFEPIT_PUBLIC_URL=http://box.tail1234.ts.net:8080"
has "$ENVF" "SAFEPIT_DOMAIN=box.internal"
has "$ENVF" "SAFEPIT_EXTRA_ARGS=--preview-dns=100.64.0.7:53"
has "$RUN_OUT" "restrict to domain  safepit.box.internal"
has "$RUN_OUT" "sp login --url http://box.tail1234.ts.net:8080"
with FAKE_DNS=100.64.0.7 run_ok "$WORK/v1" --tailscale
has "$RUN_OUT" ".safepit.box.internal:8080"
has_not "$RUN_OUT" "nameserver" # the names resolve already
has_not "$RUN_OUT" "not applied"
run_ok "$WORK/v1" --tailscale
has_not "$FAKE_LOG" "tailscale serve --bg"
run_ok "$WORK/v1"
has "$RUN_OUT" "sp login --url http://box.tail1234.ts.net:8080"
run "$WORK/v1" --uninstall
eq "$RC" 0 "uninstall"
has "$FAKE_LOG" "tailscale serve --tcp=8080 off"
ok "Tailscale running"

new_server
export PATH="$TS_PATH"
echo Running > "$FAKE_TS/state"
with FAKE_TS_NAME="" FAKE_TS_CAP=dns-subdomain-resolve run_ok "$WORK/v1" --tailscale
has "$ENVF" "SAFEPIT_PUBLIC_URL=http://100.64.0.7:8080"
has "$ENVF" "SAFEPIT_DOMAIN=internal"
has "$RUN_OUT" "restrict to domain  safepit.internal"
# The tailnet resolves the names under the machine's: nothing to set up.
new_server
export PATH="$TS_PATH"
echo Running > "$FAKE_TS/state"
with FAKE_TS_CAP=dns-subdomain-resolve run_ok "$WORK/v1" --tailscale
has "$ENVF" "SAFEPIT_DOMAIN=box.tail1234.ts.net"
grep -qx "SAFEPIT_EXTRA_ARGS=" "$ENVF" || fail "a DNS flag that is not needed"
has "$RUN_OUT" "http://<port>-<id>.safepit.box.tail1234.ts.net:8080"
has_not "$RUN_OUT" "nameserver"
# Another DNS server on this machine; one on another address is no obstacle.
for listener in "0.0.0.0:53" "*:53" "[::]:53" "100.64.0.7:53" "0.0.0.0%eth0:53"; do
  new_server
  export PATH="$TS_PATH"
  echo Running > "$FAKE_TS/state"
  with FAKE_SS="$listener" run_ok "$WORK/v1" --tailscale
  has "$RUN_OUT" "uses the DNS port"
  has "$ENVF" "SAFEPIT_DOMAIN=localhost"
  has_not "$ENVF" "SAFEPIT_EXTRA_ARGS=--"
done
new_server
export PATH="$TS_PATH"
echo Running > "$FAKE_TS/state"
with FAKE_SS="127.0.0.53%lo:53" run_ok "$WORK/v1" --tailscale
has "$ENVF" "SAFEPIT_DOMAIN=box.internal"
# The tailnet learns the names later: said, not done.
cp "$ENVF" "$WORK/env.before"
with FAKE_TS_CAP=dns-subdomain-resolve run_ok "$WORK/v1" --tailscale
has "$RUN_OUT" "SAFEPIT_DOMAIN=box.tail1234.ts.net"
cmp -s "$ENVF" "$WORK/env.before" || fail "the configuration changed"
# The server got another address in the tailnet.
edit_env SAFEPIT_EXTRA_ARGS --preview-dns=100.64.0.8:53
run_ok "$WORK/v1" --tailscale
has "$RUN_OUT" "SAFEPIT_EXTRA_ARGS: change it to --preview-dns=100.64.0.7:53"
# First without Tailscale, then with it.
new_server
run_ok "$WORK/v1"
export PATH="$TS_PATH"
echo Running > "$FAKE_TS/state"
run_ok "$WORK/v1" --tailscale
has "$RUN_OUT" "SAFEPIT_DOMAIN=box.internal"
has "$RUN_OUT" "SAFEPIT_EXTRA_ARGS: add --preview-dns=100.64.0.7:53"
# A domain of the user's own stays without a word.
edit_env SAFEPIT_DOMAIN example.com
edit_env SAFEPIT_PUBLIC_URL http://box.tail1234.ts.net:8080
run_ok "$WORK/v1" --tailscale
has_not "$RUN_OUT" "not applied"
new_server
export PATH="$TS_PATH"
echo Running > "$FAKE_TS/state"
with FAKE_DNS=203.0.113.9 run_ok "$WORK/v1" --tailscale --preview-domain example.com
has "$ENVF" "SAFEPIT_DOMAIN=example.com"
has "$RUN_OUT" "*.safepit.example.com  A  100.64.0.7"
with FAKE_DNS=100.64.0.7 run_ok "$WORK/v1" --tailscale --preview-domain example.com
has_not "$RUN_OUT" "does not resolve"
ok "previews over the tailnet"

for conf in '{"TCP":{"8080":{"TCPForward":"127.0.0.1:3000"}}}' \
  '{"TCP":{"8080":{"HTTP":true}},"Web":{"box:8080":{"Handlers":{"/":{"Proxy":"http://127.0.0.1:3000"}}}}}' \
  '{"TCP":{"8080":{"TCPForward":"127.0.0.1:8080"}},"AllowFunnel":{"box:8080":true}}' \
  '{"TCP":{"443":{"HTTPS":true}},"Web":{"box:443":{"Handlers":{"/":{"Proxy":"http://127.0.0.1:8080"}}}},"AllowFunnel":{"box:443":true}}'; do
  new_server
  export PATH="$TS_PATH"
  echo Running > "$FAKE_TS/state"
  printf '%s\n' "$conf" > "$FAKE_TS/serve.json"
  run_bad "$WORK/v1" --tailscale
  untouched
  eq "$(cat "$FAKE_TS/serve.json")" "$conf" "serve configuration"
done
# HTTPS for the tailnet only, on another port, is not Funnel.
printf '%s\n' '{"TCP":{"443":{"HTTPS":true}},"Web":{"box:443":{"Handlers":{"/":{"Proxy":"http://127.0.0.1:8080"}}}}}' > "$FAKE_TS/serve.json"
run_ok "$WORK/v1" --tailscale
edit_env SAFEPIT_LISTEN :8080
run_bad "$WORK/v1" --tailscale
has "$RUN_OUT" "SAFEPIT_LISTEN=127.0.0.1:8080"
ok "other uses of tailscale serve, and Funnel, are refused"

# --- 10. questions ------------------------------------------------------

# answers <line...>: what is typed on the terminal of the server.
answers() { printf '%s\n' "$@" > "$P/dev/tty"; }

new_server
answers "" # Enter
run_ok "$WORK/v2"
has "$RUN_OUT" "Install the coding agents"
is_file "$DATA/templates/coding-agent/rootfs/sbin/guest-agent"
has "$RUN_OUT" "sp code"
has "$RUN_OUT" "sp connect root@testhost"
has_not "$RUN_OUT" "tailnet"
run_ok "$WORK/v2" # nothing is left to ask
has_not "$RUN_OUT" "[Y/n]"
new_server
answers what no
run_ok "$WORK/v2"
eq "$(grep -c 'Install the coding agents' "$RUN_OUT")" 2 "questions after an answer that is none"
is_gone "$DATA/templates/coding-agent"
has "$RUN_OUT" "again with --coding-agent"
answers y
run_ok "$WORK/v2" # a no is remembered
has_not "$RUN_OUT" "[Y/n]"
run_ok "$WORK/v2" --coding-agent --restart
is_file "$DATA/templates/coding-agent/rootfs/sbin/guest-agent"
new_server
: > "$P/dev/tty" # it ends without an answer
run_ok "$WORK/v2"
is_gone "$DATA/templates/coding-agent"
# Nothing to offer: no such template, or no room for it.
new_server
answers y
run_ok "$WORK/v1"
has_not "$RUN_OUT" "[Y/n]"
new_server
answers y
with FAKE_FREE_KB=8000000 run_ok "$WORK/v2"
has "$RUN_OUT" "the coding agents need 12"
is_gone "$DATA/templates/coding-agent"
# --yes needs no terminal; without either, it is as if nobody answered.
new_server
run_ok "$WORK/v2" --yes
is_file "$DATA/templates/coding-agent/rootfs/sbin/guest-agent"
new_server
run_ok "$WORK/v2"
is_gone "$DATA/templates/coding-agent"
has_not "$RUN_OUT" "[Y/n]"
ok "the coding agents are offered"

new_server
export PATH="$TS_PATH"
echo Running > "$FAKE_TS/state"
answers y
run_ok "$WORK/v1"
has "$RUN_OUT" "This server is in your tailnet"
has "$ENVF" "SAFEPIT_PUBLIC_URL=http://box.tail1234.ts.net:8080"
has "$FAKE_LOG" "tailscale serve --bg --tcp=8080"
has "$RUN_OUT" "sp connect root@box.tail1234.ts.net"
new_server
export PATH="$TS_PATH"
echo Running > "$FAKE_TS/state"
answers n
run_ok "$WORK/v1"
has "$ENVF" "SAFEPIT_PUBLIC_URL=http://localhost:8080"
has_not "$FAKE_LOG" "tailscale serve --bg"
run_ok "$WORK/v1"
has_not "$RUN_OUT" "[Y/n]"
for state in "" NeedsLogin; do # not offered
  new_server
  export PATH="$TS_PATH"
  [ -z "$state" ] || echo "$state" > "$FAKE_TS/state"
  run_ok "$WORK/v1" --yes
  has_not "$FAKE_LOG" "tailscale serve --bg"
  has_not "$FAKE_LOG" "tailscale up"
done
new_server
export PATH="$TS_PATH"
echo Running > "$FAKE_TS/state"
echo '{"TCP":{"8080":{"TCPForward":"127.0.0.1:8080"}},"AllowFunnel":{"box:8080":true}}' > "$FAKE_TS/serve.json"
run_ok "$WORK/v1" --yes
has "$ENVF" "SAFEPIT_PUBLIC_URL=http://localhost:8080"
ok "Tailscale is offered on a server that is in a tailnet"

# The addresses of an install without Tailscale are changed, and nothing else.
new_server
run_ok "$WORK/v1" --egress coding
echo "# my note" >> "$ENVF"
export PATH="$TS_PATH"
echo Running > "$FAKE_TS/state"
with FAKE_LS=none run_ok "$WORK/v1" --tailscale
has "$ENVF" "SAFEPIT_PUBLIC_URL=http://box.tail1234.ts.net:8080"
has "$ENVF" "SAFEPIT_DOMAIN=box.internal"
has "$ENVF" "SAFEPIT_EXTRA_ARGS=--preview-dns=100.64.0.7:53"
has "$ENVF" "SAFEPIT_EGRESS_ALLOW=registry.npmjs.org"
has "$ENVF" "# my note"
eq "$(mode_of "$ENVF")" 600 "mode of server.env"
has "$FAKE_LOG" "systemctl stop"
has_not "$RUN_OUT" "not applied"
new_server
run_ok "$WORK/v1"
cp "$ENVF" "$WORK/env.before"
export PATH="$TS_PATH"
echo Running > "$FAKE_TS/state"
with FAKE_LS=running run_ok "$WORK/v1" --tailscale
cmp "$ENVF" "$WORK/env.before" || fail "server.env was changed while a sandbox runs"
has_not "$FAKE_LOG" "systemctl stop"
has "$RUN_OUT" "SAFEPIT_PUBLIC_URL=http://box.tail1234.ts.net:8080"
ok "Tailscale added later"

new_server
run_ok "$WORK/v1"
with FAKE_LS="none hibernated lost" run_ok "$WORK/v2"
has "$RUN_OUT" "no sandbox runs"
has "$RUN_OUT" "installed safepit 2.0"
for ls in running paused creating "hibernated error" ""; do
  with FAKE_LS="$ls" run_bad "$WORK/v1"
  has "$RUN_OUT" "run again with --restart"
  has_not "$FAKE_LOG" "systemctl stop"
done
# Sandboxes of another owner are not in the list.
with FAKE_LS=none FAKE_OWNER=ana run_bad "$WORK/v1"
has "$RUN_OUT" "run again with --restart"
with FAKE_LS="running paused" run_bad "$WORK/v1" --yes
answers ""
with FAKE_LS="running paused" run_bad "$WORK/v1"
has "$RUN_OUT" "ends the sandboxes that run (2)"
has_not "$FAKE_LOG" "systemctl stop"
answers yes
with FAKE_LS="running paused" run_ok "$WORK/v1"
has "$RUN_OUT" "installed safepit 1.0"
ok "a restart that ends nothing needs no --restart, and another one is asked for"

# apt-get installs what is missing, as root and once.
new_server
cp -R "$WORK/minimal" "$WORK/debian"
rm "$WORK/debian/bzip2"
cat > "$WORK/debian/apt-get" <<EOF
#!/bin/sh
printf 'apt-get %s root=%s\n' "\$*" "\${FAKE_AS_ROOT:-no}" >> "\$FAKE_LOG"
[ -z "\${FAKE_APT_RC:-}" ] || exit "\$FAKE_APT_RC"
[ "\$1" != install ] || ln -sf "$FAKEBIN/zstd" "$WORK/debian/zstd"
EOF
chmod +x "$WORK/debian/apt-get"
with PATH="$WORK/debian" FAKE_APT_RC=100 run_bad "$WORK/v1"
has "$RUN_OUT" "apt-get could not install: zstd"
untouched
with PATH="$WORK/debian" run_ok "$WORK/v1"
has "$FAKE_LOG" "apt-get install -y -qq zstd root=1"
eq "$(grep -c 'apt-get install' "$FAKE_LOG")" 1 "installs with apt-get"
ok "missing tools are installed on Debian"

# What the summary calls this server: the address that the user came to.
new_server
run_ok "$WORK/v1"
has "$RUN_OUT" "sp connect root@testhost"
export SSH_CONNECTION="198.51.100.9 50000 203.0.113.4 22" SUDO_USER=ana
run_ok "$WORK/v1"
unset SSH_CONNECTION SUDO_USER
has "$RUN_OUT" "sp connect ana@203.0.113.4"
has "$RUN_OUT" "ssh ana@203.0.113.4 sudo cat"
new_server
run_ok "$WORK/alone" --release v3.0.0 --yes
has "$RUN_OUT" "curl -fsSL $REPO/releases/download/v3.0.0/install-cli.sh | sh -s -- --server root@testhost"
ok "the summary has the command for the user's computer"

# --- 11. uninstall ------------------------------------------------------

new_server
run_ok "$WORK/v1"
run "$WORK/v1" --uninstall
eq "$RC" 0 "uninstall"
has "$RUN_OUT" "rm -rf $P/usr/local/bin/runsc $P/usr/local/lib/safepit/gvisor-$GV"
has_not "$RUN_OUT" "firecracker" # not installed by this script
is_gone "$P/usr/local/bin/sp"
is_gone "$P/etc/systemd/system/safepit-server.service"
is_gone "$ACTIVE"
is_file "$ENVF"
is_file "$KEY"
is_file "$P/usr/local/bin/runsc"
is_file "$DATA/templates/base/rootfs/sbin/guest-agent"
run_ok "$WORK/v1"
eq "$(cat "$KEY")" sp_test_secret_1.0 "API key after a new install"
ok "uninstall keeps the data, and a new install finds it"

# --- 12. data volume ----------------------------------------------------

# What a volume needs; cp clones nothing unless told to.
VOLBIN="$WORK/volbin"
mkdir "$VOLBIN"
cat > "$VOLBIN/cp" <<'EOF'
#!/bin/sh
if [ "$1" = --reflink=always ]; then
  printf 'cp --reflink %s\n' "$2" >> "$FAKE_LOG"
  exit "${FAKE_REFLINK_RC:-1}"
fi
exec /bin/cp "$@"
EOF
cat > "$VOLBIN/fallocate" <<'EOF'
#!/bin/sh
printf 'fallocate %s\n' "$*" >> "$FAKE_LOG"
[ -z "${FAKE_FALLOCATE_RC:-}" ] || exit "$FAKE_FALLOCATE_RC"
echo empty > "$3"
EOF
cat > "$VOLBIN/mkfs.xfs" <<'EOF'
#!/bin/sh
printf 'mkfs.xfs %s\n' "$*" >> "$FAKE_LOG"
[ -z "${FAKE_MKFS_XFS_RC:-}" ] || exit "$FAKE_MKFS_XFS_RC"
for f; do :; done
echo xfs > "$f"
EOF
chmod +x "$VOLBIN"/*
VOL_PATH="$VOLBIN:$BASE_PATH"
# volume_server: a first install where a volume can be made.
volume_server() {
  new_server kvm
  : > "$P/dev/loop-control"
  printf 'nodev\tsysfs\n\text4\n\txfs\n' > "$P/proc/filesystems"
  IMG="$P/var/lib/safepit.xfs"
  MOUNT="$P/etc/systemd/system/var-lib-safepit.mount"
  DROPIN="$P/etc/systemd/system/safepit-server.service.d/data-volume.conf"
}
no_volume() {
  is_gone "$IMG"
  is_gone "$MOUNT"
  is_gone "$DROPIN"
  has_not "$FAKE_LOG" "var-lib-safepit.mount"
}

volume_server
with PATH="$VOL_PATH" run_ok "$WORK/v1"
is_file "$IMG"
eq "$(cat "$IMG")" xfs "image"
eq "$(mode_of "$IMG")" 600 "mode of the image"
# 40 GiB free: a quarter stays with the system.
has "$FAKE_LOG" "fallocate -l 30G $IMG"
has "$FAKE_LOG" "mkfs.xfs -q -L safepit-data -m reflink=1 $IMG"
has "$MOUNT" "What=/var/lib/safepit.xfs"
has "$MOUNT" "Where=/var/lib/safepit"
has "$MOUNT" "Type=xfs"
has "$MOUNT" "Options=loop"
has "$MOUNT" "WantedBy=multi-user.target"
has "$DROPIN" "RequiresMountsFor=/var/lib/safepit"
has "$DROPIN" "losetup --direct-io=on"
has_not "$MOUNT" "$P"
has_not "$DROPIN" "$P"
has "$FAKE_LOG" "systemctl enable --now var-lib-safepit.mount"
is_file "$P/fake-systemd/var-lib-safepit.mount"
# Mounted before the first file of the data directory.
[ "$(grep -n 'var-lib-safepit.mount' "$FAKE_LOG" | head -n 1 | cut -d: -f1)" -lt "$(grep -n '^sp key create' "$FAKE_LOG" | cut -d: -f1)" ] ||
  fail "the volume is mounted after the data directory is used"
eq "$(mode_of "$DATA")" 700 "mode of the data directory"
has "$RUN_OUT" "data volume: 30 GiB of XFS with reflink"
is_file "$DATA/templates/base/rootfs.ext4"
ok "a first install of Firecracker puts the data on an XFS volume"

with PATH="$VOL_PATH" run_ok "$WORK/v1"
has "$RUN_OUT" "everything is up to date"
has_not "$FAKE_LOG" "fallocate"
has_not "$FAKE_LOG" "mkfs.xfs"
ok "a second run keeps the volume as it is"

# A volume that does not mount stops the run: the data is on it.
rm "$P/fake-systemd/var-lib-safepit.mount"
with PATH="$VOL_PATH" FAKE_MOUNT_RC=1 run_bad "$WORK/v1"
has "$RUN_OUT" "does not mount"
has_not "$FAKE_LOG" "sp "
with PATH="$VOL_PATH" run_ok "$WORK/v1"
ok "a volume that does not mount is an error"

run "$WORK/v1" --uninstall
eq "$RC" 0 "uninstall"
is_gone "$MOUNT"
is_gone "$DROPIN"
is_gone "$P/fake-systemd/var-lib-safepit.mount"
has "$FAKE_LOG" "systemctl disable --now var-lib-safepit.mount"
is_file "$IMG"
has "$RUN_OUT" "kept the data volume /var/lib/safepit.xfs"
# What an unmounted volume leaves: its empty mount point.
rm -rf "$DATA"
mkdir -m 0700 "$DATA"
with PATH="$VOL_PATH" run_ok "$WORK/v1"
is_file "$MOUNT"
is_file "$DROPIN"
has "$RUN_OUT" "mounting the data volume"
has_not "$FAKE_LOG" "fallocate"
has_not "$FAKE_LOG" "mkfs.xfs"
ok "uninstall unmounts the volume and keeps it; a new install mounts it again"

# Where it cannot be made, the install is as before and says why.
volume_server
with PATH="$VOL_PATH" FAKE_REFLINK_RC=0 run_ok "$WORK/v1"
no_volume
has "$RUN_OUT" "reflink"
has_not "$RUN_OUT" "warning: "
volume_server
with PATH="$VOL_PATH" FAKE_FREE_KB=12582912 run_ok "$WORK/v1"
no_volume
has "$RUN_OUT" "12 GiB free"
volume_server
rm "$P/dev/loop-control"
with PATH="$VOL_PATH" run_ok "$WORK/v1"
no_volume
has "$RUN_OUT" "no loop devices"
volume_server
printf 'nodev\tsysfs\n\text4\n' > "$P/proc/filesystems"
with PATH="$VOL_PATH" run_ok "$WORK/v1"
no_volume
has "$RUN_OUT" "no XFS"
volume_server
mkdir -p "$P/run/systemd"
echo lxc > "$P/run/systemd/container"
with PATH="$VOL_PATH" run_ok "$WORK/v1"
no_volume
has "$RUN_OUT" "container"
volume_server
mkdir -p "$P/sys/fs/selinux"
echo 1 > "$P/sys/fs/selinux/enforce"
with PATH="$VOL_PATH" run_ok "$WORK/v1"
no_volume
has "$RUN_OUT" "SELinux"
volume_server
with PATH="$VOL_PATH" FAKE_FALLOCATE_RC=95 run_ok "$WORK/v1"
no_volume
has "$RUN_OUT" "fallocate"
volume_server
with PATH="$VOL_PATH" FAKE_MKFS_XFS_RC=1 run_ok "$WORK/v1"
no_volume
volume_server
with PATH="$VOL_PATH" FAKE_MOUNT_RC=1 run_ok "$WORK/v1"
is_gone "$IMG"
is_gone "$MOUNT"
is_gone "$DROPIN"
has "$RUN_OUT" "did not mount"
is_file "$DATA/templates/base/rootfs.ext4"
ok "without room, loop, XFS or a working mount, or in a container or under SELinux, the data stays where it was"

# mkfs.xfs is installed on Debian, or the install goes on without it. The script
# looks in the sbin directories too, so a machine that has it can't miss it.
real_xfs=""
for d in /usr/local/sbin /usr/sbin /sbin; do
  [ ! -x "$d/mkfs.xfs" ] || real_xfs="$d/mkfs.xfs"
done
if [ -n "$real_xfs" ]; then
  echo "skip - xfsprogs through apt-get: $real_xfs is installed on this machine"
else
  mkdir "$WORK/noxfs"
  for f in "$WORK/minimal"/*; do ln -s "$(readlink "$f")" "$WORK/noxfs/"; done
  for c in mkfs.ext4 unshare zstd; do ln -sf "$FAKEBIN/$c" "$WORK/noxfs/$c"; done
  for c in cp fallocate; do ln -sf "$VOLBIN/$c" "$WORK/noxfs/$c"; done
  volume_server
  with PATH="$WORK/noxfs" run_ok "$WORK/v1"
  no_volume
  has "$RUN_OUT" "xfsprogs"
  cat > "$WORK/noxfs/apt-get" <<EOF
#!/bin/sh
printf 'apt-get %s\n' "\$*" >> "\$FAKE_LOG"
[ -z "\${FAKE_APT_RC:-}" ] || exit "\$FAKE_APT_RC"
[ "\$1" != install ] || ln -sf "$VOLBIN/mkfs.xfs" "$WORK/noxfs/mkfs.xfs"
EOF
  chmod +x "$WORK/noxfs/apt-get"
  volume_server
  with PATH="$WORK/noxfs" FAKE_APT_RC=100 run_ok "$WORK/v1"
  no_volume
  volume_server
  with PATH="$WORK/noxfs" run_ok "$WORK/v1"
  has "$FAKE_LOG" "apt-get install -y -qq xfsprogs"
  is_file "$IMG"
  is_file "$MOUNT"
  ok "xfsprogs is installed with apt-get, or the data stays where it was"
fi

# gVisor, and installs that exist, are left as they are.
volume_server
rm "$P/dev/kvm"
with PATH="$VOL_PATH" run_ok "$WORK/v1"
no_volume
has_not "$FAKE_LOG" "cp --reflink"
volume_server
with PATH="$VOL_PATH" run_ok "$WORK/v1" --runtime gvisor
no_volume
volume_server
rm "$P/dev/loop-control"
run_ok "$WORK/v1" # installed before volumes
: > "$P/dev/loop-control"
with PATH="$VOL_PATH" run_ok "$WORK/v1"
no_volume
has "$RUN_OUT" "Data volume"
has "$RUN_OUT" "everything is up to date"
# A data directory without a configuration is not covered either.
volume_server
mkdir -p "$DATA"
echo mine > "$DATA/f"
with PATH="$VOL_PATH" run_ok "$WORK/v1"
no_volume
eq "$(cat "$DATA/f")" mine "a file in the data directory"
ok "gVisor and existing installs are not moved to a volume"

echo "all selfhost tests passed"
