#!/bin/bash
# The init of the machine that probe.sh boots: k3s, the manifests, and one line
# per check.
# shellcheck disable=SC2016 # the sandbox expands them
set -uo pipefail
export PATH=/probe:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin HOME=/root
trap 'sync; echo o > /proc/sysrq-trigger; sleep 60' EXIT
mount -t proc proc /proc; mount -t sysfs sysfs /sys
mountpoint -q /dev || mount -t devtmpfs devtmpfs /dev
mkdir -p /dev/pts /dev/shm; mount -t devpts devpts /dev/pts; mount -t tmpfs tmpfs /dev/shm
mount -t tmpfs tmpfs /run; mount -t cgroup2 cgroup2 /sys/fs/cgroup; mount --make-rshared /
# shellcheck source=/dev/null
. /probe/settings
modprobe virtio_net; ip link set lo up
nic="$(basename "$(ls -d /sys/class/net/e*)")"
ip link set "$nic" up; ip addr add 10.0.2.15/24 dev "$nic"; ip route add default via 10.0.2.2
echo nameserver 10.0.2.3 > /etc/resolv.conf
hostname kvm1; printf '127.0.0.1 localhost kvm1\n' > /etc/hosts
modprobe -a br_netfilter overlay vhost_vsock tun 2>/dev/null
sysctl -qw net.ipv4.ip_forward=1
[ -c /dev/kvm ] || { echo "no /dev/kvm"; exit 1; }
# A cgroup with children has no processes of its own.
mkdir /sys/fs/cgroup/init; echo $$ > /sys/fs/cgroup/init/cgroup.procs

failed=0
is() {
  if grep -qE -- "$2" <<< "$3"; then echo "ok    $1 (${SECONDS} s)"
  else echo "FAIL  $1 (${SECONDS} s): want $2"; tail -n 12 <<< "$3" | cut -c1-400; failed=1; fi
}
k() { k3s kubectl -n safepit "$@"; }
report() {
  k get pods -o wide; k describe pods | grep -A12 '^Events' | tail -40 | cut -c1-250
  k logs ds/safepit-node --tail=25 2>&1 | cut -c1-350; k logs deploy/safepit-gateway --tail=15 2>&1 | cut -c1-300
  echo "PROBE FAILED"; exit 1
}

mkdir -p /var/lib/rancher/k3s/agent/images
mv /probe/k3s-airgap-images-arm64.tar.zst /probe/images.tar /var/lib/rancher/k3s/agent/images/
# Started again when it ends, as its systemd unit does: emulated, the node
# registers so late that kube-proxy gives up on it once and ends k3s.
while :; do
  k3s server --node-name=kvm1 --node-ip=10.0.2.15 --disable=metrics-server --write-kubeconfig-mode=600 >> /tmp/k3s.log 2>&1
  echo "      k3s ended with $? after $SECONDS s"; sleep 5
done &
if [ "$CASES" = debug ]; then # what the machine does, while it seems to do nothing
  dmesg -n 7
  while sleep 15; do
    echo "      up $SECONDS s, load $(cut -d' ' -f1-3 /proc/loadavg), $(awk '/MemAvailable/ {print int($2/1024)}' /proc/meminfo) MiB free: $(tail -n 1 /tmp/k3s.log | cut -c1-200)"
  done &
fi
for _ in $(seq 300); do
  [[ "$(k3s kubectl get node kvm1 2>/dev/null)" != *' Ready'* ]] || break
  sleep 2
done
is "k3s is ready" ' Ready' "$(k3s kubectl get node 2>&1)"
[ $failed = 0 ] || { grep -vE '^[IWE][0-9]{4} ' /tmp/k3s.log | tail -25 | cut -c1-400; exit 1; }

# What the header of gateway.yaml asks for, and a Postgres.
k3s kubectl create namespace safepit > /dev/null
mkdir -m 700 /tmp/secrets; r() { openssl rand -hex 24; }
pg="$(r)"
printf 'postgres://postgres:%s@postgres:5432/postgres?sslmode=disable' "$pg" > /tmp/secrets/database-url
for f in join-token cluster-secret preview-secret; do printf %s "$(r)" > "/tmp/secrets/$f"; done
printf probe > /tmp/secrets/s3-access-key-id; printf %s "$TESTS" > /tmp/secrets/s3-secret-access-key
k create secret generic safepit --from-file=/tmp/secrets/ > /dev/null
k create secret generic pg --from-literal=password="$pg" > /dev/null
openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -days 2 -subj /CN=probe -keyout /tmp/tls.key -out /tmp/tls.crt \
  -addext 'subjectAltName=DNS:api.safepit.example.com,DNS:*.safepit.example.com' 2>/dev/null
k create secret tls safepit-wildcard-tls --cert=/tmp/tls.crt --key=/tmp/tls.key > /dev/null
k apply -f - > /dev/null <<'EOF'
apiVersion: v1
kind: Pod
metadata: { name: postgres, namespace: safepit, labels: { app: postgres } }
spec:
  containers:
    - name: postgres
      image: postgres:probe
      env: [{ name: POSTGRES_PASSWORD, valueFrom: { secretKeyRef: { name: pg, key: password } } }]
---
apiVersion: v1
kind: Service
metadata: { name: postgres, namespace: safepit }
spec: { selector: { app: postgres }, ports: [{ port: 5432 }] }
EOF
k wait --for=condition=Ready pod/postgres --timeout=300s > /dev/null || report
s3() { curl -sS --aws-sigv4 aws:amz:us-east-1:s3 -K <(printf 'user = "probe:%s"\n' "$TESTS") "$@"; }
s3 -X PUT http://10.0.2.2:9000/safepit-snapshots

# Names that every user has to change, the images and the S3 server, and sleep
# after 5 s instead of half an hour.
sed 's|image: ghcr.io/danutu89/safepit:.*|image: safepit:probe|' /probe/gateway.yaml > /tmp/gateway.yaml
sed 's|image: .*/safepit-node:.*|image: safepit-node:probe|; s|- --listen=:7070|&\n            - --hibernate-after=5s|; s|https://s3.example.com|http://10.0.2.2:9000|' /probe/node.yaml > /tmp/node.yaml
is "the gateway manifest applies" 'ingress.* created' "$(k3s kubectl apply -f /tmp/gateway.yaml 2>&1)"
k3s kubectl label node kvm1 safepit=true > /dev/null
is "the node manifest applies" 'daemonset.* created' "$(k3s kubectl apply -f /tmp/node.yaml 2>&1)"
is "two gateway replicas are ready" 'successfully rolled out' "$(k rollout status deploy/safepit-gateway --timeout=400s 2>&1)"
is "the node pod is ready" 'successfully rolled out' "$(k rollout status ds/safepit-node --timeout=400s 2>&1)"
[ $failed = 0 ] || report

SAFEPIT_API_KEY="$(k logs -l app=safepit-gateway --tail=-1 | grep -o 'sp_[A-Za-z0-9_]*' | sort -u)"
is "one replica printed one API key" '^1$' "$(wc -w <<< "$SAFEPIT_API_KEY")"
export SAFEPIT_API_KEY SAFEPIT_URL=https://api.safepit.example.com SSL_CERT_FILE=/tmp/tls.crt
echo '127.0.0.1 api.safepit.example.com' >> /etc/hosts
for _ in $(seq 120); do curl -fs --cacert /tmp/tls.crt "$SAFEPIT_URL/healthz" > /dev/null && break; sleep 2; done
is "Traefik leads to the API" '^200$' "$(curl -s --cacert /tmp/tls.crt -o /dev/null -w '%{http_code}' "$SAFEPIT_URL/healthz")"

for _ in 1 2 3; do id="$(sp create 2>/tmp/err)" && break; done
is "a sandbox starts on Firecracker in a pod" '^sb' "${id:-$(cat /tmp/err)}"
[ -n "${id:-}" ] || report
run() { sp exec --timeout 120s --shell "$1" "$id" < /dev/null 2>&1; }
is "and runs a command, with its own kernel" '^6\.1\.' "$(run 'uname -r')"
p="$(pgrep -x firecracker | head -1)"
is "the VMM has a user of its own" '^[1-9][0-9]{3,}$' "$(awk '/^Uid/ {print $2}' "/proc/$p/status")"
is "and sees nothing but its jail" '^firecracker rootfs.ext4$' "$(cd "/proc/$p/root" && ls -d firecracker etc var rootfs.ext4 2>/dev/null | xargs)"
run 'echo kept > /dev/shm/k; mkdir -p /srv; echo served > /srv/index' > /dev/null

for p in $(k get pods -l app=safepit-gateway -o name); do
  k delete "$p" --wait=true > /dev/null 2>&1
  is "it answers while a replica is replaced" '^kept$' "$(for _ in 1 2 3 4 5; do run 'cat /dev/shm/k' && break; sleep 3; done)"
  k rollout status deploy/safepit-gateway --timeout=300s > /dev/null 2>&1
done

# Asked of the node: a list says what the gateway knew last.
printf 'Authorization: Bearer %s\n' "$SAFEPIT_API_KEY" > /tmp/auth
state() { curl -s --cacert /tmp/tls.crt -H @/tmp/auth "$SAFEPIT_URL/v1/sandboxes/$id" | jq -r .state; }
sp pause "$id" > /dev/null
for _ in $(seq 60); do [ "$(state)" = hibernated ] && break; sleep 2; done
is "a paused sandbox goes to S3" '^hibernated$' "$(state)"
k delete pod -l app=safepit-node --wait=true > /dev/null 2>&1
is "the node pod comes back" 'successfully rolled out' "$(k rollout status ds/safepit-node --timeout=400s 2>&1)"
for _ in 1 2 3 4 5; do sp resume "$id" > /dev/null 2>&1 && break; sleep 5; done
is "the sandbox wakes in the new pod, with its memory and files" '^kept served$' "$(run 'echo "$(cat /dev/shm/k) $(cat /srv/index)"')"
for _ in 1 2 3; do new="$(sp create 2>/tmp/err)" && break; sleep 5; done
is "and makes sandboxes again" '^sb' "${new:-$(cat /tmp/err)}"
[ $failed = 0 ] || report
echo "PROBE OK (${SECONDS} s)"
