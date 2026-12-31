#!/bin/sh
# Production with HA on one machine with systemd: two gateway replicas on Postgres
# with a relay over TLS between them, and a node of its own. Each part gets another
# version with `sp server upgrade`, and goes back, while clients call. No call may
# fail and nothing that is open may be cut. With Firecracker and its jailer the
# node is upgraded too, and its VM stays.
#
# It installs into /usr/local, /etc/safepit and /etc/systemd/system, so it is for a
# machine made for the test. Called by test-server-ssh.sh.
#
# Usage: sh scripts/test-server-ha.sh <release> <another version> [<data directory>]
# The node gets the kernel and the base template of that data directory. Without
# one it has the local runtime, whose sandboxes can't be handed over: then only the
# gateways are upgraded.

set -eu

one=$(cd "$1" && pwd)
two=$(cd "$2" && pwd)
data=${3:-}
if [ -n "$data" ]; then runtime=firecracker nodedata=$data/ha-node; else runtime=local nodedata=/var/lib/safepit-ha-node; fi
case "$(uname -m)" in x86_64) arch=amd64 ;; *) arch=arm64 ;; esac
new=$one/safepit-linux-$arch
next=$two/safepit-linux-$arch
v1=$("$new" version | awk '{print $2; exit}')
v2=$("$next" version | awk '{print $2; exit}')
gwdata=/var/lib/safepit-gateway
port=18080
pgport=54331
url=http://127.0.0.1:$port
dir=$(mktemp -d)
chmod 0755 "$dir" # postgres works in there

[ "$(id -u)" = 0 ] || root=sudo
as_root() { ${root:-} "$@"; }
fail() {
  echo "FAIL: $*" >&2
  as_root journalctl -u 'safepit-gateway@*' -u safepit-node -n 80 --no-pager >&2 || true
  exit 1
}
pg() { as_root su postgres -s /bin/sh -c "cd / && $1"; }
bin=$(dirname "$(command -v initdb || ls /usr/lib/postgresql/*/bin/initdb 2>/dev/null | tail -n 1)")
[ -x "$bin/initdb" ] || fail "no Postgres server programs (initdb)"

streams=""
was=""
server=""
[ ! -e /usr/local/bin/sp ] || was=$(readlink -f /usr/local/bin/sp)
finish() {
  touch "$dir/stop"
  # shellcheck disable=SC2086 # one PID per word
  [ -z "$streams" ] || kill $streams 2> /dev/null || true
  wait
  as_root systemctl disable --now safepit-node 'safepit-gateway@1' 'safepit-gateway@2' > /dev/null 2>&1 || true
  pg "'$bin/pg_ctl' -D '$dir/pg/data' -m immediate stop" > /dev/null 2>&1 || true
  [ -z "$was" ] || as_root ln -sfn "$was" /usr/local/bin/sp
  as_root rm -rf "$dir" "$gwdata" "$nodedata" /etc/safepit/gateway.env /etc/safepit/node.env
  [ -z "$server" ] || as_root systemctl start safepit-server
}
trap finish EXIT
if systemctl is-active --quiet safepit-server; then
  server=yes
  as_root systemctl stop safepit-server
fi

as_root install -d -o postgres "$dir/pg"
pg "'$bin/initdb' -D '$dir/pg/data' -U postgres -A trust -E UTF8 --no-sync" > /dev/null
pg "'$bin/pg_ctl' -D '$dir/pg/data' -l '$dir/pg/log' -o '-p $pgport -c listen_addresses=127.0.0.1 -k $dir/pg' -w start" > /dev/null

random() { od -An -N32 -tx1 /dev/urandom | tr -d ' \n'; }
as_root install -d -m 0700 /etc/safepit "$gwdata" "$nodedata"
if [ -n "$data" ]; then
  as_root mkdir -m 0700 "$nodedata/templates"
  as_root cp -a --reflink=auto "$data/vmlinux" "$nodedata/"
  as_root cp -a --reflink=auto "$data/templates/base" "$nodedata/templates/"
fi
as_root sh -c 'umask 077; cat > /etc/safepit/gateway.env' << EOF
SAFEPIT_DATA_DIR=$gwdata
SAFEPIT_LISTEN=:$port
SAFEPIT_PUBLIC_URL=https://not-this-machine.example.com
SAFEPIT_DOMAIN=localhost
SAFEPIT_STORE=postgres
SAFEPIT_SNAPSHOTS=
SAFEPIT_EGRESS_ALLOW=
SAFEPIT_EXTRA_ARGS="--relay-listen=127.0.0.1:17443-17448 --drain-delay=2s"
SAFEPIT_DATABASE_URL="postgres://postgres@127.0.0.1:$pgport/postgres?sslmode=disable"
SAFEPIT_CLUSTER_SECRET=$(random)
SAFEPIT_PREVIEW_SECRET=$(random)
EOF
# The replicas read it, and so do the commands on their database.
on_store() { as_root sh -c 'set -a; . /etc/safepit/gateway.env; exec "$@"' sh "$@"; }

as_root ln -sfn "$new" /usr/local/bin/sp
units=$(dirname "$0")/../deploy/systemd # make selfhost leaves out that of the node
as_root cp "$units/safepit-gateway@.service" "$units/safepit-node.service" /etc/systemd/system/
as_root systemctl daemon-reload
on_store "$new" migrate --store postgres > /dev/null
as_root systemctl enable --now safepit-gateway@1 safepit-gateway@2 2> /dev/null || fail "the replicas don't start"
on_store "$new" key create --store postgres --name test > "$dir/key"
grep -o 'sp_[A-Za-z0-9_-]*' "$dir/key" | tail -n 1 > "$dir/api-key"
SAFEPIT_API_KEY=$(cat "$dir/api-key")
export SAFEPIT_API_KEY SAFEPIT_URL=$url
on_store "$new" token create --store postgres > "$dir/token"

as_root sh -c 'umask 077; cat > /etc/safepit/node.env' << EOF
SAFEPIT_GATEWAY_URL=$url
SAFEPIT_JOIN_TOKEN=$(sed -n 's/^token: *//p' "$dir/token")
SAFEPIT_DATA_DIR=$nodedata
SAFEPIT_RUNTIME=$runtime
SAFEPIT_NODE_ID=ha-node
SAFEPIT_SNAPSHOTS=
SAFEPIT_EXTRA_ARGS=
EOF
as_root systemctl enable --now safepit-node 2> /dev/null || fail "the node doesn't start"

i=0
until id=$("$new" create --template base --timeout 20m 2> "$dir/err"); do
  i=$((i + 1))
  [ $i -lt 100 ] || fail "no sandbox on the node: $(cat "$dir/err")"
  sleep 0.2
done
vmm() {
  for p in $(pgrep -f -- "--id $id " || true); do
    [ "$(cat "/proc/$p/comm" 2>/dev/null)" = firecracker ] && echo "$p"
  done | head -n 1
}
vm=$(vmm)
[ "$runtime" = local ] || [ -n "$vm" ] || fail "no VMM found"

# client <name> <command...>: calls it until the end, and counts.
client() {
  name=$1
  shift
  (
    n=0
    while [ ! -e "$dir/stop" ]; do
      "$@" > "$dir/$name.out" 2>&1 || echo "call $n: $(cat "$dir/$name.out")" >> "$dir/failed.$name"
      n=$((n + 1))
    done
    echo "$n" > "$dir/calls.$name"
  ) &
}
create_one() { made=$("$new" create --template base --timeout 5m) && "$new" exec "$made" -- true && "$new" rm "$made"; }
client list "$new" ls
client exec "$new" exec "$id" -- true
client create create_one
# One of these at least is on each replica, or goes through the relay.
for n in 1 2 3 4; do
  "$new" exec "$id" -- sh -c 'i=0; while [ ! -e /tmp/ha-go ]; do i=$((i+1)); echo $i; sleep 0.1; done; echo end' > "$dir/stream$n" 2> "$dir/stream$n.err" &
  streams="$streams $!"
  until [ -s "$dir/stream$n" ]; do sleep 0.1; done
done

main() { systemctl show -p MainPID --value "$1"; }
status() { as_root /usr/local/bin/sp server status --all --json --data-dir "$gwdata"; }
# upgrade <unit> <version> <arguments of sp server upgrade...>
upgrade() {
  unit=$1 want=$2
  shift 2
  case "$unit" in safepit-gateway) units='safepit-gateway@1 safepit-gateway@2' ;; *) units=$unit ;; esac
  before=""
  for u in $units; do before="$before $(main "$u")"; done
  as_root env SAFEPIT_API_KEY="$SAFEPIT_API_KEY" "$new" server upgrade --unit "$unit" "$@" || fail "$unit to $want"
  for u in $units; do
    systemctl is-active --quiet "$u" || fail "$u is not active"
    case " $before " in *" $(main "$u") "*) fail "$u has the process of before" ;; esac
    [ "$(as_root readlink -f "/proc/$(main "$u")/exe")" = "/usr/local/lib/safepit/versions/$want/sp" ] || fail "$u does not run $want"
  done
  [ "$(vmm)" = "$vm" ] || fail "$unit to $want: the sandbox has another VMM"
}

upgrade safepit-gateway "$v2" --from "$two"
status > "$dir/status"
[ "$(grep -c '"draining": false' "$dir/status")" = 2 ] || fail "not two replicas that serve: $(cat "$dir/status")"
if [ "$runtime" != local ]; then
  upgrade safepit-node "$v2" --from "$two"
  upgrade safepit-node "$v1" --to-previous
fi
# The way back, which finds what runs, not what was upgraded last.
upgrade safepit-gateway "$v1" --from "$one"
as_root /usr/local/bin/sp server status --all --data-dir "$gwdata"

"$new" exec "$id" -- touch /tmp/ha-go
for n in 1 2 3 4; do
  i=0
  until [ "$(tail -n 1 "$dir/stream$n")" = end ]; do
    i=$((i + 1))
    [ $i -lt 100 ] || fail "stream $n was cut: $(tail -n 2 "$dir/stream$n" "$dir/stream$n.err")"
    sleep 0.1
  done
  [ "$(grep -c '^[0-9]' "$dir/stream$n")" = "$(grep '^[0-9]' "$dir/stream$n" | tail -n 1)" ] || fail "stream $n lost output"
done
sleep 1 # what is missing now shows in the next calls
touch "$dir/stop"
wait
for name in list exec create; do
  echo "$name: $(cat "$dir/calls.$name") calls"
  [ "$(cat "$dir/calls.$name")" -gt 2 ] || fail "$name: too few calls to tell"
  [ ! -s "$dir/failed.$name" ] || fail "$name: $(cat "$dir/failed.$name")"
done
"$new" rm "$id" > /dev/null
echo "HA: gateways and node upgraded and back, nothing was cut"
