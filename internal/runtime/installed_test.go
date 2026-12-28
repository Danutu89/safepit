package runtime

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestInstalledTemplates(t *testing.T) {
	dir := t.TempDir()
	put := func(name string, isDir bool) {
		t.Helper()
		path := filepath.Join(dir, name)
		if isDir {
			if err := os.MkdirAll(path, 0o755); err != nil {
				t.Fatal(err)
			}
			return
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	put("vm/rootfs.ext4", false)
	put("container/rootfs", true)
	put("both/rootfs.ext4", false)
	put("both/rootfs", true)
	put("empty", true)
	put("file", false)
	fc, err := (&Firecracker{TemplatesDir: dir}).Templates()
	if err != nil || !slices.Equal(fc, []string{"both", "vm"}) {
		t.Errorf("firecracker: %v %v", fc, err)
	}
	gv, err := (&GVisor{TemplatesDir: dir}).Templates()
	if err != nil || !slices.Equal(gv, []string{"both", "container"}) {
		t.Errorf("gvisor: %v %v", gv, err)
	}
	none, err := (&GVisor{TemplatesDir: filepath.Join(dir, "nope")}).Templates()
	if err != nil || none == nil || len(none) != 0 {
		t.Errorf("no directory yet: %#v %v", none, err)
	}
}
