package store_test

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/Danutu89/safepit/internal/store"
)

// After the upgrade, only the sandboxes that have credentials are to be
// matched with secrets. A server that is still the old one writes both kinds of
// rows without a state.
func TestUpgradeFindsWhoMayUseSecrets(t *testing.T) {
	upgrade := func(t *testing.T, driver, rawDSN string, open func() (*store.SQL, error)) {
		ctx := t.Context()
		s, err := open()
		if err != nil {
			t.Fatal(err)
		}
		if err := s.UpsertTemplate(ctx, store.Template{ID: "t"}); err != nil {
			t.Fatal(err)
		}
		if err := s.UpsertNode(ctx, store.Node{ID: "n", State: "ready"}); err != nil {
			t.Fatal(err)
		}
		for id, p := range map[string]string{
			"none": `{"allow_domains":["x.org"]}`, "unknown": "", "with": `{"allow_domains":null,"credentials":[{"domain":"x.org","header":"H","value":"v"}]}`,
		} {
			if err := s.CreateSandbox(ctx, store.Sandbox{ID: id, OwnerID: "o", NodeID: "n", TemplateID: "t", State: "running", EgressPolicy: p}); err != nil {
				t.Fatal(err)
			}
		}
		s.Close()
		db, err := sql.Open(driver, rawDSN)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		dropDisks(t, db)
		for _, q := range []string{
			"DROP INDEX IF EXISTS sandboxes_moving",
			"DROP INDEX IF EXISTS sandboxes_node_load",
			"ALTER TABLE nodes DROP COLUMN resources", "ALTER TABLE nodes DROP COLUMN labels", "ALTER TABLE owners DROP COLUMN pools",
			"ALTER TABLE sandboxes DROP COLUMN sleep", "ALTER TABLE sandboxes DROP COLUMN sleep_n",
			"ALTER TABLE sandboxes DROP COLUMN move_id",
			"ALTER TABLE sandboxes DROP COLUMN move_to",
			"ALTER TABLE sandboxes DROP COLUMN moves",
			"DROP TABLE sandbox_moves",
			"ALTER TABLE replicas DROP COLUMN draining",
			"ALTER TABLE replicas DROP COLUMN version",
			"ALTER TABLE replicas DROP COLUMN host",
			"ALTER TABLE replicas DROP COLUMN instance",
			"DROP TABLE secret_uses",
			"DROP INDEX sandboxes_secret_state",
			"ALTER TABLE sandboxes DROP COLUMN secret_state",
			"ALTER TABLE sandboxes DROP COLUMN run",
			"ALTER TABLE sandboxes DROP COLUMN end_reason",
			"DROP INDEX sandboxes_guard_due", "ALTER TABLE sandboxes DROP COLUMN guard_due",
			"ALTER TABLE owners DROP COLUMN starts_blocked", "ALTER TABLE owners DROP COLUMN cpu",
			"ALTER TABLE owners DROP COLUMN default_vcpus",
			"ALTER TABLE owners DROP COLUMN default_memory_mib",
			"ALTER TABLE owners DROP COLUMN default_disk_mib",
			"DELETE FROM schema_migrations WHERE version >= 28",
		} {
			if _, err := db.Exec(q); err != nil {
				t.Fatalf("%s: %v", q, err)
			}
		}
		if s, err = open(); err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		l, err := s.ListSecretState(ctx, store.SecretsUnmatched)
		if err != nil || len(l) != 1 || l[0].ID != "with" {
			t.Fatalf("to be matched: %+v %v", l, err)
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

// A server of the version before writes a secret without a word to anybody.
func TestReconcileFindsWritesOfOlderServers(t *testing.T) {
	path := filepath.Join(t.TempDir(), "safepit.db")
	s, err := store.OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := t.Context()
	if err := s.UpsertTemplate(ctx, store.Template{ID: "t"}); err != nil {
		t.Fatal(err)
	}
	if err := s.UpsertNode(ctx, store.Node{ID: "n", State: "ready"}); err != nil {
		t.Fatal(err)
	}
	sec, err := s.WriteSecret(ctx, store.Secret{OwnerID: "o", Name: "a", Domain: "x.org", Header: "H", Value: "v"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.CreateSandbox(ctx, store.Sandbox{ID: "s", OwnerID: "o", NodeID: "n", TemplateID: "t", State: "running",
		Uses: []store.SecretUse{{Name: "a", Version: sec.Version, WrittenAt: sec.UpdatedAt}}}); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", store.NewSQLiteDSN(path))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	behind := func() int {
		t.Helper()
		if err := s.ReconcileSecretUses(ctx); err != nil {
			t.Fatal(err)
		}
		l, err := s.ListSecretState(ctx, store.SecretsBehind)
		if err != nil {
			t.Fatal(err)
		}
		return len(l)
	}
	if behind() != 0 {
		t.Fatal("behind before the write")
	}
	if _, err := db.Exec("UPDATE secrets SET value = 'w', updated_at = updated_at + 1"); err != nil {
		t.Fatal(err)
	}
	if behind() != 1 {
		t.Fatal("nobody noticed the write")
	}
}
