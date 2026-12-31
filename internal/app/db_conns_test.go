package app

import (
	"context"
	"database/sql"
	"io"
	"log/slog"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/Danutu89/safepit/internal/store"
)

func TestDBMaxConnsRefused(t *testing.T) {
	const pg = "postgres://127.0.0.1:1/none"
	for name, c := range map[string]struct {
		cfg  Config
		want string
	}{
		"too few":  {Config{Role: "gateway", Store: pg, DBMaxConns: 4}, "from 5 to 1000"},
		"negative": {Config{Role: "gateway", Store: pg, DBMaxConns: -1}, "from 5 to 1000"},
		"too many": {Config{Role: "gateway", Store: pg, DBMaxConns: 1001}, "from 5 to 1000"},
		"sqlite":   {Config{Role: "gateway", Store: "sqlite", DBMaxConns: 20}, "Postgres"},
		"a node":   {Config{Role: "node", DBMaxConns: 20}, "not node"},
	} {
		c.cfg.DataDir, c.cfg.NoHandover = t.TempDir(), true
		if a, err := Start(t.Context(), c.cfg); err == nil || !strings.Contains(err.Error(), c.want) {
			if err == nil {
				a.Close()
			}
			t.Errorf("%s: %v, want %q", name, err, c.want)
		}
	}
}

// A burst takes as many connections as the flag says, and no more.
func TestDBMaxConns(t *testing.T) {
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
	defer admin.Close()
	const schema = "sptest_conns"
	if _, err := admin.Exec("DROP SCHEMA IF EXISTS " + schema + " CASCADE; CREATE SCHEMA " + schema); err != nil {
		t.Fatal(err)
	}
	defer admin.Exec("DROP SCHEMA " + schema + " CASCADE")
	q := u.Query()
	q.Set("search_path", schema)
	for flag, want := range map[int]int{0: store.DefaultMaxConns, 7: 7, 30: 30} {
		q.Set("application_name", "sptest_conns")
		u.RawQuery = q.Encode()
		cfg := Config{Role: "gateway", Store: u.String(), DBMaxConns: flag, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
		st, err := openStore(t.Context(), &cfg)
		if err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		for range 300 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if _, err := st.ListSandboxes(context.Background(), ""); err != nil {
					t.Error(err)
				}
			}()
		}
		wg.Wait()
		var n int // they stay open for the next burst
		if err := admin.QueryRow("SELECT COUNT(*) FROM pg_stat_activity WHERE application_name = 'sptest_conns'").Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != want {
			t.Errorf("--db-max-conns=%d: %d connections, want %d", flag, n, want)
		}
		st.Close()
		waitGone(t, admin)
	}
}

func waitGone(t *testing.T, admin *sql.DB) {
	t.Helper()
	for range 500 {
		var n int
		if err := admin.QueryRow("SELECT COUNT(*) FROM pg_stat_activity WHERE application_name = 'sptest_conns'").Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n == 0 {
			return
		}
	}
	t.Fatal("the connections of a closed store stay")
}
