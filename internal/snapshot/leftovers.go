package snapshot

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// staleAfter is how long a blob being written goes without growing before it
// is taken for one whose process is gone. Another node may be writing to the
// same directory, so a recent one is left alone.
const staleAfter = 24 * time.Hour

// emptyDir removes what is in dir, but not dir, which may be a link to
// another disk. A missing one is empty.
func emptyDir(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	for _, e := range entries {
		if err := os.RemoveAll(filepath.Join(dir, e.Name())); err != nil {
			return err
		}
	}
	return nil
}

// removeStale removes the half-written blobs that a crash left in d.
func (d *Disk) removeStale() {
	filepath.WalkDir(d.Dir, func(p string, e fs.DirEntry, err error) error {
		if err != nil || !e.Type().IsRegular() || !strings.HasPrefix(e.Name(), putTmp) {
			return nil
		}
		if fi, err := e.Info(); err == nil && time.Since(fi.ModTime()) > staleAfter && os.Remove(p) == nil {
			pruneEmptyDirs(filepath.Dir(p), d.Dir)
		}
		return nil
	})
}
