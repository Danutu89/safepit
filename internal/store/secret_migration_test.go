package store_test

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/Danutu89/safepit/internal/store"
)

// A secret stored before migration 12 is there after it, without a config.
func TestUpgradeKeepsSecrets(t *testing.T) {
	upgrade := func(t *testing.T, driver, rawDSN string, open func() (*store.SQL, error)) {
		ctx := t.Context()
		s, err := open()
		if err != nil {
			t.Fatal(err)
		}
		err = s.PutSecret(ctx, store.Secret{OwnerID: "o", Name: "gh", Domain: "x.org", Header: "X", Value: "sealed"})
		s.Close()
		if err != nil {
			t.Fatal(err)
		}
		db, err := sql.Open(driver, rawDSN)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		dropDisks(t, db)
		for _, q := range []string{
			"DROP INDEX IF EXISTS sandboxes_moving",
			"DROP INDEX IF EXISTS sandboxes_node_load",
			"ALTER TABLE nodes DROP COLUMN resources", "ALTER TABLE nodes DROP COLUMN labels",
			"ALTER TABLE sandboxes DROP COLUMN sleep", "ALTER TABLE sandboxes DROP COLUMN sleep_n",
			"ALTER TABLE sandboxes DROP COLUMN move_id",
			"ALTER TABLE sandboxes DROP COLUMN move_to",
			"ALTER TABLE sandboxes DROP COLUMN moves",
			"DROP TABLE sandbox_moves",
			"ALTER TABLE replicas DROP COLUMN draining",
			"ALTER TABLE replicas DROP COLUMN version",
			"ALTER TABLE replicas DROP COLUMN host",
			"ALTER TABLE replicas DROP COLUMN instance",
			"DROP INDEX sandboxes_owner_use",
			"ALTER TABLE secrets DROP COLUMN config",
			"ALTER TABLE secrets DROP COLUMN version",
			"ALTER TABLE nodes DROP COLUMN cordoned",
			"DROP INDEX sandboxes_suspended",
			"ALTER TABLE sandboxes DROP COLUMN vcpus",
			"ALTER TABLE sandboxes DROP COLUMN memory_mib",
			"ALTER TABLE sandboxes DROP COLUMN disk_mib",
			"ALTER TABLE sandboxes DROP COLUMN stored_bytes",
			"ALTER TABLE sandboxes DROP COLUMN from_snapshot",
			"ALTER TABLE sandboxes DROP COLUMN suspended",
			"ALTER TABLE sandboxes DROP COLUMN told_state",
			"ALTER TABLE sandboxes DROP COLUMN told_at",
			"ALTER TABLE sandboxes DROP COLUMN name",
			"DROP INDEX sandboxes_secret_state",
			"ALTER TABLE sandboxes DROP COLUMN secret_state",
			"ALTER TABLE sandboxes DROP COLUMN run",
			"ALTER TABLE sandboxes DROP COLUMN end_reason",
			"DROP INDEX sandboxes_guard_due", "ALTER TABLE sandboxes DROP COLUMN guard_due",
			"DROP TABLE owners",
			"ALTER TABLE api_keys DROP COLUMN last_used_at",
			"ALTER TABLE api_keys DROP COLUMN last_client",
			"ALTER TABLE nodes DROP COLUMN features",
			"ALTER TABLE sandboxes DROP COLUMN state_reason",
			"ALTER TABLE sandboxes DROP COLUMN agent_auth",
			"ALTER TABLE sandboxes DROP COLUMN desktop_link_gen",
			"DROP TABLE auth_profiles",
			"DELETE FROM schema_migrations WHERE version >= 12",
		} {
			if _, err := db.Exec(q); err != nil {
				t.Fatalf("%s: %v", q, err)
			}
		}
		for range 2 { // the upgrade, then an ordinary restart
			if s, err = open(); err != nil {
				t.Fatal(err)
			}
			l, err := s.ListSecrets(ctx, "o")
			s.Close()
			if err != nil || len(l) != 1 || l[0].Name != "gh" || l[0].Domain != "x.org" || l[0].Header != "X" || l[0].Value != "sealed" || l[0].Config != "" {
				t.Fatalf("after the upgrade: %+v %v", l, err)
			}
		}
	}
	t.Run("sqlite", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "safepit.db")
		upgrade(t, "sqlite", store.NewSQLiteDSN(path), func() (*store.SQL, error) { return store.OpenSQLite(path) })
	})
	t.Run("postgres", func(t *testing.T) {
		dsn := postgresSchema(t)
		upgrade(t, "pgx", dsn, func() (*store.SQL, error) { return store.OpenPostgres(dsn) })
	})
}
