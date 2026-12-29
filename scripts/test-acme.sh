#!/usr/bin/env bash
# Checks --tls=acme against Pebble, the test server of Let's Encrypt: `sp server`
# gets a certificate for its API and for the preview of a sandbox, by itself, and
# keeps it over a restart. Pebble reaches it on ports 80 and 443 by name, as
# Let's Encrypt would. Names, certificates and keys exist only on this network.
#
# Needs Docker and Go. The containers are named sp-acme-*, unprivileged, publish
# no port, and are removed at the end.
set -euo pipefail
cd "$(dirname "$0")/.."
P="sp-acme-$$"
IMAGE="${SAFEPIT_TEST_GO_IMAGE:-golang:1.24-bookworm}" # for its curl and openssl
PEBBLE="${SAFEPIT_TEST_PEBBLE_IMAGE:-ghcr.io/letsencrypt/pebble:latest}"
DNS="${SAFEPIT_TEST_PEBBLE_DNS_IMAGE:-ghcr.io/letsencrypt/pebble-challtestsrv:latest}"
DIR=$(mktemp -d)
cleanup() {
  docker rm -fv "$P-server" "$P-pebble" "$P-dns" >/dev/null 2>&1 || true
  docker network rm "$P" >/dev/null 2>&1 || true
  rm -rf "$DIR"
}
trap cleanup EXIT

arch=$(docker version --format '{{.Server.Arch}}')
CGO_ENABLED=0 GOOS=linux GOARCH=$arch go build -trimpath -o "$DIR/sp" ./cmd/sp
cat > "$DIR/pebble.json" <<'EOF'
{"pebble": {"listenAddress": "0.0.0.0:14000", "managementListenAddress": "0.0.0.0:15000",
  "certificate": "test/certs/localhost/cert.pem", "privateKey": "test/certs/localhost/key.pem",
  "httpPort": 80, "tlsPort": 443, "ocspResponderURL": "", "externalAccountBindingRequired": false}}
EOF
chmod 755 "$DIR"

run=(docker run -d --cpus 1 --cpu-shares 256 --network "$P")
docker network create "$P" >/dev/null
"${run[@]}" --name "$P-server" -v "$DIR:/t:ro" "$IMAGE" sleep 900 >/dev/null
ip=$(docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' "$P-server")
# Every name is the server.
"${run[@]}" --name "$P-dns" "$DNS" -defaultIPv4 "$ip" -defaultIPv6 "" -http01 "" -https01 "" -tlsalpn01 "" -doh "" >/dev/null
dns=$(docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' "$P-dns")
"${run[@]}" --name "$P-pebble" --network-alias pebble -e PEBBLE_VA_NOSLEEP=1 -v "$DIR/pebble.json:/pebble.json:ro" \
  "$PEBBLE" -config /pebble.json -dnsserver "$dns:8053" >/dev/null
docker cp -q "$P-pebble:/test/certs/pebble.minica.pem" "$DIR/minica.pem"
chmod 644 "$DIR/minica.pem"

docker exec -i "$P-server" bash -s <<'EOF' || { docker logs "$P-pebble" 2>&1 | tail -30; exit 1; }
set -uo pipefail
export PATH=/t:$PATH SSL_CERT_FILE=/t/minica.pem
for _ in $(seq 60); do curl -fs https://pebble:15000/roots/0 > /tmp/root.pem && break; sleep 0.5; done
unset SSL_CERT_FILE
serve() {
  SSL_CERT_FILE=/t/minica.pem sp server --runtime=local --data-dir=/tmp/data --domain=example.test --tls=acme --tls-preview-acme \
    --acme-directory=https://pebble:14000/dir --acme-email=ops@example.test >> /tmp/log 2>&1 &
  server=$!
  for _ in $(seq 50); do (exec 3<>/dev/tcp/127.0.0.1/443) 2>/dev/null && return; sleep 0.2; done
  cat /tmp/log; exit 1
}
serve
failed=0
is() { if grep -qE -- "$2" <<< "$3"; then echo "ok    $1"; else echo "FAIL  $1: want $2, got $3"; failed=1; fi; }
get() { curl -sS --cacert /tmp/root.pem -m 60 --connect-to "::127.0.0.1:" -o /dev/null -w '%{http_code} %{redirect_url}' "$@" 2>&1; }
serial() { openssl s_client -connect 127.0.0.1:443 -servername "$1" < /dev/null 2>/dev/null | openssl x509 -noout -serial 2>/dev/null; }

is "the API has a certificate that Pebble signed" '^200' "$(get https://safepit.example.test/healthz)"
is "port 80 sends to https" '^30[18] https://safepit.example.test/x' "$(get http://safepit.example.test/x)"
is "another name gets none" 'curl: \((35|60)\)' "$(get https://other.example.test/)"
is "the keys are for the server only" '^700 600$' "$(stat -c %a /tmp/data/acme) $(find /tmp/data/acme -type f -printf '%m\n' | sort -u)"

export SAFEPIT_URL=https://safepit.example.test SSL_CERT_FILE=/tmp/root.pem
echo "127.0.0.1 safepit.example.test" >> /etc/hosts
SAFEPIT_API_KEY=$(sp key create --name t --data-dir=/tmp/data 2>/dev/null | grep -o 'sp_[A-Za-z0-9_-]*' | head -1)
export SAFEPIT_API_KEY
printf 'Authorization: Bearer %s\n' "$SAFEPIT_API_KEY" > /tmp/auth
new() { curl -sS --cacert /tmp/root.pem -H @/tmp/auth "$SAFEPIT_URL/v1/sandboxes" -d "{\"preview_auth\":\"$1\"}" | grep -o '"id":"[^"]*"' | cut -d'"' -f4; }
open=$(new public) closed=$(new token)
is "sandboxes are made over it" '^sb[a-z2-7]{16} sb[a-z2-7]{16}$' "$open $closed"
is "sp works over it" "${closed:-none}" "$(sp ls 2>&1)"
is "a preview with a token gets its own" '^401' "$(get "https://3000-$closed.safepit.example.test/")"
is "a public one doesn't: its id would be published" 'curl: \((35|60)\)' "$(get "https://3000-$open.safepit.example.test/")"
is "nor a sandbox that doesn't exist" 'curl: \((35|60)\)' "$(get https://3000-sbaaaaaaaaaaaaaaaa.safepit.example.test/)"

before=$(serial safepit.example.test)
kill "$server"; wait "$server" 2>/dev/null
serve
is "after a restart it has the same one" "^${before:-none}\$" "$(serial safepit.example.test)"
[ "$failed" = 0 ] || { tail -30 /tmp/log; exit 1; }
EOF
echo "ACME OK"
