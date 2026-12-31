#!/bin/sh
# Installs the packages of scripts/pack-sdks.sh the way a user does, each in a
# clean temporary directory, and uses them against a local `sp server`.
#
# Usage: sh scripts/test-packages.sh <directory>
# Needs Go, npm, node and python3; downloads httpx and, for the sdist, hatchling.

set -eu

ROOT=$(cd "$(dirname "$0")/.." && pwd)
DIST=$(cd "${1:?usage: sh scripts/test-packages.sh <directory>}" && pwd)
TMP=$(mktemp -d)
SERVER=
cleanup() {
  [ -z "$SERVER" ] || { kill "$SERVER" 2>/dev/null || true; wait "$SERVER" 2>/dev/null || true; }
  rm -rf "$TMP"
}
trap cleanup EXIT
trap 'exit 130' HUP INT TERM

fail() {
  echo "test-packages: $*" >&2
  [ ! -s "$TMP/log" ] || tail -n 20 "$TMP/log" >&2
  exit 1
}

(cd "$ROOT" && go build -o "$TMP/sp" ./cmd/sp)
port=$(python3 -c 'import socket; s = socket.socket(); s.bind(("127.0.0.1", 0)); print(s.getsockname()[1])')
"$TMP/sp" server --runtime=local --listen="127.0.0.1:$port" --data-dir="$TMP/data" >"$TMP/log" 2>&1 &
SERVER=$!
SAFEPIT_URL="http://127.0.0.1:$port"
SAFEPIT_API_KEY=
tries=0
while [ -z "$SAFEPIT_API_KEY" ]; do
  tries=$((tries + 1))
  [ "$tries" -le 300 ] || fail "the server printed no key"
  kill -0 "$SERVER" 2>/dev/null || fail "the server stopped"
  sleep 0.1
  SAFEPIT_API_KEY=$(sed -n 's/.*API key:[[:space:]]*\(sp_[A-Za-z0-9_]*\).*/\1/p' "$TMP/log" | head -n 1)
done
export SAFEPIT_URL SAFEPIT_API_KEY
until curl -fsS --noproxy '*' -o /dev/null "$SAFEPIT_URL/healthz" 2>/dev/null; do
  tries=$((tries + 1))
  [ "$tries" -le 600 ] || fail "the server does not answer"
  sleep 0.1
done

mkdir "$TMP/npm"
cd "$TMP/npm"
echo '{"private": true, "type": "module"}' > package.json
npm install --no-audit --no-fund --ignore-scripts "$DIST"/safepit-sdk-*.tgz
cat > use.mjs <<'JS'
import { Client, ExecError } from "@safepit/sdk";
const sandbox = await new Client().create({ metadata: { task: "package" } });
try {
  await sandbox.files.write("a.txt", "from npm");
  const result = await sandbox.exec("cat a.txt");
  if (result.exitCode !== 0 || result.stdout !== "from npm") throw new Error(JSON.stringify(result));
  const failed = await sandbox.exec("exit 3", { check: true }).catch((error) => error);
  if (!(failed instanceof ExecError)) throw new Error(`not an ExecError: ${failed}`);
} finally {
  await sandbox.kill();
}
JS
node use.mjs || fail "the npm package does not work"
echo "ok npm package"

cat > "$TMP/use.py" <<'PY'
from importlib.metadata import version

from safepit import Client, ExecError

with Client() as client, client.create(metadata={"task": "package"}) as sandbox:
    sandbox.files.write("a.txt", "from PyPI")
    result = sandbox.exec("cat a.txt")
    assert (result.exit_code, result.stdout) == (0, "from PyPI"), result
    try:
        sandbox.exec("exit 3", check=True)
    except ExecError:
        pass
    else:
        raise AssertionError("no ExecError")
print("installed", version("safepit-sdk"))
PY
for package in "$DIST"/safepit_sdk-*.whl "$DIST"/safepit_sdk-*.tar.gz; do
  python3 -m venv "$TMP/venv"
  "$TMP/venv/bin/python" -m pip install --quiet --disable-pip-version-check "$package"
  (cd "$TMP" && "$TMP/venv/bin/python" -I use.py) || fail "$(basename "$package") does not work"
  rm -rf "$TMP/venv"
  echo "ok $(basename "$package")"
done
