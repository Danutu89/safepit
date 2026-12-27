#!/bin/sh
# TEMPORARY: facts about a jailed VMM on a real server, for the design of node
# restarts. Usage: sh scripts/test-reattach-probe.sh <sandbox id>
set -u
id=$1
sp() { "$HOME/.safepit/bin/sp" "$@"; }
echo "== processes"
pgrep -a firecracker || true
pid=$(pgrep -f -- "--id $id" | while read -r p; do [ "$(cat /proc/$p/comm)" = firecracker ] && echo "$p"; done | head -n 1)
echo "vmm pid=$pid"
sudo sh -c "
echo '== exe'; readlink /proc/$pid/exe; stat -L -c '%d %i %U' /proc/$pid/exe
echo '== cgroup'; cat /proc/$pid/cgroup
echo '== status'; grep -E '^(Uid|Gid|PPid|NSpid|State)' /proc/$pid/status
echo '== stat'; cut -d' ' -f1-5,22 /proc/$pid/stat
echo '== fds'; ls -l /proc/$pid/fd | head -n 20
echo '== fd1'; stat -L -c '%F %i' /proc/$pid/fd/1 /proc/$pid/fd/2 /proc/$pid/fd/0
echo '== mountns'; readlink /proc/$pid/ns/mnt /proc/1/ns/mnt
echo '== sigs'; grep -E '^Sig(Ign|Cgt)' /proc/$pid/status
echo '== cmdline'; tr '\0' ' ' < /proc/$pid/cmdline; echo
echo '== unit'; systemctl show -p MainPID -p KillMode safepit-server
echo '== jail'; ls -la /var/lib/safepit/vms/firecracker/$id/root 2>&1 | head -n 20
"
# The guest writes to its console every 0.2 s.
sp exec "$id" -- sh -c 'nohup sh -c "i=0; while :; do i=\$((i+1)); echo console-\$i > /dev/ttyS0; sleep 0.2; done" > /dev/null 2>&1 &' || echo "exec failed"
sleep 1
echo "== reopen the console pipe as root"
sudo timeout 2 cat /proc/$pid/fd/1 | head -c 200; echo
echo "== kill -9 the server, keep it stopped"
sudo systemctl kill --signal=SIGKILL --kill-whom=main safepit-server
sudo systemctl stop safepit-server
sleep 6
if sudo test -e /proc/$pid; then
  echo "VMM ALIVE after 6 s with no reader: $(sudo grep State /proc/$pid/status)"
  sudo grep -E '^Sig(Pnd|Ign|Cgt)' /proc/$pid/status
  echo "== reopen after the node died"
  sudo timeout 2 cat /proc/$pid/fd/1 | head -c 200; echo
else
  echo "VMM DEAD after the node died"
fi
sudo systemctl start safepit-server
sleep 5
sudo test -e /proc/$pid && echo "VMM alive after the new node" || echo "VMM gone after the new node"
sudo journalctl -u safepit-server -n 30 --no-pager | tail -n 30
