package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/url"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/Danutu89/safepit/internal/store"
)

// migrationsMissing is the exit code of `sp migrate --check` when the schema is
// behind. It is documented: scripts and `sp server upgrade` rely on it.
const migrationsMissing = 3

// cmdMigrate brings the schema of a store up to date, as a step before the
// servers of a new version start.
func cmdMigrate(args []string) (code int, err error) {
	fs := flag.NewFlagSet("migrate", flag.ExitOnError)
	dataDir := fs.String("data-dir", defaultDataDir(), "data directory of the server")
	dsn := fs.String("store", "", "store DSN (default sqlite:<data-dir>/safepit.db); postgres reads it from SAFEPIT_DATABASE_URL")
	check := fs.Bool("check", false, fmt.Sprintf("only list what is missing; exits with 0 if nothing is and with %d if something is", migrationsMissing))
	lockTimeout := fs.Duration("lock-timeout", store.DefaultLockTimeout, "Postgres: how long a migration may wait for a table, and hold up others, before it lets them through and tries again")
	noBackup := fs.Bool("no-backup", false, "SQLite: don't copy the database first")
	if err := parseFlags(fs, args); err != nil {
		return 0, err
	}
	if err := noMoreArgs(fs, fs.Args()); err != nil {
		return 0, err
	}
	if *lockTimeout < 10*time.Millisecond {
		return 0, fmt.Errorf("--lock-timeout %v: must be at least 10ms", *lockTimeout)
	}
	if hasPassword(*dsn) {
		return 0, errors.New("--store has a password, which every process on this machine can read: put the DSN in SAFEPIT_DATABASE_URL and use --store=postgres")
	}
	full, err := cliDSN(*dataDir, *dsn)
	if err != nil {
		return 0, err
	}
	if strings.HasPrefix(full, "file:") {
		fmt.Fprintln(cliOut, "a file store has no schema: nothing to migrate")
		return 0, nil
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	now, err := store.CheckSchema(ctx, full)
	if err != nil {
		return 0, err
	}
	name := "postgres" // the DSN may have a password
	if strings.HasPrefix(full, "sqlite:") {
		name = full
	}
	switch {
	case len(now.Missing) == 0 && now.Current > now.Newest:
		fmt.Fprintf(cliOut, "%s: schema %d, newer than this sp, which knows %d and can use it: nothing to migrate\n", name, now.Current, now.Newest)
		return 0, nil
	case len(now.Missing) == 0:
		fmt.Fprintf(cliOut, "%s: schema %d, up to date\n", name, now.Current)
		return 0, nil
	case now.Empty:
		fmt.Fprintf(cliOut, "%s: empty, needs schema %d\n", name, now.Newest)
	default:
		fmt.Fprintf(cliOut, "%s: schema %d, needs %d\n", name, now.Current, now.Newest)
	}
	if *check {
		if !now.Empty {
			for _, m := range now.Missing {
				fmt.Fprintf(cliOut, "  missing: %s\n", migrationName(m))
			}
		}
		return migrationsMissing, nil
	}
	start := time.Now()
	st, err := store.OpenWith(ctx, full, store.MigrateOptions{
		LockTimeout: *lockTimeout,
		NoBackup:    *noBackup,
		BackedUp:    func(path string) { fmt.Fprintf(cliOut, "  backup: %s\n", path) },
		Progress: func(p store.MigrationProgress) {
			if p.Retry != nil {
				fmt.Fprintf(cliErr, "sp: %s: another transaction holds a lock; letting others through, then trying again\n", migrationName(p.Migration))
				return
			}
			fmt.Fprintf(cliOut, "  %s: %v\n", migrationName(p.Migration), p.Took.Round(time.Millisecond))
		},
	})
	if err != nil {
		return 0, err
	}
	if err := st.Close(); err != nil {
		return 0, err
	}
	fmt.Fprintf(cliOut, "schema %d, in %v\n", now.Newest, time.Since(start).Round(time.Millisecond))
	return 0, nil
}

func migrationName(m store.Migration) string {
	name := fmt.Sprintf("migration %d (%s", m.Version, strings.Join(m.Tables, ", "))
	if m.Concurrently {
		name += "; indexes"
	}
	return name + ")"
}

// hasPassword is whether a DSN shows a password to whoever lists processes. One
// that can't be read may have one.
func hasPassword(dsn string) bool {
	if !strings.HasPrefix(dsn, "postgres://") && !strings.HasPrefix(dsn, "postgresql://") {
		return false
	}
	u, err := url.Parse(dsn)
	if err != nil {
		return true
	}
	_, set := u.User.Password()
	return set || u.Query().Has("password")
}
