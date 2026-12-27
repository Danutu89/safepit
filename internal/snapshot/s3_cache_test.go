package snapshot

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// Without cache_max_bytes the cache gets a share of its disk; a value from the
// operator stays as it is, and 0 still means no limit.
func TestOpenCacheLimit(t *testing.T) {
	dir := t.TempDir()
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		t.Fatal(err)
	}
	total := int64(st.Blocks) * int64(st.Bsize)
	for _, tc := range []struct {
		query string
		want  int64
	}{
		{"", total / 10},
		{"&cache_max_bytes=1024", 1024},
		{"&cache_max_bytes=0", 0},
	} {
		s, err := Open("s3://b/p?region=eu-central-1"+tc.query, dir)
		if err != nil {
			t.Fatal(err)
		}
		if got := s.(*S3).Config.CacheMaxBytes; got != tc.want {
			t.Errorf("%q: limit %d, want %d (disk %d)", tc.query, got, tc.want, total)
		}
	}
}

// The memory and the disk of a sandbox are mostly holes: the cache counts what
// they take on the disk, not their size.
func TestCacheCountsWhatFilesOccupy(t *testing.T) {
	f := newFakeS3(t)
	s := newBlockS3(t, f)
	dir := t.TempDir()
	m := newManifest()
	for i, prefix := range []string{"sandboxes/a/hibernate/", "sandboxes/b/hibernate/", "sandboxes/c/hibernate/"} {
		p := sparseFile(t, dir, "rootfs.ext4", 1<<30, map[int64]int64{0: int64(10 + i), 9: int64(20 + i)})
		fi, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Sys().(*syscall.Stat_t).Blocks*512 > 1<<29 {
			t.Skip("this file system keeps no holes")
		}
		putFile(t, s, m, prefix, "rootfs", p, BlockOptions{})
	}
	cache := newBlockS3(t, f)
	cached := func(id string) string {
		return filepath.Join(cache.Config.CacheDir, "sandboxes", id, "hibernate", "rootfs.blocks")
	}
	exists := func(id string) bool {
		_, err := os.Stat(cached(id))
		return err == nil
	}
	for i, id := range []string{"a", "b", "c"} {
		if _, err := cache.LocalPath("sandboxes/" + id + "/hibernate/rootfs.blocks"); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			fi, err := os.Stat(cached(id))
			if err != nil {
				t.Fatal(err)
			}
			// Room for two such files, not three. How much one takes depends on
			// the file system: APFS keeps no holes under 16 MiB.
			cache.Config.CacheMaxBytes = fi.Sys().(*syscall.Stat_t).Blocks * 512 * 5 / 2
		}
		if i == 1 && !exists("a") {
			t.Fatal("two files did not fit in the space of two and a half: the cache counted their holes")
		}
	}
	if exists("a") || !exists("b") || !exists("c") {
		t.Errorf("a=%v b=%v c=%v, want the oldest gone and the other two", exists("a"), exists("b"), exists("c"))
	}
}
