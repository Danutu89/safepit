#!/bin/sh
# Builds the packages of both SDKs with the version of a release, without
# changing the checkout and without publishing anything:
#   safepit-sdk-X.tgz                 npm, @safepit/sdk
#   safepit_sdk-X.tar.gz and -….whl   PyPI, safepit-sdk
# The CI, the release and a first publish by hand all use this script, so the
# same commit gives packages with the same content.
#
# Usage: sh scripts/pack-sdks.sh <version> <new or empty directory>
#   sh scripts/pack-sdks.sh 0.2.0-rc1 /tmp/packages
# Needs bun, npm, uv and python3.

set -eu

# What builds the Python packages; it writes its version in the wheel.
HATCHLING=1.33.0
PYTHON=3.13

fail() {
  echo "pack-sdks: $*" >&2
  exit 1
}

[ $# -eq 2 ] || fail "usage: sh scripts/pack-sdks.sh <version> <directory>"
ROOT=$(cd "$(dirname "$0")/.." && pwd)
VERSION=$1
for tool in bun npm uv python3; do
  command -v "$tool" >/dev/null 2>&1 || fail "$tool is not installed"
done
python=$(python3 -c 'import sys
sys.path.insert(0, sys.argv[1]); sys.dont_write_bytecode = True
import release
try: print(release.python_version(sys.argv[2]))
except release.ReleaseError: sys.exit(1)' "$ROOT/scripts" "$VERSION") ||
  fail "the version must look like 1.2.3 or 1.2.3-rc1"
mkdir -p "$2"
OUT=$(cd "$2" && pwd)
[ -z "$(ls -A "$OUT")" ] || fail "$OUT is not empty"

TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT
trap 'exit 130' HUP INT TERM

# set_version <file> <old line> <new line>: exactly one line must match.
set_version() {
  python3 - "$@" <<'PY'
import sys
path, old, new = sys.argv[1:]
text = open(path, encoding="utf-8").read()
if text.count(old + "\n") != 1:
    sys.exit(f"pack-sdks: {path} does not have the line {old!r} once")
with open(path, "w", encoding="utf-8") as file:
    file.write(text.replace(old + "\n", new + "\n"))
PY
}

mkdir "$TMP/ts" "$TMP/py" "$TMP/py/src"
cd "$ROOT/sdk/typescript"
cp -R package.json bun.lock tsconfig.json tsconfig.build.json README.md LICENSE src "$TMP/ts/"
cd "$ROOT/sdk/python"
cp pyproject.toml README.md LICENSE "$TMP/py/"
mkdir "$TMP/py/src/safepit"
cp src/safepit/*.py src/safepit/py.typed "$TMP/py/src/safepit/"

cd "$TMP/ts"
set_version package.json '  "version": "0.0.0",' "  \"version\": \"$VERSION\","
set_version src/version.ts 'export const VERSION = "0.0.0";' "export const VERSION = \"$VERSION\";"
bun install --frozen-lockfile --ignore-scripts
bun run build
npm pack --ignore-scripts --pack-destination "$OUT"

cd "$TMP/py"
set_version pyproject.toml 'version = "0.0.0"' "version = \"$python\""
set_version src/safepit/_version.py 'VERSION = "0.0.0"' "VERSION = \"$python\""
echo "hatchling==$HATCHLING" > "$TMP/constraints"
uv build --python "$PYTHON" --build-constraints "$TMP/constraints" --out-dir "$OUT" .
rm -f "$OUT/.gitignore"

cd "$ROOT"
PYTHONDONTWRITEBYTECODE=1 python3 scripts/release.py packages "$OUT" "$VERSION"
echo "The packages of $VERSION are in $OUT"
