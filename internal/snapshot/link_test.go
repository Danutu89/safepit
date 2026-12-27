package snapshot

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Link gives the store a file without copying it: the blob is that file.
func TestDiskLinkTakesTheFileItself(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	d, err := NewDisk(filepath.Join(root, "store"))
	if err != nil {
		t.Fatal(err)
	}
	var _ Linker = d
	src := filepath.Join(root, "rootfs.ext4")
	if err := os.WriteFile(src, []byte("disk"), 0o600); err != nil {
		t.Fatal(err)
	}
	key := "sandboxes/a/hibernate/rootfs"
	if _, err := d.Put(ctx, key, strings.NewReader("an older snapshot")); err != nil {
		t.Fatal(err)
	}
	if err := d.Link(key, src); err != nil {
		t.Fatal(err)
	}
	blob, _ := d.LocalPath(key)
	sameFile(t, blob, src)
	// Again, with the key already naming that file: as after a wake, when the
	// sandbox's disk is the blob of its last hibernation.
	if err := d.Link(key, src); err != nil {
		t.Fatal(err)
	}
	sameFile(t, blob, src)
	entries, err := os.ReadDir(filepath.Dir(blob))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("the blob's directory holds %v, want only the blob", names)
	}
	if err := d.Link("../outside", src); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "outside")); err == nil {
		t.Fatal("a key escaped the store")
	}
	if err := d.Link("sandboxes/a/missing", filepath.Join(root, "missing")); err == nil {
		t.Fatal("linked a file that does not exist")
	}
	if list, _ := d.List(ctx, "sandboxes/"); len(list) != 1 {
		t.Fatalf("list: %+v", list)
	}
}

func sameFile(t *testing.T, a, b string) {
	t.Helper()
	sa, err := os.Lstat(a)
	if err != nil {
		t.Fatal(err)
	}
	sb, err := os.Lstat(b)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(sa, sb) {
		t.Fatalf("%s is not the file %s", a, b)
	}
}
