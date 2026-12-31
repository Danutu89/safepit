package store_test

import (
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/store"
)

// dropOwnNodes goes back to a schema from before nodes had owners, but for what
// goes with disk_spans.
func dropOwnNodes(t *testing.T, db *sql.DB) {
	t.Helper()
	drops := []string{"DROP FUNCTION safepit_own_node() CASCADE"}
	if db.QueryRow("SELECT sqlite_version()").Scan(new(string)) == nil {
		drops = []string{"DROP TRIGGER own_node_insert_sandboxes", "DROP TRIGGER own_node_update_sandboxes", "DROP TRIGGER own_node_insert_snapshots", "DROP TRIGGER own_node_update_snapshots"}
	}
	// Migration 49, own_nodes.go.
	drops = append(drops, "ALTER TABLE sandbox_queue DROP COLUMN placement", "ALTER TABLE nodes DROP COLUMN built", "ALTER TABLE nodes DROP COLUMN sleep", "DROP TABLE owner_traffic")
	for _, q := range append(drops, "ALTER TABLE nodes DROP COLUMN owner_id", "ALTER TABLE join_tokens DROP COLUMN owner_id", "ALTER TABLE usage_hours DROP COLUMN own_node") {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
}

// dropDisks goes back to a schema from before disks were counted.
func dropDisks(t *testing.T, db *sql.DB) {
	t.Helper()
	defer dropOwnNodes(t, db)
	drops := []string{"DROP FUNCTION safepit_disk_spans() CASCADE", "DROP TABLE disk_spans"}
	if db.QueryRow("SELECT sqlite_version()").Scan(new(string)) == nil {
		drops = []string{"DROP TRIGGER disk_spans_insert", "DROP TRIGGER disk_spans_update", "DROP TRIGGER disk_spans_delete", "DROP TABLE disk_spans"}
	}
	for _, q := range drops {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
}

// Disks count from the upgrade on, whenever their sandboxes were made, and what
// a server of an older version does to them from then on counts as well.
func TestUpgradeCountsDisks(t *testing.T) {
	upgrade := func(t *testing.T, driver, rawDSN string, open func() (*store.SQL, error)) {
		ctx := t.Context()
		s, err := open()
		must(t, err)
		must(t, s.UpsertTemplate(ctx, store.Template{ID: "t", Name: "t"}))
		must(t, s.UpsertNode(ctx, store.Node{ID: "n", State: "ready"}))
		for _, id := range []string{"old", "gone", "deleted"} {
			must(t, s.CreateSandbox(ctx, store.Sandbox{ID: id, OwnerID: id, NodeID: "n", TemplateID: "t", State: "running", DiskMiB: 1000, CreatedAt: time.Now().Add(-1000 * time.Hour)}))
		}
		must(t, s.DeleteSandbox(ctx, "deleted"))
		must(t, s.Close())
		db, err := sql.Open(driver, rawDSN)
		must(t, err)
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
			"DELETE FROM schema_migrations WHERE version >= 36",
		} {
			mustExec(t, db, q)
		}

		for range 2 { // the upgrade, then an ordinary restart
			s, err = open()
			must(t, err)
			defer s.Close()
		}
		at := time.Now()
		hour := at.UTC().Truncate(time.Hour)
		l, err := s.SumUsage(ctx, store.UsageQuery{From: hour.Add(-500 * time.Hour), To: hour.Add(500 * time.Hour), Now: at.Add(10 * time.Hour), Limit: 10})
		if err != nil || len(l) != 2 || l[0].OwnerID != "gone" || l[1].OwnerID != "old" || l[0].DiskMiBSec < 36000000 || l[0].DiskMiBSec > 36060000 {
			t.Fatalf("%+v %v", l, err)
		}
		// As a server from before does it, which knows of no spans.
		_, err = db.Exec("UPDATE sandboxes SET deleted_at = updated_at, state = 'destroyed' WHERE id = 'gone'")
		must(t, err)
		l, err = s.SumUsage(ctx, store.UsageQuery{From: hour.Add(time.Hour), To: hour.Add(2 * time.Hour), Now: at.Add(10 * time.Hour), Limit: 10})
		if err != nil || len(l) != 1 || l[0].OwnerID != "old" || l[0].DiskMiBSec != 3600000 {
			t.Fatalf("%+v %v", l, err)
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

// A state file keeps its spans when a database takes it over, and one from
// before there were any begins to count.
func TestImportKeepsDisks(t *testing.T) {
	ctx, dir := t.Context(), t.TempDir()
	path := filepath.Join(dir, "state.json")
	file, err := store.OpenFile(path)
	must(t, err)
	must(t, file.UpsertTemplate(ctx, store.Template{ID: "t", Name: "t"}))
	must(t, file.UpsertNode(ctx, store.Node{ID: "n", State: "ready"}))
	for _, id := range []string{"gone", "lives"} {
		must(t, file.CreateSandbox(ctx, store.Sandbox{ID: id, OwnerID: id, NodeID: "n", TemplateID: "t", State: "running", DiskMiB: 1000}))
	}
	time.Sleep(5 * time.Millisecond) // or it had no disk for any time
	must(t, file.DeleteSandbox(ctx, "gone"))
	at := time.Now()
	hour := at.UTC().Truncate(time.Hour)
	q := store.UsageQuery{From: hour.Add(-time.Hour), To: hour.Add(20 * time.Hour), Now: at.Add(10 * time.Hour), Per: time.Hour, Limit: 100}
	want, err := file.SumUsage(ctx, q)
	if err != nil || len(want) < 11 || want[0].OwnerID != "gone" {
		t.Fatalf("%+v %v", want, err)
	}
	b, err := os.ReadFile(path)
	must(t, err)
	var older map[string]any
	must(t, json.Unmarshal(b, &older))
	delete(older, "disk_spans")
	b, err = json.Marshal(older)
	must(t, err)
	before := filepath.Join(dir, "before.json")
	must(t, os.WriteFile(before, b, 0o600))

	db := func(name, from string) *store.SQL {
		t.Helper()
		s, err := store.OpenSQLite(filepath.Join(dir, name))
		must(t, err)
		t.Cleanup(func() { s.Close() })
		must(t, store.ImportStateFile(ctx, s, from))
		return s
	}
	again, err := store.OpenFile(path)
	must(t, err)
	olderFile, err := store.OpenFile(before)
	must(t, err)
	olderDB, takenOver := db("before.db", before), db("s.db", path)
	for name, st := range map[string]store.UsageStore{"file": again, "database": takenOver} {
		if got, err := st.SumUsage(ctx, q); err != nil || !slices.Equal(got, want) {
			t.Errorf("%s: %+v %v, want %+v", name, got, err, want)
		}
	}
	for name, st := range map[string]store.UsageStore{"file": olderFile, "database": olderDB} {
		got, err := st.SumUsage(ctx, q)
		if err != nil || len(got) < 10 || got[0].OwnerID != "lives" || got[1].DiskMiBSec != 3600000 {
			t.Errorf("%s from before: %+v %v", name, got, err)
		}
	}
}
