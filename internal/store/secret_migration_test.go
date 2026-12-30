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
		for _, q := range []string{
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
			"ALTER TABLE sandboxes DROP COLUMN services",
			"ALTER TABLE sandboxes DROP COLUMN volumes",
			"DROP TABLE volumes",
			"ALTER TABLE sandboxes DROP COLUMN ingress",
			"DROP TABLE owners",
			"ALTER TABLE api_keys DROP COLUMN last_used_at",
			"ALTER TABLE api_keys DROP COLUMN last_client",
			"ALTER TABLE nodes DROP COLUMN features",
			"ALTER TABLE sandboxes DROP COLUMN state_reason",
			"ALTER TABLE sandboxes DROP COLUMN agent_auth",
			"ALTER TABLE sandboxes DROP COLUMN desktop_link_gen",
			"DROP TABLE auth_profiles",
			"ALTER TABLE templates DROP COLUMN disk_mib",
			"ALTER TABLE templates DROP COLUMN description",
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
