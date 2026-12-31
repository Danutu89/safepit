package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// keptBackups is how many copies of a database stay: the one before the last
// migration, and the one before that.
const keptBackups = 2

// backupSQLite copies the database at path, whose schema is version, into a
// file beside it that only its owner can read, and deletes older copies. It is
// for a write transaction that has not written yet.
func backupSQLite(ctx context.Context, path string, version int) (to string, err error) {
	defer func() {
		if err != nil {
			err = fmt.Errorf("store: the backup before the migration failed, nothing was changed (`sp migrate --no-backup` goes on without one): %w", err)
		}
	}()
	if path, err = filepath.EvalSymlinks(path); err != nil {
		return "", err
	}
	// Not query_only, which refuses to write the copy as well.
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)")
	if err != nil {
		return "", err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	var size uint64
	if err := db.QueryRowContext(ctx, "SELECT (page_count - freelist_count) * page_size FROM pragma_page_count, pragma_freelist_count, pragma_page_size").Scan(&size); err != nil {
		return "", err
	}
	free, err := freeDisk(filepath.Dir(path))
	if err != nil {
		return "", err
	}
	// The migration itself needs some room too.
	if need := size + size/10 + 16<<20; free < need {
		return "", fmt.Errorf("it needs %d MiB of disk in %s, and %d MiB are free", need>>20+1, filepath.Dir(path), free>>20)
	}
	// A half-written copy never has the name of a whole one. Left by a crash, it
	// goes with the next.
	part := path + ".backup.part"
	if err := os.Remove(part); err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	defer os.Remove(part)
	f, err := os.OpenFile(part, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", err
	}
	defer f.Close()
	if _, err := db.ExecContext(ctx, "VACUUM INTO ?", part); err != nil {
		return "", err
	}
	if err := f.Sync(); err != nil { // SQLite leaves that to others
		return "", err
	}
	to = fmt.Sprintf("%s.schema-%d.%s.bak", path, version, time.Now().UTC().Format("20060102T150405Z"))
	if err := os.Rename(part, to); err != nil {
		return "", err
	}
	return to, pruneBackups(path)
}

var backupName = regexp.MustCompile(`^\.schema-\d+\.(\d{8}T\d{6}Z)\.bak$`)

// pruneBackups deletes all but the last copies of the database at path. Only
// the names that backupSQLite gives count.
func pruneBackups(path string) error {
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		return err
	}
	type backup struct{ name, at string }
	var all []backup
	for _, e := range entries {
		end, ok := strings.CutPrefix(e.Name(), filepath.Base(path))
		if m := backupName.FindStringSubmatch(end); ok && m != nil && e.Type().IsRegular() {
			all = append(all, backup{e.Name(), m[1]})
		}
	}
	slices.SortFunc(all, func(a, b backup) int { return strings.Compare(b.at, a.at) })
	for _, b := range all[min(keptBackups, len(all)):] {
		if err := os.Remove(filepath.Join(filepath.Dir(path), b.name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}
