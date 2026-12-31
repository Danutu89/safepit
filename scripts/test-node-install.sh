#!/bin/sh
# Test scripts/node-install.sh on a development machine (macOS/Linux) without
# touching the system: a temporary SAFEPIT_INSTALL_ROOT, a fake network and fake
# uname/id/sudo/systemctl/sp through PATH, as in test-selfhost.sh. install.sh is
# the real one. Only the pinned checksums are replaced, in a copy of the script,
# with those of the small archives made here.
#
# Run with:  sh scripts/test-node-install.sh
#            SAFEPIT_TEST_SH=/bin/dash /bin/dash scripts/test-node-install.sh

set -eu

ROOT=$(cd "$(dirname "$0")/.." && pwd)
TEST_SH="${SAFEPIT_TEST_SH:-sh}"

WORK=$(mktemp -d "${TMPDIR:-/tmp}/safepit-test-node.XXXXXX")
WORK=$(cd "$WORK" && pwd -P)
trap 'rm -rf "${WORK:?}"' EXIT
trap 'exit 130' HUP INT TERM

RUN_OUT="$WORK/last.out"
FAKE_LOG="$WORK/calls.log"
FAKE_WEB="$WORK/web"
export FAKE_LOG FAKE_WEB
: > "$RUN_OUT"
: > "$FAKE_LOG"
unset SAFEPIT_JOIN_TOKEN SAFEPIT_JOIN_TOKEN_FILE AWS_ACCESS_KEY_ID AWS_SECRET_ACCESS_KEY SUDO_USER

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
# before <first> <second>: the order of two calls.
before() {
  a=$(grep -nF -- "$1" "$FAKE_LOG" | head -n 1 | cut -d: -f1)
  b=$(grep -nF -- "$2" "$FAKE_LOG" | head -n 1 | cut -d: -f1)
  { [ -n "$a" ] && [ -n "$b" ] && [ "$a" -lt "$b" ]; } || fail "expected '$1' before '$2'"
}

# --- fakes --------------------------------------------------------------

FAKEBIN="$WORK/bin"
mkdir -p "$FAKEBIN" "$FAKE_WEB"

cat > "$FAKEBIN/uname" <<'EOT'
#!/bin/sh
case "${1:-}" in
  -m) echo "${FAKE_ARCH:-x86_64}" ;;
  -r) echo "${FAKE_RELEASE:-6.12.1-test}" ;;
  *) echo "${FAKE_OS:-Linux}" ;;
esac
EOT
cat > "$FAKEBIN/id" <<'EOT'
#!/bin/sh
[ -n "${FAKE_AS_ROOT:-}" ] && echo 0 || echo 1000
EOT
# As the real one: the environment does not pass.
cat > "$FAKEBIN/sudo" <<'EOT'
#!/bin/sh
printf 'sudo %s\n' "$*" >> "$FAKE_LOG"
unset SAFEPIT_JOIN_TOKEN SAFEPIT_JOIN_TOKEN_FILE AWS_ACCESS_KEY_ID AWS_SECRET_ACCESS_KEY
export FAKE_AS_ROOT=1
exec "$@"
EOT
for c in chown sleep flock; do printf '#!/bin/sh\nexit 0\n' > "$FAKEBIN/$c"; done
cat > "$FAKEBIN/df" <<'EOT'
#!/bin/sh
echo "Filesystem 1024-blocks Used Available Capacity Mounted on"
echo "/dev/fake 99999999 1 ${FAKE_FREE_KB:-41943040} 1% /"
EOT
cat > "$FAKEBIN/apt-get" <<'EOT'
#!/bin/sh
printf 'apt-get %s\n' "$*" >> "$FAKE_LOG"
exit "${FAKE_APT_RC:-0}"
EOT
# cp --reflink=always works only where the test says so.
cat > "$FAKEBIN/cp" <<'EOT'
#!/bin/sh
if [ "$1" = --reflink=always ]; then
  [ -n "${FAKE_REFLINK:-}" ] || exit 1
  shift
fi
exec /bin/cp "$@"
EOT
cat > "$FAKEBIN/fallocate" <<'EOT'
#!/bin/sh
printf 'fallocate %s\n' "$*" >> "$FAKE_LOG"
: > "$3"
EOT
for c in mkfs.xfs mkfs.ext4; do
  cat > "$FAKEBIN/$c" <<'EOT'
#!/bin/sh
printf '%s %s\n' "${0##*/}" "$*" >> "$FAKE_LOG"
exit "${FAKE_MKFS_RC:-0}"
EOT
done
cat > "$FAKEBIN/systemctl" <<'EOT'
#!/bin/sh
printf 'systemctl %s\n' "$*" >> "$FAKE_LOG"
state="$SAFEPIT_INSTALL_ROOT/fake-systemd"
mkdir -p "$state"
cmd=$1
shift
rc=0
if [ "$cmd" = disable ]; then
  # As the real one: a unit that is not installed, and none is stopped.
  for u; do
    case "$u" in -*) continue ;; esac
    [ -e "$SAFEPIT_INSTALL_ROOT/etc/systemd/system/$u" ] || exit 1
  done
fi
for u; do
  case "$u" in -*|*'*'*|*@.service) continue ;; esac
  case "$cmd:$u" in
    start:*.mount|enable:*.mount) [ -z "${FAKE_MOUNT_RC:-}" ] || { rc=$FAKE_MOUNT_RC; continue; } ;;
    start:safepit-node.service|enable:safepit-node.service)
      # The gateway said no: the process ends.
      [ -z "${FAKE_JOIN_REFUSED:-}" ] || continue
      echo secret > "$SAFEPIT_INSTALL_ROOT/var/lib/safepit-node/node-token"
      ;;
  esac
  case "$cmd" in
    start|enable) echo active > "$state/$u" ;;
    stop|disable) rm -f "${state:?}/${u:?}" ;;
    is-active) [ -e "$state/$u" ] || rc=3 ;;
  esac
done
exit "$rc"
EOT
# The network: https URLs are files in $FAKE_WEB; install.sh reads file:// URLs.
cat > "$FAKEBIN/curl" <<'EOT'
#!/bin/sh
all="$*"
out=/dev/null
url=""
while [ "$#" -gt 0 ]; do
  case "$1" in
    -o) out=$2; shift ;;
    http://*|https://*|file://*) url=$1 ;;
  esac
  shift
done
printf 'curl %s\n' "$url" >> "$FAKE_LOG"
case "$url" in
  file://*) exec cat "${url#file://}" > "$out" ;;
esac
case "$all" in
  *"--proto =https --proto-redir =https"*) ;;
  *) echo "fake curl: download that is not limited to https" >&2; exit 1 ;;
esac
f="$FAKE_WEB/$(printf '%s' "$url" | tr '/:' '__')"
[ -f "$f" ] || { echo "curl: (22) 404" >&2; exit 22; }
cat "$f" > "$out"
EOT
chmod +x "$FAKEBIN"/*
if ! command -v sha256sum >/dev/null 2>&1; then
  for a in 256 512; do
    printf '#!/bin/sh\nexec shasum -a %s "$@"\n' "$a" > "$FAKEBIN/sha${a}sum"
    chmod +x "$FAKEBIN/sha${a}sum"
  done
fi
export PATH="$FAKEBIN:$PATH"

# --- fixtures -----------------------------------------------------------

web() { # <url> <file>
  /bin/cp "$2" "$FAKE_WEB/$(printf '%s' "$1" | tr '/:' '__')"
}
pin() { sed -n "s/^ *$1=//p" "$ROOT/scripts/node-install.sh" | head -n 1; }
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
done
tar -czf fc.tgz "release-$FC-x86_64" "release-$FC-aarch64"
mkdir -p gv/gvisor-bin
printf '#!/bin/sh\necho runsc\n' > gv/runsc
echo part > gv/gvisor-bin/part
chmod 0755 gv/runsc
(cd gv && tar -cf - . | bzip2 -c > ../gv.bz2)
echo "kernel image" > vmlinux
for m in x86_64 aarch64; do
  web "$(pin FC_URL)/$FC/firecracker-$FC-$m.tgz" fc.tgz
  web "$(pin KERNEL_URL)/$m/vmlinux-$KV" vmlinux
  web "$(pin GV_URL)/$GV/$m/gvisor.tar.bz2" gv.bz2
done
sed -e "s/^\( *FC_SHA256\)=.*/\1=$(sum 256 fc.tgz)/" \
  -e "s/^\( *KERNEL_SHA256\)=.*/\1=$(sum 256 vmlinux)/" \
  -e "s/^\( *GV_SHA512_bz2\)=.*/\1=$(sum 512 gv.bz2)/" \
  "$ROOT/scripts/node-install.sh" > "$WORK/node-install.sh"
[ "$(grep -c "=$(sum 256 fc.tgz)\$" "$WORK/node-install.sh")" = 2 ] || fail "the pins are not where this test looks for them"

BUNDLE="$WORK/release"
mkdir "$BUNDLE"
for a in amd64 arm64; do
  cat > "$BUNDLE/safepit-linux-$a" <<'EOT'
#!/bin/sh
printf 'sp %s\n' "$*" >> "$FAKE_LOG"
env | grep -E 'JOIN_TOKEN=|AWS_' | sed 's/^/sp has in its environment: /' >> "$FAKE_LOG"
case "$1 ${2:-}" in
  "version ") echo "safepit 1.0" ;;
  "node check") [ -z "${FAKE_CHECK_RC:-}" ] || { echo "FAIL  disk: slow"; exit "$FAKE_CHECK_RC"; } ;;
  "template pull") exit "${FAKE_PULL_RC:-0}" ;;
esac
EOT
  chmod 0755 "$BUNDLE/safepit-linux-$a"
  echo "base $a" > "$BUNDLE/base-rootfs-$a.tar.gz"
done
cp "$ROOT/scripts/install.sh" "$ROOT/deploy/systemd/safepit-node.service" "$BUNDLE/"
(cd "$BUNDLE" && for f in *; do printf '%s  %s\n' "$(sum 256 "$f")" "$f"; done > "$WORK/sums" && mv "$WORK/sums" SHA256SUMS)

GW=https://gw.example.com
OWNER=spjo_example-of-an-owner
OPERATOR=example-of-the-operator
MOUNT='var-lib-safepit\x2dnode.mount'

N=0
new_machine() { # [kvm]
  N=$((N + 1))
  P="$WORK/machine.$N"
  export SAFEPIT_INSTALL_ROOT="$P"
  mkdir -p "$P/run/systemd/system" "$P/sys/fs/cgroup" "$P/proc" "$P/dev"
  echo "cpuset cpu io memory pids" > "$P/sys/fs/cgroup/cgroup.controllers"
  echo "nodev	tmpfs" > "$P/proc/filesystems"
  if [ "${1:-}" = kvm ]; then
    : > "$P/dev/kvm"
    : > "$P/dev/loop-control"
    echo "	xfs" >> "$P/proc/filesystems"
  fi
  DATA="$P/var/lib/safepit-node"
  ENVF="$P/etc/safepit/node.env"
  UNITS="$P/etc/systemd/system"
  ACTIVE="$P/fake-systemd/safepit-node.service"
}

# run <token> <args...>, as a user that has sudo
run() {
  token=$1
  shift
  : > "$FAKE_LOG"
  RC=0
  SAFEPIT_JOIN_TOKEN=$token "$TEST_SH" "$WORK/node-install.sh" "$@" > "$RUN_OUT" 2>&1 < /dev/null || RC=$?
  if [ -n "$token" ]; then
    has_not "$RUN_OUT" "$token"
    has_not "$FAKE_LOG" "$token" # the arguments of every program are there
  fi
}
passes() { [ "$RC" -eq 0 ] || fail "$1: exit $RC"; }
# refuses <what the message says>; nothing was changed.
refuses() {
  [ "$RC" -ne 0 ] || fail "expected a refusal: $1"
  has "$RUN_OUT" "$1"
  is_gone "$ENVF"
  is_gone "$DATA"
  is_gone "$P/usr/local/bin/sp"
}

# --- refusals -----------------------------------------------------------

new_machine kvm
run "$OWNER"; refuses "which gateway?"
run "" "$GW" --from "$BUNDLE"; refuses "a join token is needed"
run "" "$GW" --token="$OWNER"; refuses "unknown argument: --token"
has_not "$RUN_OUT" "$OWNER"
run "" "$OWNER"; refuses "never here"
has_not "$RUN_OUT" "$OWNER"
run "$OWNER" "$GW" --node-args "--token=x"; refuses "never in --node-args"
run "$OWNER" "$GW" --node-args "--entry-check=off"; refuses "choose the entry test with --check"
run "$OWNER" "$GW" --node-args "--port-speed=1 --no-jailer"; refuses "without the jailer"
run "$OWNER" "$GW" --node-args "--x=\$(id)"; refuses "without quotes"
run "$OWNER" "$GW" --runtime local; refuses "refused on every node"
run "$OWNER" "$GW" --check off; refuses "must be full or short"
run "$OWNER" http://gw.example.com; refuses "must start with https://"
run "$OWNER" http://localhost.example.com; refuses "must start with https://"
run "$OWNER" "https://user@gw.example.com"; refuses "must be plain"
run "$OWNER" "$GW" --from http://example.com/release; refuses "start with https://"
run "$OWNER" "$GW"; refuses "not from a release"
run "two words" "$GW" --from "$BUNDLE"; refuses "characters that no token has"
export FAKE_OS=Darwin; run "$OWNER" "$GW"; refuses "a node is a Linux server"; unset FAKE_OS
export FAKE_ARCH=riscv64; run "$OWNER" "$GW"; refuses "unsupported architecture"; unset FAKE_ARCH
export FAKE_RELEASE=5.4.0-1; run "$OWNER" "$GW"; refuses "too old"; unset FAKE_RELEASE
echo "cpu" > "$P/sys/fs/cgroup/cgroup.controllers"
run "$OWNER" "$GW" --from "$BUNDLE"; refuses "controller 'memory' is not available"
new_machine kvm
mkdir -p "$UNITS"
: > "$UNITS/safepit-server.service"
run "$OWNER" "$GW" --from "$BUNDLE"; refuses "already has a Safepit server"
ok "what can't be a node, or would show the token, is refused"

new_machine
run "$OPERATOR" "$GW" --from "$BUNDLE"; refuses "needs Firecracker, and this machine has no usable /dev/kvm"
has "$RUN_OUT" "Nothing was changed"
run "$OWNER" "$GW" --from "$BUNDLE" --check full; refuses "needs Firecracker"
run "$OWNER" "$GW" --from "$BUNDLE" --runtime firecracker; refuses "Firecracker needs /dev/kvm"
new_machine kvm
run "$OPERATOR" "$GW" --from "$BUNDLE" --runtime gvisor; refuses "gVisor was asked for"
ok "gVisor is refused on a node for everybody"

# --- a node for everybody, on Firecracker ---------------------------------

new_machine kvm
export AWS_ACCESS_KEY_ID=example-id AWS_SECRET_ACCESS_KEY=example-key
run "$OPERATOR" "$GW/" --from "$BUNDLE" --id fra-1 --snapshots 's3://b/p?endpoint=https://s3.example.com' \
  --node-args "--port-speed=1000 --cpu-template=T2" --check-args "--cpu-group=T2"
unset AWS_ACCESS_KEY_ID AWS_SECRET_ACCESS_KEY
passes "the first install"
has_not "$RUN_OUT" example-key
has_not "$FAKE_LOG" example-key
has_not "$FAKE_LOG" "sp has in its environment"
for line in "SAFEPIT_GATEWAY_URL=$GW" SAFEPIT_DATA_DIR=/var/lib/safepit-node SAFEPIT_RUNTIME=firecracker \
  SAFEPIT_NODE_ID=fra-1 'SAFEPIT_SNAPSHOTS=s3://b/p?endpoint=https://s3.example.com' \
  "SAFEPIT_EXTRA_ARGS=--entry-check=full --port-speed=1000 --cpu-template=T2" "SAFEPIT_JOIN_TOKEN=$OPERATOR" \
  AWS_ACCESS_KEY_ID=example-id AWS_SECRET_ACCESS_KEY=example-key; do
  grep -qxF -- "$line" "$ENVF" || fail "node.env has no line '${line%%=*}=' as it should be"
done
eq "$(mode_of "$ENVF")" 600 "mode of node.env"
eq "$(mode_of "$DATA")" 700 "mode of the data directory"
is_file "$DATA/vmlinux"
is_gone "$DATA/.node-install"
is_link "$P/usr/local/bin/firecracker" "$P/usr/local/lib/safepit/firecracker-$FC/firecracker"
is_link "$P/usr/local/bin/jailer" "$P/usr/local/lib/safepit/firecracker-$FC/jailer"
is_file "$UNITS/safepit-node.service"
is_file "$ACTIVE"
has "$FAKE_LOG" "sp template pull base --data-dir $DATA --runtime firecracker --from $BUNDLE/base-rootfs-amd64.tar.gz --sha256 $(sum 256 "$BUNDLE/base-rootfs-amd64.tar.gz")"
has "$FAKE_LOG" "sp node check --env-file $ENVF --cpu-group=T2"
before "sp template pull" "systemctl enable --now safepit-node.service"
before "systemctl enable --now safepit-node.service" "sp node check"
has "$RUN_OUT" "This machine is a node of $GW"
ok "one command: disk, runtime, kernel, template, service, then the test"

# 40 GiB free, of which a quarter stays.
has "$FAKE_LOG" "fallocate -l 30G $P/var/lib/safepit-node.xfs"
has "$FAKE_LOG" "mkfs.xfs -q -L safepit-node -m reflink=1"
is_file "$UNITS/$MOUNT"
has "$UNITS/$MOUNT" "Where=/var/lib/safepit-node"
# shellcheck disable=SC2016 # systemd expands it
has "$UNITS/safepit-node.service.d/data-volume.conf" 'losetup --direct-io=on "$$(findmnt'
has "$UNITS/safepit-node.service.d/data-volume.conf" "RequiresMountsFor=/var/lib/safepit-node"
before "systemctl enable --now $MOUNT" "sp template pull"
ok "a disk without reflink gets an XFS volume, before anything is written"

/bin/cp "$ENVF" "$WORK/env.before"
run "" "$GW" --from "$BUNDLE"
passes "the second run"
has "$RUN_OUT" "a node of $GW already"
has "$FAKE_LOG" "sp node check"
has_not "$FAKE_LOG" "curl"
has_not "$FAKE_LOG" "template pull"
cmp -s "$WORK/env.before" "$ENVF" || fail "the second run changed node.env"
run "" https://other.example.com --from "$BUNDLE"
[ "$RC" -ne 0 ] || fail "it moved to another gateway"
has "$RUN_OUT" "is a node of $GW already"
run "" "$GW" --check short
[ "$RC" -ne 0 ] || fail "a run changed the level of the test"
has "$RUN_OUT" "installed with --check full"
ok "a second run only tests again, and needs no token"

export FAKE_CHECK_RC=1
run "" "$GW"
unset FAKE_CHECK_RC
eq "$RC" 1 "exit code when the test fails"
has "$RUN_OUT" "FAIL  disk: slow"
has "$RUN_OUT" "only while the last entry test here passed"
has_not "$RUN_OUT" "This machine is a node of"
is_file "$ACTIVE"
ok "a node that fails the test says so, exits with 1 and stays closed"

run "" --uninstall
passes "uninstall"
is_gone "$ACTIVE"
is_gone "$UNITS/safepit-node.service"
is_gone "$UNITS/safepit-node.service.d"
is_gone "$UNITS/$MOUNT"
is_gone "$P/usr/local/bin/sp"
is_file "$P/var/lib/safepit-node.xfs"
is_file "$ENVF"
ok "uninstall keeps the volume and the configuration"

# --- the node of an owner -------------------------------------------------

new_machine
printf '%s\n' "$OWNER" > "$WORK/token"
run "" --join-token-file "$WORK/token" "$GW" --from "$BUNDLE"
passes "the node of an owner"
has_not "$RUN_OUT" "$OWNER"
has_not "$FAKE_LOG" "$OWNER"
has "$RUN_OUT" "warning: this node uses gVisor and not Firecracker"
grep -qxF -- "SAFEPIT_EXTRA_ARGS=--entry-check=short" "$ENVF" || fail "not the short test"
grep -qxF -- "SAFEPIT_RUNTIME=gvisor" "$ENVF" || fail "not gVisor"
grep -qxF -- "SAFEPIT_JOIN_TOKEN=$OWNER" "$ENVF" || fail "the token of the file is not in node.env"
is_link "$P/usr/local/bin/runsc" "$P/usr/local/lib/safepit/gvisor-$GV/runsc"
is_file "$P/usr/local/lib/safepit/gvisor-$GV/gvisor-bin/part"
is_gone "$DATA/vmlinux"
has_not "$FAKE_LOG" fallocate
ok "without KVM an owner's node gets gVisor, a warning and the short test"

new_machine kvm
export FAKE_JOIN_REFUSED=1
run "$OWNER" "$GW" --from "$BUNDLE"
unset FAKE_JOIN_REFUSED
eq "$RC" 1 "exit code when the gateway says no"
has "$RUN_OUT" "the node did not join"
has "$FAKE_LOG" "systemctl disable --now safepit-node.service"
has_not "$FAKE_LOG" "sp node check"
is_gone "$ACTIVE"
run "${OWNER}2" "$GW" --from "$BUNDLE"
passes "a new token after a refused one"
grep -qxF -- "SAFEPIT_JOIN_TOKEN=${OWNER}2" "$ENVF" || fail "the new token was not written"
eq "$(grep -c '^SAFEPIT_JOIN_TOKEN=' "$ENVF")" 1 "tokens in node.env"
ok "a refused token leaves no service behind, and a new one works"

# --- the disk --------------------------------------------------------------

new_machine kvm
export FAKE_REFLINK=1
run "$OWNER" "$GW" --from "$BUNDLE"
unset FAKE_REFLINK
passes "a disk with reflink"
has_not "$FAKE_LOG" fallocate
is_gone "$UNITS/$MOUNT"
new_machine kvm
export FAKE_FREE_KB=12582912
run "$OWNER" "$GW" --from "$BUNDLE"
passes "a small disk"
has "$RUN_OUT" "too little for a volume"
new_machine kvm
export FAKE_FREE_KB=3145728
run "$OWNER" "$GW" --from "$BUNDLE"
unset FAKE_FREE_KB
[ "$RC" -ne 0 ] || fail "3 GiB were enough"
has "$RUN_OUT" "this needs 5 GiB"
new_machine kvm
export FAKE_MOUNT_RC=1
run "$OWNER" "$GW" --from "$BUNDLE"
unset FAKE_MOUNT_RC
passes "a volume that doesn't mount"
has "$RUN_OUT" "the volume did not mount"
is_gone "$P/var/lib/safepit-node.xfs"
is_gone "$UNITS/$MOUNT"
is_gone "$UNITS/safepit-node.service.d"
ok "no volume where the disk clones files, is small, or it does not mount"

# --- downloads ---------------------------------------------------------------

new_machine kvm
for f in "$BUNDLE"/*; do web "https://example.com/r/${f##*/}" "$f"; done
run "$OWNER" "$GW" --from https://example.com/r
passes "a release from a URL"
has "$FAKE_LOG" "curl https://example.com/r/SHA256SUMS"
new_machine kvm
echo other > "$WORK/other"
web "https://example.com/r/safepit-linux-amd64" "$WORK/other"
run "$OWNER" "$GW" --from https://example.com/r
[ "$RC" -ne 0 ] || fail "a changed binary was taken"
has "$RUN_OUT" "checksum mismatch for safepit-linux-amd64"
is_gone "$P/usr/local/bin/sp"
is_gone "$DATA/.node-install"
new_machine kvm
web "$(pin KERNEL_URL)/x86_64/vmlinux-$KV" "$WORK/other"
run "$OWNER" "$GW" --from "$BUNDLE"
[ "$RC" -ne 0 ] || fail "a changed kernel was taken"
has "$RUN_OUT" "checksum mismatch for the guest kernel"
is_gone "$ENVF"
ok "what does not match its checksum is not installed"

# --- how it is started -------------------------------------------------------

new_machine kvm
: > "$FAKE_LOG"
RC=0
SAFEPIT_JOIN_TOKEN=$OWNER "$TEST_SH" -s -- "$GW" --from "$BUNDLE" < "$WORK/node-install.sh" > "$RUN_OUT" 2>&1 || RC=$?
refuses "sudo needs the script as a file"
size=$(wc -c < "$WORK/node-install.sh")
for part in 2 3; do
  head -c $((size - size / part)) "$WORK/node-install.sh" > "$WORK/cut.sh"
  RC=0
  SAFEPIT_JOIN_TOKEN=$OWNER "$TEST_SH" "$WORK/cut.sh" "$GW" --from "$BUNDLE" > "$RUN_OUT" 2>&1 || RC=$?
  [ "$RC" -ne 0 ] || fail "a truncated script ended well"
  is_gone "$DATA"
done
ok "piped without root it says how, and a truncated download does nothing"

echo "test-node-install: OK"
