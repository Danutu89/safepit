package guest

import (
	"log/slog"
	"os"
	"path/filepath"
	"testing"
)

func TestEmptyTmp(t *testing.T) {
	for name, prepare := range map[string]func(dir string) error{
		"missing": func(string) error { return nil },
		"with files": func(dir string) error {
			if err := os.MkdirAll(filepath.Join(dir, "a", "b"), 0o700); err != nil {
				return err
			}
			return os.WriteFile(filepath.Join(dir, ".X1-lock"), []byte("1"), 0o600)
		},
		"a link": func(dir string) error {
			other := dir + "-other"
			if err := os.Mkdir(other, 0o700); err != nil {
				return err
			}
			if err := os.WriteFile(filepath.Join(other, "keep"), nil, 0o600); err != nil {
				return err
			}
			return os.Symlink(other, dir)
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "tmp")
			if err := prepare(dir); err != nil {
				t.Fatal(err)
			}
			if err := emptyTmp(dir); err != nil {
				t.Fatal(err)
			}
			fi, err := os.Lstat(dir)
			if err != nil || fi.Mode() != os.ModeDir|os.ModeSticky|0o777 {
				t.Fatalf("mode %v (%v)", fi.Mode(), err)
			}
			if left, err := os.ReadDir(dir); err != nil || len(left) > 0 {
				t.Fatalf("left %v (%v)", left, err)
			}
			if name == "a link" {
				if _, err := os.Stat(filepath.Join(dir+"-other", "keep")); err != nil {
					t.Fatal("it emptied what the link points to")
				}
			}
		})
	}
}

func TestPreventThrashing(t *testing.T) {
	dir := t.TempDir()
	preventThrashing(slog.New(slog.DiscardHandler), dir)
	for name, want := range map[string]string{"min_ttl_ms": "1000", "enabled": "y"} {
		_ = os.Chmod(filepath.Join(dir, name), 0o600)
		if b, err := os.ReadFile(filepath.Join(dir, name)); err != nil || string(b) != want {
			t.Errorf("%s: %q (%v)", name, b, err)
		}
	}
	preventThrashing(slog.New(slog.DiscardHandler), filepath.Join(dir, "missing")) // an older kernel
}
