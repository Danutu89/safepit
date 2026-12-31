package store_test

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/Danutu89/safepit/internal/store"
)

// dropPolicies takes a database back to the schema before migration 9.
func dropPolicies(t *testing.T, db *sql.DB) {
	t.Helper()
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
		"DROP INDEX sandboxes_api_key",
		"DROP INDEX api_keys_sandbox",
		"ALTER TABLE api_keys DROP COLUMN parent_id",
		"ALTER TABLE api_keys DROP COLUMN policy",
		"ALTER TABLE api_keys DROP COLUMN sandbox_id",
		"ALTER TABLE api_keys DROP COLUMN last_used_at",
		"ALTER TABLE api_keys DROP COLUMN last_client",
		"ALTER TABLE sandboxes DROP COLUMN api_key_id",
		"ALTER TABLE sandboxes DROP COLUMN egress_policy",
		"ALTER TABLE sandboxes DROP COLUMN idle_pause_sec",
		"ALTER TABLE sandboxes DROP COLUMN idle_delete_sec",
		"ALTER TABLE sandboxes DROP COLUMN state_reason",
		"ALTER TABLE sandboxes DROP COLUMN agent_auth",
		"ALTER TABLE sandboxes DROP COLUMN desktop_link_gen",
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
		"ALTER TABLE nodes DROP COLUMN features",
		"DROP TABLE auth_profiles",
		"DROP TABLE secrets",
		"DROP TABLE snapshots",
		"DELETE FROM schema_migrations WHERE version >= 9",
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
}

// Keys and sandboxes from before the policies keep working after the upgrade:
// the keys have no limits, and the policy of the sandboxes is unknown.
func TestUpgradeAddsPolicies(t *testing.T) {
	upgrade := func(t *testing.T, driver, rawDSN string, open func() (*store.SQL, error)) {
		ctx := t.Context()
		s, err := open()
		if err != nil {
			t.Fatal(err)
		}
		for _, err := range []error{
			s.CreateAPIKey(ctx, store.APIKey{ID: "k1", OwnerID: "o", Hash: "h1", Prefix: "p"}),
			s.UpsertTemplate(ctx, store.Template{ID: "t1", Name: "t1"}),
			s.CreateSandbox(ctx, store.Sandbox{ID: "sb1", OwnerID: "o", TemplateID: "t1", Runtime: "local", State: "running"}),
			s.Close(),
		} {
			if err != nil {
				t.Fatal(err)
			}
		}
		db, err := sql.Open(driver, rawDSN)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		dropPolicies(t, db)

		for range 2 { // the upgrade, then an ordinary restart
			if s, err = open(); err != nil {
				t.Fatal(err)
			}
			k, err := s.LookupAPIKey(ctx, "h1")
			if err != nil || k.OwnerID != "o" || k.Policy != "" || k.SandboxID != "" || k.ParentID != "" {
				t.Fatalf("old key: %+v %v", k, err)
			}
			sb, err := s.GetSandbox(ctx, "sb1")
			if err != nil || sb.State != "running" || sb.APIKeyID != "" || sb.EgressPolicy != "" || sb.IdlePauseSec != 0 || sb.IdleDeleteSec != 0 {
				t.Fatalf("old sandbox: %+v %v", sb, err)
			}
			if l, err := s.ListSecrets(ctx, ""); err != nil || len(l) != 0 {
				t.Fatalf("secrets: %+v %v", l, err)
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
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
