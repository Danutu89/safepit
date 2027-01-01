package guest

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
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

// TestEmptyTmpKeeps: in a gVisor sandbox /tmp keeps TmpKeep, empty, whatever a
// snapshot's files had there; without it runsc would put /tmp in memory.
func TestEmptyTmpKeeps(t *testing.T) {
	for name, prepare := range map[string]func(dir string) error{
		"missing": func(string) error { return nil },
		"with files": func(dir string) error {
			if err := os.MkdirAll(filepath.Join(dir, TmpKeep, "a"), 0o700); err != nil {
				return err
			}
			return errors.Join(os.WriteFile(filepath.Join(dir, TmpKeep, "X0"), nil, 0o600), os.WriteFile(filepath.Join(dir, "f"), nil, 0o600))
		},
		"a file": func(dir string) error {
			if err := os.MkdirAll(dir, 0o700); err != nil {
				return err
			}
			return os.WriteFile(filepath.Join(dir, TmpKeep), nil, 0o600)
		},
		"a link": func(dir string) error {
			other := dir + "-other"
			if err := errors.Join(os.MkdirAll(dir, 0o700), os.Mkdir(other, 0o700), os.WriteFile(filepath.Join(other, "keep"), nil, 0o600)); err != nil {
				return err
			}
			return os.Symlink(other, filepath.Join(dir, TmpKeep))
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "tmp")
			if err := prepare(dir); err != nil {
				t.Fatal(err)
			}
			if err := emptyTmp(dir, TmpKeep); err != nil {
				t.Fatal(err)
			}
			for _, d := range []string{dir, filepath.Join(dir, TmpKeep)} {
				fi, err := os.Lstat(d)
				if err != nil || fi.Mode() != os.ModeDir|os.ModeSticky|0o777 {
					t.Fatalf("%s: mode %v (%v)", d, fi.Mode(), err)
				}
			}
			if left, err := os.ReadDir(dir); err != nil || len(left) != 1 || left[0].Name() != TmpKeep {
				t.Fatalf("left %v (%v)", left, err)
			}
			if left, err := os.ReadDir(filepath.Join(dir, TmpKeep)); err != nil || len(left) > 0 {
				t.Fatalf("left in %s: %v (%v)", TmpKeep, left, err)
			}
			if name == "a link" {
				if _, err := os.Stat(filepath.Join(dir+"-other", "keep")); err != nil {
					t.Fatal("it emptied what the link points to")
				}
			}
		})
	}
}

// The init starts the agent again with its own flags, and only one that says
// it is the child: otherwise it would be an init as well.
func TestChildArgs(t *testing.T) {
	in := []string{"--init", "-init", "--init=true", "-init=1", "--init-child", "-init-child=false", "--initial", "--root=/", "--vsock"}
	if got, want := childArgs(in), []string{"--initial", "--root=/", "--vsock", "--init-child"}; !slices.Equal(got, want) {
		t.Errorf("%q, want %q", got, want)
	}
	if got := childArgs(nil); !slices.Equal(got, []string{"--init-child"}) {
		t.Errorf("without flags: %q", got)
	}
}
