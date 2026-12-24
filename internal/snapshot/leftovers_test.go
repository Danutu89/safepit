package snapshot

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func writeOld(t *testing.T, path string, age time.Duration) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("private memory"), 0o600); err != nil {
		t.Fatal(err)
	}
	at := time.Now().Add(-age)
	if err := os.Chtimes(path, at, at); err != nil {
		t.Fatal(err)
	}
}

// A new process knows nothing of the files its predecessor cached, whole or
// half downloaded, so they would never be used, counted or removed.
func TestOpenEmptiesTheS3Cache(t *testing.T) {
	data, disk := t.TempDir(), t.TempDir()
	cache := filepath.Join(data, "snapshot-cache")
	// The operator may have put the cache on another disk.
	if err := os.Symlink(disk, cache); err != nil {
		t.Fatal(err)
	}
	writeOld(t, filepath.Join(cache, "sandboxes", "sb1", "hibernate", "mem"), 0)
	writeOld(t, filepath.Join(cache, "sandboxes", "sb2", "fork", ".dl-123"), 0)
	keep := filepath.Join(data, "node-token")
	writeOld(t, keep, 0)
	if _, err := Open("s3://bucket/pre", data); err != nil {
		t.Fatal(err)
	}
	left, err := os.ReadDir(cache)
	if err != nil || len(left) != 0 {
		t.Errorf("left in the cache: %v (%v)", left, err)
	}
	if fi, err := os.Lstat(cache); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Errorf("the link to the cache's disk is gone: %v", err)
	}
	if _, err := os.Stat(keep); err != nil {
		t.Error(err)
	}
}

func TestOpenRemovesStaleHalfWrittenBlobs(t *testing.T) {
	dir := t.TempDir()
	stale := filepath.Join(dir, "sandboxes", "sb1", "fork", ".put-1")
	writing := filepath.Join(dir, "sandboxes", "sb2", "fork", ".put-2")
	blob := filepath.Join(dir, "sandboxes", "sb3", "fork", "mem")
	writeOld(t, stale, 48*time.Hour)
	writeOld(t, writing, time.Hour)
	writeOld(t, blob, 1000*time.Hour)
	if _, err := Open("disk:"+dir, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "sandboxes", "sb1")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a stale half-written blob is still there: %v", err)
	}
	for _, p := range []string{writing, blob} {
		if _, err := os.Stat(p); err != nil {
			t.Error(err)
		}
	}
}
