#!/bin/sh
# The navi template on a server that selfhost.sh installed on this machine: puts
# the image in its place, makes a sandbox, and checks what Navi needs in it: its
# runner started by dev-navi, a screen, Chrome on it as the runner opens it, the
# tools of the login screen, and Docker. The runner is a stand-in: pairing needs
# an account. It writes to ~/.ssh and to the configuration of sp, so it is for a
# machine made for the test (CI).
#
# Usage: sh scripts/test-server-navi.sh <navi-rootfs-<arch>.ext4>

set -eu

[ -n "${CI:-}" ] || { echo "it changes ~/.ssh of this machine: set CI=1 if that is fine" >&2; exit 2; }
IMAGE=$1
HERE=$(cd "$(dirname "$0")" && pwd)

fail() { echo "FAIL: $*" >&2; exit 1; }

sudo install -D -m 0644 "$IMAGE" /var/lib/safepit/templates/navi/rootfs.ext4
sudo systemctl restart safepit-server
for _ in $(seq 100); do curl -fsS http://127.0.0.1:8080/healthz >/dev/null 2>&1 && break; sleep 0.3; done
sudo cat /etc/safepit/api-key | sp login --url http://127.0.0.1:8080
sp ssh-config --install

# /healthz answers a moment before the node of the server is there.
err=$(mktemp)
n=0
until id=$(sp create --template navi --allow '*' --timeout 20m 2>"$err"); do
  n=$((n + 1))
  grep -q 'no ready node' "$err" && [ "$n" -lt 40 ] || { cat "$err" >&2; fail "sp create"; }
  sleep 0.5
done
cat "$err" >&2
rm -f "$err"
trap 'sp rm "$id" >/dev/null 2>&1 || true' EXIT
on() { ssh -o BatchMode=yes -o ConnectTimeout=10 -o StrictHostKeyChecking=accept-new "$id.safepit" "$@"; }

[ "$(on id -un)" = dev ] || fail "the SSH session is not dev's"
# Temporary files take disk, not memory: /tmp is no mount of its own.
[ "$(on 'findmnt -n -o FSTYPE /tmp; stat -f -c %T /tmp; stat -c %a /tmp' | tr '\n' ' ')" = "ext2/ext3 1777 " ] || fail "/tmp is not on the disk"
got=$(on navi-runner --version) || fail "the runner does not run: $got"
echo "navi-runner: $got"

on 'cat > /tmp/runner && install -m 0755 /tmp/runner ~/.local/bin/navi-runner' <<'EOF'
#!/bin/sh
[ "${1:-}" = serve ] || exit 0
echo "$DISPLAY" > /tmp/runner.display
trap 'exit 0' TERM
while true; do sleep 0.2; done
EOF
on "SAFEPIT_SANDBOX_ID=$id NAVI_PAIR_CODE=none dev-navi start" || fail "dev-navi start"
on 'for i in $(seq 50); do [ -s /tmp/runner.display ] && [ -S /tmp/.X11-unix/X1 ] && exit 0; sleep 0.2; done; cat ~/.navi/screen.log; exit 1' ||
  fail "the runner has no screen"
sp cp "$HERE/navi-probe/browser.py" "$id:/tmp/browser.py"
on 'DISPLAY=$(cat /tmp/runner.display) python3 /tmp/browser.py https://github.com/ GitHub' || fail "Chrome on the runner's screen"

# As the runner starts the screen on which you log in to a site from Navi.
on 'xauth -V && ffmpeg -version | head -n 1
  setsid -f Xvnc :90 -nolisten tcp -geometry 1280x900 -depth 24 -rfbport -1 -rfbunixpath /tmp/login.sock -SecurityTypes None > /tmp/xvnc.log 2>&1 < /dev/null
  for i in $(seq 50); do [ -S /tmp/login.sock ] && exit 0; sleep 0.2; done; cat /tmp/xvnc.log; exit 1' || fail "the login screen"

on 'dev-docker start && docker version --format "Docker {{.Server.Version}}"' || fail "Docker does not start"

on dev-navi stop
if on 'pgrep -x Xvfb'; then fail "the screen is still up after dev-navi stop"; fi
echo "navi: OK"
