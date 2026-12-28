package snapshot

import (
	"bytes"
	"io"
	"math/rand"
	"os"
	"path/filepath"
	"testing"
)

func TestOpenPart(t *testing.T) {
	f := newFakeS3(t)
	dir := t.TempDir()
	disk := sparseFile(t, dir, "rootfs", 3<<20+100, map[int64]int64{0: 1, 3: 2, 9: 3, 20: 4, 48: 5})
	want, err := os.ReadFile(disk)
	if err != nil {
		t.Fatal(err)
	}
	const prefix = "snapshots/a/"
	s3, m := newBlockS3(t, f), newManifest()
	putFile(t, s3, m, prefix, "rootfs", disk, BlockOptions{})
	d, err := NewDisk(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Put(t.Context(), prefix+"rootfs", bytes.NewReader(want)); err != nil {
		t.Fatal(err)
	}
	rng := rand.New(rand.NewSource(1))
	for key, s := range map[string]SnapshotStore{m.Part("rootfs"): s3, prefix + "rootfs": d} {
		p, err := OpenPart(t.Context(), s, key)
		if err != nil {
			t.Fatal(err)
		}
		if p.Size() != int64(len(want)) {
			t.Errorf("%s: size %d", key, p.Size())
		}
		for range 300 {
			off := rng.Int63n(int64(len(want)))
			b := make([]byte, 1+rng.Intn(3*testBlock))
			n, err := p.ReadAt(b, off)
			if end := min(off+int64(len(b)), int64(len(want))); int64(n) != end-off || !bytes.Equal(b[:n], want[off:end]) || n < len(b) && err != io.EOF || n == len(b) && err != nil {
				t.Fatalf("%s: %d bytes at %d: %d, %v", key, len(b), off, n, err)
			}
		}
		if n, err := p.ReadAt(make([]byte, 1), int64(len(want))); n != 0 || err != io.EOF {
			t.Errorf("%s: past the end: %d, %v", key, n, err)
		}
		p.Close()
	}
	// Nothing was downloaded whole.
	if n := countFiles(t, s3.Config.CacheDir); n != 0 {
		t.Errorf("%d files in the cache", n)
	}
	if _, err := OpenPart(t.Context(), s3, prefix+"none.blocks"); err == nil {
		t.Error("opened a part that is not there")
	}
}

func TestStoredSize(t *testing.T) {
	d, err := NewDisk(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	sparse := sparseFile(t, t.TempDir(), "x", 64<<20, map[int64]int64{0: 1})
	fh, err := os.Open(sparse)
	if err != nil {
		t.Fatal(err)
	}
	defer fh.Close()
	if _, err := d.Put(t.Context(), NamedPrefix("a")+"rootfs", fh); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Put(t.Context(), NamedPrefix("ab")+"rootfs", bytes.NewReader(make([]byte, 100))); err != nil {
		t.Fatal(err)
	}
	if n, err := StoredSize(t.Context(), d, NamedPrefix("a")); err != nil || n < testBlock || n > 1<<20 {
		t.Errorf("a file of 64 MiB with a hole takes %d, %v", n, err)
	}
	if _, err := os.Stat(filepath.Join(d.Dir, "snapshots", "a", "rootfs")); err != nil {
		t.Error(err)
	}
}
