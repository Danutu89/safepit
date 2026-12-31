package storetest

import (
	"database/sql"
	_ "embed"
	"strings"
	"testing"
)

// rc3Schema is schema.sql of v0.1.0-rc3, the first release. It never changes.
//
//go:embed schema-rc3.sql
var rc3Schema string

// OldSchema is how far a database of MakeOld is.
const OldSchema = 14

// MakeOld makes a database as v0.1.0-rc3 left it, in an empty one: driver is
// "pgx" or "sqlite". There is an API key of owner o in it, whose hash is h.
func MakeOld(t testing.TB, driver string, db *sql.DB) {
	t.Helper()
	schema, at, now := rc3Schema, "TIMESTAMPTZ", "now()"
	if driver == "sqlite" {
		// The same tables, with the defaults that SQLite doesn't know.
		schema, at, now = strings.ReplaceAll(schema, "DEFAULT now()", ""), "INTEGER", "0"
	}
	for _, q := range []string{
		schema,
		"ALTER TABLE secrets ADD COLUMN config TEXT NOT NULL DEFAULT ''",
		"CREATE INDEX api_keys_sandbox ON api_keys (sandbox_id) WHERE sandbox_id <> ''",
		"CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, applied_at " + at + " NOT NULL)",
		"INSERT INTO schema_migrations (version, applied_at) VALUES (14, " + now + ")",
		"INSERT INTO api_keys (id, owner_id, hash, prefix, created_at) VALUES ('k', 'o', 'h', 'p', " + now + ")",
	} {
		if _, err := db.ExecContext(t.Context(), q); err != nil {
			t.Fatal(err)
		}
	}
}
