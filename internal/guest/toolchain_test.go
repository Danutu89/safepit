package guest

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestMountToolchain(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "opt", "tools")
	var tried []string
	mount := func(refuse ...string) func(dev, dir, data string) error {
		tried = nil
		return func(_, at, data string) error {
			if st, err := os.Stat(at); at != dir || err != nil || !st.IsDir() {
				t.Fatalf("mounts on %s: %v", at, err)
			}
			tried = append(tried, data)
			if slices.Contains(refuse, data) {
				return errors.New("invalid argument")
			}
			return nil
		}
	}
	// Most sandboxes have no such device, and get no directory.
	if err := mountToolchain(filepath.Join(t.TempDir(), "pmem0"), dir, mount()); err != nil || tried != nil {
		t.Fatalf("%v, tried %q", err, tried)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("there is a directory: %v", err)
	}
	dev := filepath.Join(t.TempDir(), "pmem0")
	if err := os.WriteFile(dev, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := mountToolchain(dev, dir, mount()); err != nil || !slices.Equal(tried, []string{"noload,dax"}) {
		t.Fatalf("%v, tried %q", err, tried)
	}
	if err := mountToolchain(dev, dir, mount("noload,dax")); err == nil || !strings.HasPrefix(err.Error(), "mounted without DAX") || !slices.Equal(tried, []string{"noload,dax", "noload"}) {
		t.Fatalf("a kernel without DAX: %v, tried %q", err, tried)
	}
	if err := mountToolchain(dev, dir, mount("noload,dax", "noload")); err == nil || strings.Contains(err.Error(), "without DAX") || !strings.Contains(err.Error(), "invalid argument") {
		t.Fatalf("no file system: %v", err)
	}
}
