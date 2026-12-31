package app

import (
	"bytes"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/store"
	"github.com/Danutu89/safepit/internal/store/storetest"
)

// oldDatabase is one of the first release, on Postgres or SQLite.
func oldDatabase(t *testing.T, driver string) (dsn string) {
	t.Helper()
	raw := ""
	if driver == "sqlite" {
		path := filepath.Join(t.TempDir(), "old.db")
		dsn, raw = "sqlite:"+path, store.NewSQLiteDSN(path)
	} else {
		dsn = emptyPostgres(t)
		raw = dsn
	}
	db, err := sql.Open(driver, raw)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	storetest.MakeOld(t, driver, db)
	return dsn
}

func emptyPostgres(t *testing.T) string {
	t.Helper()
	u, err := url.Parse(os.Getenv("SAFEPIT_TEST_POSTGRES_DSN"))
	if err != nil {
		t.Fatal("SAFEPIT_TEST_POSTGRES_DSN must be a postgres:// URL")
	}
	if u.Host == "" {
		t.Skip("set SAFEPIT_TEST_POSTGRES_DSN to run this on Postgres")
	}
	admin, err := sql.Open("pgx", u.String())
	if err != nil {
		t.Fatal(err)
	}
	schema := fmt.Sprintf("spapp_%d_%d", os.Getpid(), time.Now().UnixNano())
	if _, err := admin.Exec("CREATE SCHEMA " + schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		admin.Exec("DROP SCHEMA " + schema + " CASCADE")
		admin.Close()
	})
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	return u.String()
}

// A server brings the schema up to date by itself, but for replicas on
// Postgres, where the others go on serving. --migrate says otherwise.
func TestWhoMigrates(t *testing.T) {
	for _, tc := range []struct {
		driver, migrate string
		ha, refused     bool
	}{
		{"sqlite", "", false, false},
		{"sqlite", "", true, false},
		{"sqlite", "off", false, true},
		{"pgx", "", false, false},
		{"pgx", "", true, true},
		{"pgx", "auto", true, false},
		{"pgx", "off", false, true},
	} {
		t.Run(fmt.Sprintf("%s migrate=%s ha=%v", tc.driver, tc.migrate, tc.ha), func(t *testing.T) {
			dsn := oldDatabase(t, tc.driver)
			var log bytes.Buffer
			cfg := &Config{Store: dsn, DataDir: t.TempDir(), HA: tc.ha, Migrate: tc.migrate, Logger: slog.New(slog.NewTextHandler(&log, nil))}
			st, err := openStore(t.Context(), cfg)
			if tc.refused {
				var behind *store.SchemaError
				if !errors.As(err, &behind) || !strings.Contains(err.Error(), "sp migrate") {
					t.Fatalf("an old schema: %v", err)
				}
				if now, err := store.CheckSchema(t.Context(), dsn); err != nil || now.Current != storetest.OldSchema {
					t.Errorf("schema %d, want it unchanged: %v", now.Current, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			st.Close()
			if !strings.Contains(log.String(), "migrated the database") || strings.Contains(log.String(), "copied the database") != (tc.driver == "sqlite") {
				t.Errorf("the log does not say what happened:\n%s", &log)
			}
		})
	}
}

// The first replica makes the schema of an empty database, with nothing to do
// before.
func TestReplicasOnAnEmptyDatabase(t *testing.T) {
	dsn := emptyPostgres(t)
	errs := make(chan error, 3)
	for range cap(errs) {
		go func() {
			st, err := openStore(t.Context(), &Config{Store: dsn, HA: true})
			if err == nil {
				err = st.Close()
			}
			errs <- err
		}()
	}
	for range cap(errs) {
		if err := <-errs; err != nil {
			t.Error(err)
		}
	}
}

func TestMigrateFlagIsChecked(t *testing.T) {
	for want, cfg := range map[string]Config{
		`--migrate "never"`:           {Migrate: "never", Role: "gateway"},
		"--migrate applies to the ga": {Migrate: "off", Role: "node"},
	} {
		if a, err := Start(t.Context(), cfg); err == nil {
			a.Close()
			t.Errorf("it started with %+v", cfg.Migrate)
		} else if !strings.Contains(err.Error(), want) {
			t.Errorf("%q, want %q", err, want)
		}
	}
}
