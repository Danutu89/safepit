#!/bin/sh
# The short way of the README, on a machine that is both the server, installed by
# selfhost.sh with the coding agents, and the user's computer: install-cli.sh
# links it over SSH, `sp code` makes a sandbox, and SSH opens it as an editor does,
# with the agents and the server that T3 Code downloads there. It writes to ~/.ssh
# and to the configuration of sp, so it is for a machine made for the test (CI).
#
# Usage: sh scripts/test-server-ssh.sh <the directory made by "make selfhost">

set -eu

[ -n "${CI:-}" ] || { echo "it changes ~/.ssh of this machine: set CI=1 if that is fine" >&2; exit 2; }
DIR=$(cd "$1" && pwd)

fail() { echo "FAIL: $*" >&2; exit 1; }

# The disk of the runner is ext4, without reflink: selfhost.sh put the data on an
# XFS volume with it, mounted before the server and with direct I/O.
data=/var/lib/safepit
[ "$(findmnt -n -o FSTYPE --mountpoint "$data")" = xfs ] || fail "$data is not the XFS volume"
dev=$(findmnt -n -o SOURCE --mountpoint "$data")
[ "$(cat "/sys/block/${dev#/dev/}/loop/backing_file")" = "$data.xfs" ] || fail "$data is not on $data.xfs"
[ "$(cat "/sys/block/${dev#/dev/}/loop/dio")" = 1 ] || fail "the loop device of $data has no direct I/O"
sudo xfs_info "$data" | grep -q 'reflink=1' || fail "the volume has no reflink"
systemctl show -p RequiresMountsFor --value safepit-server | grep -qw "$data" || fail "the server does not require the volume"
df -h / "$data"
# What each create does with the template's disk, on the volume and on the disk
# of the runner.
tpl="$data/templates/coding-agent/rootfs.ext4"
ms() { s=$(date +%s%N); "$@"; echo "$(( ($(date +%s%N) - s) / 1000000 )) ms"; }
echo "copy of $(sudo du -h "$tpl" | cut -f1) of $tpl:"
printf 'clone on the volume: '; ms sudo cp --reflink=always "$tpl" "$data/clone.ext4"
printf 'full copy on the disk of the runner: '; ms sudo cp --reflink=never "$tpl" /var/tmp/copy.ext4
sudo rm -f "$data/clone.ext4" /var/tmp/copy.ext4
# Grown as docs/INSTALL.md says, while the server runs.
before=$(df -k --output=size "$data" | tail -n 1)
sudo fallocate -l $(($(stat -c %s "$data.xfs") + 1073741824)) "$data.xfs"
sudo losetup -c "$dev"
sudo xfs_growfs "$data" > /dev/null
[ "$(df -k --output=size "$data" | tail -n 1)" -gt "$before" ] || fail "the volume did not grow"

# The user reaches the server with ssh already.
sudo systemctl start ssh
mkdir -p -m 0700 ~/.ssh
[ -f ~/.ssh/id_ed25519 ] || ssh-keygen -q -t ed25519 -N '' -f ~/.ssh/id_ed25519
cat ~/.ssh/id_ed25519.pub >> ~/.ssh/authorized_keys
chmod 0600 ~/.ssh/authorized_keys
ssh-keyscan -t ed25519 localhost >> ~/.ssh/known_hosts 2>/dev/null
me="$(id -un)@localhost"
ssh -o BatchMode=yes "$me" true || fail "ssh $me does not work on this machine"

SAFEPIT_DOWNLOAD_URL="file://$DIR" sh -s -- --server "$me" < scripts/install-cli.sh > /tmp/connect.log 2>&1 ||
  { cat /tmp/connect.log; fail "install-cli.sh --server"; }
cat /tmp/connect.log
key=$(sudo cat /etc/safepit/api-key)
! grep -qF "$key" /tmp/connect.log || fail "the API key was printed"
unset key
sp() { "$HOME/.safepit/bin/sp" "$@"; }

started=$(date +%s)
id=$(sp code --timeout 20m)
trap 'sp rm "$id" >/dev/null 2>&1 || true' EXIT
echo "sandbox $id, after $(($(date +%s) - started)) s"

# As T3 Code connects.
on() { ssh -o BatchMode=yes -o ConnectTimeout=10 "$id.safepit" "$@"; }

[ "$(on id -un)" = dev ] || fail "the SSH session is not dev's"
[ "$(on uname -m)" = "$(uname -m)" ] || fail "another architecture"
for a in claude codex gemini opencode agy; do
  got=$(on "sh -lc '$a --version'" 2>&1 | tail -n 1) || fail "$a does not run: $got"
  echo "$a: $got"
done
on 'echo ok > /workspace/f && cat /workspace/f' | grep -qx ok || fail "/workspace is not dev's"

# T3 Code runs its server in the sandbox, from an archive of its releases.
t3='set -e
cd /workspace
repo=https://github.com/pingdotgg/t3code/releases
tag=$(curl -fsSL -o /dev/null -w "%{url_effective}" "$repo/latest")
tag=${tag##*/}
case "$(uname -m)" in x86_64) arch=x64 ;; *) arch=arm64 ;; esac
file="t3-${tag#v}-linux-$arch.tar.gz"
curl -fsSL -O "$repo/download/$tag/$file" -O "$repo/download/$tag/SHA256SUMS"
grep " \*\{0,1\}$file\$" SHA256SUMS | sha256sum -c - >&2
mkdir t3 && tar -xzf "$file" -C t3 --strip-components=1
t3/t3 --version'
got=$(on "$t3") || fail "the server of T3 Code does not run in the sandbox"
echo "T3 Code: $got"

# The hosts where the agents log in answer, with whatever status.
for h in claude.ai platform.claude.com api.anthropic.com auth.openai.com chatgpt.com; do
  on "curl -sS -m 20 -o /dev/null https://$h/" || fail "the sandbox does not reach $h"
done
if on 'curl -fsS -m 10 https://example.com' >/dev/null 2>&1; then
  fail "the sandbox reaches a host that is not on its list"
fi

# Programs that don't use the proxy variables, or were started without them.
bare='env -i PATH=/usr/local/bin:/usr/bin:/bin HOME=/home/dev'
on "$bare curl -sS -m 20 -o /dev/null https://claude.ai/" || fail "no way out without the proxy variables"
on "$bare node -e 'fetch(\"https://claude.ai/\").then(r => r.body.cancel())'" || fail "Node's fetch has no way out"
if on "$bare curl -fsS -m 10 https://example.com" >/dev/null 2>&1; then
  fail "without the proxy variables the sandbox reaches a host that is not on its list"
fi

# A restart of the server, clean or kill -9, keeps the sandboxes.
sh scripts/test-server-restart.sh "$id"

# Temporary files take disk, not memory. A sandbox that runs out of memory loses
# the program that filled it, and answers. The last megabytes go slowly while other
# programs run, as then the kernel only reads their code again and again and ends
# none by itself: the guest-agent has to (WatchMemory).
[ "$(on 'stat -f -c %T /tmp; stat -c %a /tmp' | tr '\n' ' ')" = "ext2/ext3 1777 " ] || fail "/tmp is not on the disk"
sp exec "$id" -- grep -q some /proc/pressure/memory || fail "the guest kernel does not tell its memory pressure"
hog='
  const fs = require("fs"), kept = [];
  const free = () => +/MemAvailable: +(\d+)/.exec(fs.readFileSync("/proc/meminfo", "utf8"))[1] >> 10;
  const more = () => {
    const slow = free() < 150;
    kept.push(Buffer.alloc((slow ? 1 : 16) << 20, 1));
    setTimeout(more, slow ? 500 : 0);
  };
  more();'
ended=$(timeout 420 "$HOME/.safepit/bin/sp" exec --timeout 6m "$id" -- sh -c '
  for a in claude opencode gemini; do
    (while [ ! -e /tmp/enough ]; do $a --version; done) >/dev/null 2>&1 &
  done
  sleep 5
  node -e "$1" 2>/dev/null
  echo "ended $?"
  touch /tmp/enough' sh "$hog") || true
sp exec "$id" -- sh -c 'cat /proc/pressure/memory; dmesg | grep -iE "sysrq|out of memory" | tail -n 5' || fail "a sandbox that ran out of memory does not answer"
[ "$ended" = "ended 137" ] || fail "the program that filled the memory was not killed: $ended"

# A rebuild keeps the id, the files with their owner, and SSH; it drops the rest.
on 'mkdir -p ~/kept && echo mine > ~/kept/f && chmod 0600 ~/kept/f && ln -s f ~/kept/link
  nohup sleep 1000 < /dev/null > /dev/null 2>&1 &'
sp exec "$id" -- sh -c 'echo x > /usr/local/bin/dropped; mkdir -p /opt/also && echo x > /opt/also/f; echo root > /root/f'
sp rebuild -y --keep /opt/also "$id" || fail "sp rebuild"
[ "$(on 'cat ~/kept/link; stat -c "%U %a" ~/kept/f; cat /workspace/f /opt/also/f' | tr '\n' ' ')" = "mine dev 600 ok x " ] ||
  fail "a rebuild did not keep the files"
[ "$(sp exec "$id" -- cat /root/f)" = root ] || fail "a rebuild did not keep /root"
if on 'test -e /usr/local/bin/dropped || pgrep -x sleep'; then fail "a rebuild kept the old system"; fi
[ "$(on hostname)" = "$id" ] || fail "a rebuild changed the name of the sandbox"
on "curl -sS -m 20 -o /dev/null https://claude.ai/" || fail "no way out after a rebuild"
sp rebuild -y "$id" || fail "a second sp rebuild"
on 'cat ~/kept/f' | grep -qx mine || fail "a second rebuild did not keep the files"
[ "$(sp ls -q | grep -cx "$id")" = 1 ] || fail "the sandbox is not listed once"
echo "the short way: OK"

sp rm "$id" >/dev/null
trap - EXIT

# Stopped, the server leaves the VMs for its next start; sp node stop-sandboxes,
# which an uninstall runs, stops them.
left=$(sp create --template base --timeout 20m) || fail "sp create"
data=$(sudo sed -n 's/^SAFEPIT_DATA_DIR=//p' /etc/safepit/server.env | tail -n 1)
sudo systemctl stop safepit-server
pgrep -x firecracker > /dev/null || fail "the stopped server left no VM for its next start"
sudo /usr/local/bin/sp node stop-sandboxes --data-dir "${data:-/var/lib/safepit}" || fail "sp node stop-sandboxes"
if pgrep -x firecracker; then fail "VMs still run after sp node stop-sandboxes"; fi
sudo systemctl start safepit-server
# Lost now: its record goes once the gateway saw that.
for _ in $(seq 1 30); do sp rm "$left" >/dev/null 2>&1 && break; sleep 1; done
echo "stopping the sandboxes: OK"

sh "$(dirname "$0")/test-server-perf.sh"
