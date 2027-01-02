package runtime

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/Danutu89/safepit/internal/guest"
)

// TestGVisorTmpOnDisk: when runsc starts a container, the /tmp of its root is
// not empty. runsc would mount a tmpfs of the sandbox's memory on it otherwise.
func TestGVisorTmpOnDisk(t *testing.T) {
	for name, tc := range map[string]struct {
		prepare func(t *testing.T, root string)
		at      string // where the directory is, in root
	}{
		"an empty /tmp": {prepare: func(t *testing.T, root string) { mkdirs(t, filepath.Join(root, "tmp"), 0o777|fs.ModeSticky) }, at: "tmp"},
		"no /tmp":       {prepare: func(*testing.T, string) {}, at: "tmp"},
		"it is there already": {prepare: func(t *testing.T, root string) {
			mkdirs(t, filepath.Join(root, "tmp", guest.TmpKeep), 0o777|fs.ModeSticky)
		}, at: "tmp"},
		// The link counts from the template's root, as it will in the sandbox.
		"/tmp is a link out of it": {prepare: func(t *testing.T, root string) {
			mkdirs(t, filepath.Join(root, "var", "tmp"), 0o777|fs.ModeSticky)
			if err := os.Symlink("/../../../var/tmp", filepath.Join(root, "tmp")); err != nil {
				t.Fatal(err)
			}
		}, at: "var/tmp"},
	} {
		t.Run(name, func(t *testing.T) {
			base := shortTempDir(t, "spgvt-")
			root := filepath.Join(base, "templates", "base", "rootfs")
			mkdirs(t, root, 0o755)
			tc.prepare(t, root)
			var atStart error
			g := &GVisor{Runsc: "/usr/bin/runsc", DataDir: filepath.Join(base, "containers"), TemplatesDir: filepath.Join(base, "templates"),
				Run: func(ctx context.Context, args ...string) error {
					if len(args) > 3 && args[3] == "create" {
						atStart = isKeptTmp(filepath.Join(root, tc.at, guest.TmpKeep))
					}
					startFakeAgent(t, args)
					return nil
				}}
			defer g.Close()
			if _, err := g.Create(t.Context(), Spec{ID: "sb1", Template: "base", MemoryMiB: 256}); err != nil {
				t.Fatal(err)
			}
			if atStart != nil {
				t.Fatalf("when runsc created the container: %v", atStart)
			}
			if name == "/tmp is a link out of it" {
				if fi, err := os.Lstat(filepath.Join(root, "tmp")); err != nil || fi.Mode()&fs.ModeSymlink == 0 {
					t.Errorf("the link is gone: %v %v", fi, err)
				}
				if _, err := os.Lstat(filepath.Join(base, "var")); err == nil {
					t.Error("the link led it out of the template")
				}
			}
		})
	}
}

// TestGVisorTmpOnDiskWithoutTemplate: a sandbox of an image has all its files in
// the writable layer, over an empty directory of its own; that one has it.
func TestGVisorTmpOnDiskWithoutTemplate(t *testing.T) {
	base := shortTempDir(t, "spgvt-")
	mkdirs(t, filepath.Join(base, "templates"), 0o755)
	var atStart error
	g := &GVisor{Runsc: "/usr/bin/runsc", DataDir: filepath.Join(base, "containers"), TemplatesDir: filepath.Join(base, "templates"),
		Run: func(ctx context.Context, args ...string) error {
			if len(args) > 3 && args[3] == "create" {
				atStart = isKeptTmp(filepath.Join(base, "containers", "sb1", "rootfs", "tmp", guest.TmpKeep))
			}
			startFakeAgent(t, args)
			return nil
		}}
	defer g.Close()
	if _, err := g.Create(t.Context(), Spec{ID: "sb1", NoTemplate: true, MemoryMiB: 256}); err != nil {
		t.Fatal(err)
	}
	if atStart != nil {
		t.Fatalf("when runsc created the container: %v", atStart)
	}
}

func isKeptTmp(p string) error {
	fi, err := os.Lstat(p)
	if err != nil {
		return err
	}
	if fi.Mode() != fs.ModeDir|fs.ModeSticky|0o777 {
		return &fs.PathError{Op: "mode " + fi.Mode().String(), Path: p, Err: fs.ErrInvalid}
	}
	return nil
}

func mkdirs(t *testing.T, p string, mode fs.FileMode) {
	t.Helper()
	if err := os.MkdirAll(p, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil {
		t.Fatal(err)
	}
}
