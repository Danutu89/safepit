#!/bin/sh
# Runs the store tests, or the given command, on a Postgres of its own: a temporary directory, a free
# port on 127.0.0.1, stopped and removed at the end. Needs the Postgres server
# programs (Debian: apt-get install postgresql); as root it runs them as the
# user postgres, since they refuse root.
#
# Usage: sh scripts/test-postgres.sh [go test flags]
#        sh scripts/test-postgres.sh -- <command...>
# The command finds the server in SAFEPIT_TEST_POSTGRES_DSN.

set -eu

cd "$(dirname "$0")/.."

BIN=$(dirname "$(command -v initdb || ls /usr/lib/postgresql/*/bin/initdb 2>/dev/null | tail -n 1)")
[ -x "$BIN/initdb" ] || {
  echo "test-postgres: no Postgres server programs (initdb) found" >&2
  exit 1
}

DIR=$(mktemp -d)
PORT=${SAFEPIT_TEST_POSTGRES_PORT:-54329}

as_postgres() {
  if [ "$(id -u)" -eq 0 ]; then
    su postgres -s /bin/sh -c "cd / && $1"
  else
    sh -c "$1"
  fi
}

cleanup() {
  as_postgres "'$BIN/pg_ctl' -D '$DIR/data' -m immediate stop" >/dev/null 2>&1 || true
  rm -rf "$DIR"
}
trap cleanup EXIT
trap 'exit 130' HUP INT TERM

[ "$(id -u)" -ne 0 ] || chown postgres "$DIR"
# trust: nothing but this machine reaches it, and it lives as long as the tests.
as_postgres "'$BIN/initdb' -D '$DIR/data' -U postgres -A trust -E UTF8 --no-sync" >/dev/null
as_postgres "'$BIN/pg_ctl' -D '$DIR/data' -l '$DIR/log' -o '-p $PORT -c listen_addresses=127.0.0.1 -c max_connections=300 -k $DIR' -w start" >/dev/null || {
  cat "$DIR/log" >&2
  exit 1
}
"$BIN/postgres" --version

export SAFEPIT_TEST_POSTGRES_DSN="postgres://postgres@127.0.0.1:$PORT/postgres?sslmode=disable"
if [ "${1:-}" = -- ]; then
  shift
  "$@"
  exit
fi
# -count=1: a cached pass would say nothing about this server.
go test -count=1 "$@" ./internal/store
