package store

import (
	"os"
	"path/filepath"
	"testing"
)

// A directory given for the database is refused and stays as it was: made
// private like a file, nobody but root could go into it any more.
func TestOpenSQLiteOnADirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	link := dir + "-link"
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{dir, link} {
		if s, err := OpenSQLite(path); err == nil {
			s.Close()
			t.Errorf("%s was opened as a database", path)
		}
		if fi, err := os.Stat(dir); err != nil || fi.Mode().Perm() != 0o755 {
			t.Fatalf("the directory has mode %v, %v; want 0755", fi.Mode(), err)
		}
	}
}
