package store_test

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/Danutu89/safepit/internal/store"
)

// oldBase is the row old gateways seeded: 2 vCPU and 1024 MiB, which no
// sandbox ever got.
var oldBase = store.Template{ID: "base", Name: "base", VCPUs: 2, MemoryMiB: 1024}

// templateCases are rows an existing database can hold, and their sizes after
// the upgrade: only the untouched built-in row changes.
func templateCases() map[string]struct {
	row         store.Template
	vcpus, memM int
} {
	type c = struct {
		row         store.Template
		vcpus, memM int
	}
	with := func(f func(*store.Template)) store.Template {
		t := oldBase
		f(&t)
		return t
	}
	return map[string]c{
		"built-in":       {oldBase, 1, 512},
		"other memory":   {with(func(t *store.Template) { t.MemoryMiB = 2048 }), 2, 2048},
		"other vcpus":    {with(func(t *store.Template) { t.VCPUs = 4 }), 4, 1024},
		"own name":       {with(func(t *store.Template) { t.Name = "Base" }), 2, 1024},
		"own rootfs":     {with(func(t *store.Template) { t.RootfsKey = "r" }), 2, 1024},
		"own kernel":     {with(func(t *store.Template) { t.KernelKey = "k" }), 2, 1024},
		"own snapshot":   {with(func(t *store.Template) { t.SnapshotKey = "s" }), 2, 1024},
		"other template": {with(func(t *store.Template) { t.ID, t.Name = "node22", "node22" }), 2, 1024},
	}
}

func checkSize(t *testing.T, st store.Store, id string, vcpus, memM int) {
	t.Helper()
	got, err := st.GetTemplate(t.Context(), id)
	if err != nil || got.VCPUs != vcpus || got.MemoryMiB != memM {
		t.Errorf("template %s: %d vCPU / %d MiB (%v), want %d / %d", id, got.VCPUs, got.MemoryMiB, err, vcpus, memM)
	}
}

func TestUpgradeAlignsBuiltInTemplate(t *testing.T) {
	sqlStore := func(t *testing.T, driver, rawDSN string, open func() (*store.SQL, error)) {
		for name, c := range templateCases() {
			t.Run(name, func(t *testing.T) {
				s, err := open()
				if err != nil {
					t.Fatal(err)
				}
				if err := s.UpsertTemplate(t.Context(), c.row); err != nil {
					t.Fatal(err)
				}
				s.Close()
				// Back to the schema before the sizes were aligned.
				db, err := sql.Open(driver, rawDSN)
				if err != nil {
					t.Fatal(err)
				}
				dropPolicies(t, db)
				if _, err := db.Exec("DELETE FROM schema_migrations WHERE version >= 8"); err != nil {
					t.Fatal(err)
				}
				if s, err = open(); err != nil {
					t.Fatal(err)
				}
				checkSize(t, s, c.row.ID, c.vcpus, c.memM)
				// Later the old numbers are somebody's choice, across restarts too.
				if err := s.UpsertTemplate(t.Context(), oldBase); err != nil {
					t.Fatal(err)
				}
				s.Close()
				if s, err = open(); err != nil {
					t.Fatal(err)
				}
				checkSize(t, s, "base", 2, 1024)
				s.Close()
				if _, err := db.Exec("DELETE FROM templates"); err != nil {
					t.Fatal(err)
				}
				db.Close()
			})
		}
	}
	t.Run("sqlite", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "safepit.db")
		sqlStore(t, "sqlite", store.NewSQLiteDSN(path), func() (*store.SQL, error) { return store.OpenSQLite(path) })
	})
	t.Run("postgres", func(t *testing.T) {
		dsn := postgresSchema(t)
		sqlStore(t, "pgx", dsn, func() (*store.SQL, error) { return store.OpenPostgres(dsn) })
	})
}

// State files written before the change: opened as the file store, and
// imported into a database.
func TestStateFileAlignsBuiltInTemplate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	old := `{"templates":{
		"base":{"id":"base","name":"base","vcpus":2,"memory_mib":1024},
		"node22":{"id":"node22","name":"node22","vcpus":2,"memory_mib":1024}}}`
	if err := os.WriteFile(path, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := store.OpenSQLite(filepath.Join(t.TempDir(), "safepit.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := store.ImportStateFile(t.Context(), s, path); err != nil {
		t.Fatal(err)
	}
	checkSize(t, s, "base", 1, 512)
	checkSize(t, s, "node22", 2, 1024)

	m, err := store.OpenFile(path + ".imported")
	if err != nil {
		t.Fatal(err)
	}
	checkSize(t, m, "base", 1, 512)
	checkSize(t, m, "node22", 2, 1024)
	if err := m.UpsertTemplate(t.Context(), oldBase); err != nil {
		t.Fatal(err)
	}
	if m, err = store.OpenFile(path + ".imported"); err != nil {
		t.Fatal(err)
	}
	checkSize(t, m, "base", 2, 1024)
}
