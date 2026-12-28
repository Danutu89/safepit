#!/bin/bash
# Runs in the node container: `sp server` on gVisor, in a user namespace. The
# container is not privileged (see scripts/agent-probe/probe.sh).
set -uo pipefail
CG=/sys/fs/cgroup
if [ -z "${IN_NS:-}" ]; then
  mkdir $CG/node && echo $$ > $CG/node/cgroup.procs && echo '+cpu +memory +pids' > $CG/cgroup.subtree_control || exit 1
  IN_NS=1 exec unshare --user --map-users 0,0,65536 --map-groups 0,0,65536 --mount --pid --fork --mount-proc bash "$0"
fi
mkdir -p /tmp/bin
printf '#!/bin/sh\nexec /usr/local/bin/runsc --device-cgroup=best-effort "$@"\n' > /tmp/bin/runsc
chmod +x /tmp/bin/runsc
export PATH=/tmp/bin:$PATH
exec sp server --runtime=gvisor --listen=0.0.0.0:8080 --public-url="$PUBLIC_URL" --tls=off \
  --data-dir=/var/lib/safepit --idle-timeout=0
