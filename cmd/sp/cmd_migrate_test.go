package main

import (
	"database/sql"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/Danutu89/safepit/internal/store"
	"github.com/Danutu89/safepit/internal/store/storetest"
)

func migrate(t *testing.T, args ...string) (code int, stdout, stderr string, err error) {
	t.Helper()
	stdout, stderr, err = runCLI(t, "", func() (err error) { code, err = cmdMigrate(args); return err })
	return code, stdout, stderr, err
}

func oldSQLite(t *testing.T, dir string) (path string) {
	t.Helper()
	path = filepath.Join(dir, "safepit.db")
	db, err := sql.Open("sqlite", store.NewSQLiteDSN(path))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	storetest.MakeOld(t, "sqlite", db)
	return path
}

func TestMigrateCommand(t *testing.T) {
	dir := t.TempDir()
	path := oldSQLite(t, dir)
	want := "sqlite:" + path + ": schema 14, needs "
	for range 2 { // the first check changed nothing
		code, out, _, err := migrate(t, "--check", "--data-dir="+dir)
		if err != nil || code != 3 || !strings.Contains(out, want) ||
			!strings.Contains(out, "  missing: migration 15 (sandboxes)\n") || !strings.Contains(out, "  missing: migration 32 (sandbox_queue)\n") {
			t.Fatalf("check: %d %v\n%s", code, err, out)
		}
	}
	code, out, _, err := migrate(t, "--data-dir="+dir)
	backup := regexp.MustCompile(`  backup: (.*\.schema-14\..*\.bak)\n`).FindStringSubmatch(out)
	if err != nil || code != 0 || !strings.Contains(out, want) || backup == nil || !regexp.MustCompile(`  migration 32 \(sandbox_queue\): \d+m?s\n`).MatchString(out) {
		t.Fatalf("migrate: %d %v\n%s", code, err, out)
	}
	if _, err := os.Stat(backup[1]); err != nil {
		t.Error(err)
	}
	for _, args := range [][]string{{"--check"}, {}} {
		code, out, _, err := migrate(t, append(args, "--data-dir="+dir)...)
		if err != nil || code != 0 || !strings.HasSuffix(out, "up to date\n") {
			t.Errorf("%q afterwards: %d %v\n%s", args, code, err, out)
		}
	}

	dir = t.TempDir()
	path = oldSQLite(t, dir)
	if _, out, _, err := migrate(t, "--no-backup", "--store=sqlite:"+path); err != nil || strings.Contains(out, "backup") {
		t.Errorf("without a backup: %v\n%s", err, out)
	}

	dir = t.TempDir()
	if code, out, _, err := migrate(t, "--check", "--data-dir="+dir); err != nil || code != 3 || !strings.Contains(out, "empty") {
		t.Errorf("check of nothing: %d %v\n%s", code, err, out)
	}
	if left, err := os.ReadDir(dir); err != nil || len(left) != 0 {
		t.Errorf("the check left %v: %v", left, err)
	}
	if code, _, _, err := migrate(t, "--data-dir="+dir); err != nil || code != 0 {
		t.Errorf("an empty database: %d %v", code, err)
	}
	if code, _, _, err := migrate(t, "--check", "--data-dir="+dir); err != nil || code != 0 {
		t.Errorf("a new database: %d %v", code, err)
	}
	if code, out, _, err := migrate(t, "--store=file", "--data-dir="+dir); err != nil || code != 0 || !strings.Contains(out, "nothing to migrate") {
		t.Errorf("a file store: %d %v\n%s", code, err, out)
	}
}

// Neither the output nor an error shows a DSN, and a password is refused where
// every process of the machine can read it.
func TestMigrateHidesTheDSN(t *testing.T) {
	for _, dsn := range []string{
		"postgres://u:hunter2@127.0.0.1:1/db",
		"postgresql://127.0.0.1:1/db?user=u&password=hunter2",
		"postgres://u:hunter2%zz@127.0.0.1:1/db",
	} {
		_, out, stderr, err := migrate(t, "--check", "--store="+dsn)
		if err == nil || !strings.Contains(err.Error(), "SAFEPIT_DATABASE_URL") || strings.Contains(out+stderr+err.Error(), "hunter2") {
			t.Errorf("a password in --store: %v", err)
		}
		t.Setenv("SAFEPIT_DATABASE_URL", dsn)
		_, out, stderr, err = migrate(t, "--store=postgres")
		if err == nil || strings.Contains(out+stderr+err.Error(), "hunter2") {
			t.Errorf("from the environment: %v", err)
		}
	}
	t.Setenv("SAFEPIT_DATABASE_URL", "")
	for _, args := range [][]string{{"--store=postgres"}, {"--store=memory"}, {"--store=mysql://u:hunter2@h/d"}, {"--lock-timeout=0"}, {"--lock-timeout=-1s"}, {"more"}} {
		if _, _, _, err := migrate(t, append(args, "--data-dir="+t.TempDir())...); err == nil || strings.Contains(err.Error(), "hunter2") {
			t.Errorf("%s: %v", args[0], err)
		}
	}
}

// The exit codes as a script sees them, and a server that may not migrate.
func TestMigrateExitCodes(t *testing.T) {
	dir := t.TempDir()
	oldSQLite(t, dir)
	run := func(args ...string) (int, string) {
		c := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestSafepitHelper$")
		c.Env = append(os.Environ(), "HOME="+dir, "SAFEPIT_TEST_ARGS="+strings.Join(append(args, "--data-dir="+dir), "\n"))
		out, _ := c.CombinedOutput()
		return c.ProcessState.ExitCode(), string(out)
	}
	for _, tc := range []struct {
		args []string
		code int
		says string
	}{
		{[]string{"migrate", "--check"}, 3, "missing: migration 15"},
		{[]string{"server", "--role=gateway", "--listen=127.0.0.1:0", "--migrate=off"}, 1, "sp migrate"},
		{[]string{"migrate"}, 0, "backup: "},
		{[]string{"migrate", "--check"}, 0, "up to date"},
		{[]string{"migrate", "--store=memory"}, 1, "sp: --store=memory"},
		{[]string{"migrate", "--chekc"}, 2, "--check"},
	} {
		if code, out := run(tc.args...); code != tc.code || !strings.Contains(out, tc.says) {
			t.Errorf("sp %s: exit code %d, want %d and %q:\n%s", strings.Join(tc.args, " "), code, tc.code, tc.says, out)
		}
	}
}

// On Postgres, sp migrate and the commands for the store: those make the
// schema of an empty database, but don't change one that servers of an older
// version use.
func TestMigratePostgres(t *testing.T) {
	u, err := url.Parse(os.Getenv("SAFEPIT_TEST_POSTGRES_DSN"))
	if err != nil {
		t.Fatal("SAFEPIT_TEST_POSTGRES_DSN must be a postgres:// URL")
	}
	if u.Host == "" {
		t.Skip("set SAFEPIT_TEST_POSTGRES_DSN to run this on Postgres")
	}
	db, err := sql.Open("pgx", u.String())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1) // for the search_path
	const schema = "spcli_migrate"
	defer db.Exec("DROP SCHEMA IF EXISTS " + schema + " CASCADE")
	for _, q := range []string{"DROP SCHEMA IF EXISTS " + schema + " CASCADE", "CREATE SCHEMA " + schema, "SET search_path = " + schema} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	storetest.MakeOld(t, "pgx", db)
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	t.Setenv("SAFEPIT_DATABASE_URL", u.String())

	if _, _, err := key(t, "ls", "--store=postgres"); err == nil || !strings.Contains(err.Error(), "sp migrate") {
		t.Errorf("sp key ls on an old schema: %v", err)
	}
	if code, out, _, err := migrate(t, "--check", "--store=postgres"); err != nil || code != 3 || !strings.HasPrefix(out, "postgres: schema 14, needs ") {
		t.Errorf("check: %d %v\n%s", code, err, out)
	}
	code, out, _, err := migrate(t, "--store=postgres", "--lock-timeout=500ms")
	if err != nil || code != 0 || !strings.Contains(out, "  migration 15 (sandboxes; indexes): ") || strings.Contains(out, u.Host) {
		t.Errorf("migrate: %d %v\n%s", code, err, out)
	}
	if out, _, err := key(t, "ls", "--store=postgres"); err != nil || !strings.Contains(out, "k ") {
		t.Errorf("sp key ls: %v\n%s", err, out)
	}
}
