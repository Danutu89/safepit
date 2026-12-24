package snapshot

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestDiskSyncNeedsEveryBlob(t *testing.T) {
	d, err := NewDisk(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Put(t.Context(), "sandboxes/a/hibernate/mem", strings.NewReader("m")); err != nil {
		t.Fatal(err)
	}
	if err := d.Sync(t.Context(), []string{"sandboxes/a/hibernate/mem"}); err != nil {
		t.Error(err)
	}
	if err := d.Sync(t.Context(), []string{"sandboxes/a/hibernate/mem", "sandboxes/a/hibernate/vm"}); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a missing blob: %v", err)
	}
}

// What a crash left half-written goes too, and nothing beside it or outside.
func TestDiskTrees(t *testing.T) {
	dir := t.TempDir()
	d, err := NewDisk(filepath.Join(dir, "snap"))
	if err != nil {
		t.Fatal(err)
	}
	if ids, err := d.Subtrees("sandboxes"); err != nil || len(ids) != 0 {
		t.Errorf("empty store: %v, %v", ids, err)
	}
	for _, key := range []string{"sandboxes/a/hibernate/mem", "sandboxes/ab/hibernate/mem", "templates/base/mem"} {
		if _, err := d.Put(t.Context(), key, strings.NewReader("m")); err != nil {
			t.Fatal(err)
		}
	}
	half := filepath.Join(dir, "snap", "sandboxes", "a", "hibernate", "vm.tmp-1")
	if err := os.WriteFile(half, []byte("half"), 0o600); err != nil {
		t.Fatal(err)
	}
	ids, err := d.Subtrees("sandboxes")
	slices.Sort(ids)
	if err != nil || !slices.Equal(ids, []string{"a", "ab"}) {
		t.Errorf("subtrees: %v, %v", ids, err)
	}
	if err := d.RemoveTree("sandboxes/a"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Dir(filepath.Dir(half))); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("still there: %v", err)
	}
	for _, key := range []string{"sandboxes/ab/hibernate/mem", "templates/base/mem"} {
		if _, err := d.Stat(t.Context(), key); err != nil {
			t.Errorf("%s: %v", key, err)
		}
	}
	for _, prefix := range []string{"", ".", "..", "sandboxes/../.."} {
		if err := d.RemoveTree(prefix); err == nil {
			t.Errorf("RemoveTree(%q) did not refuse", prefix)
		}
	}
	if err := d.RemoveTree("../snap"); err != nil { // <store>/snap: nothing
		t.Error(err)
	}
	if _, err := d.Stat(t.Context(), "templates/base/mem"); err != nil {
		t.Error(err)
	}
}
