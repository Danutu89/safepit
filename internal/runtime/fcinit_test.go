package runtime

import (
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/ext4"
	"github.com/Danutu89/safepit/internal/snapshot"
)

// makeImage puts an ext4 image with these files at path. A file with "-> " is a
// link, and one with "x " may be run.
func makeImage(t *testing.T, path string, files map[string]string) {
	t.Helper()
	mkfs, err := exec.LookPath("mkfs.ext4")
	if err != nil {
		t.Skip("no mkfs.ext4")
	}
	tree := t.TempDir()
	for name, text := range files {
		p := filepath.Join(tree, name)
		err := os.MkdirAll(filepath.Dir(p), 0o755)
		if to, ok := strings.CutPrefix(text, "-> "); ok {
			err = errors.Join(err, os.Symlink(to, p))
		} else if text, ok := strings.CutPrefix(text, "x "); ok {
			err = errors.Join(err, os.WriteFile(p, []byte(text), 0o755))
		} else {
			err = errors.Join(err, os.WriteFile(p, []byte(text), 0o644))
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	// Another file each time, as when a template is replaced.
	tmp := path + ".new"
	if err := errors.Join(os.WriteFile(tmp, nil, 0o600), os.Truncate(tmp, 16<<20)); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(mkfs, "-q", "-F", "-d", tree, tmp).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
}

// bootedWith are the boot arguments of the only VM that booted since the last call.
func bootedWith(t *testing.T, ctl *fakeVMMCtl) string {
	t.Helper()
	var boots []fcBootSource
	for _, c := range ctl.takeCalls() {
		if c.Path != "/boot-source" {
			continue
		}
		var b fcBootSource
		if err := json.Unmarshal([]byte(c.Body), &b); err != nil {
			t.Fatal(err)
		}
		boots = append(boots, b)
	}
	if len(boots) != 1 {
		t.Fatalf("%d boots", len(boots))
	}
	return boots[0].BootArgs
}

func TestImageInit(t *testing.T) {
	for name, tc := range map[string]struct {
		files map[string]string
		want  string
	}{
		"with the init":           {map[string]string{"sbin/guest-agent": "x agent", "sbin/safepit-init": "x init"}, guestInitPath},
		"with sbin in usr":        {map[string]string{"sbin": "-> usr/sbin", "usr/sbin/safepit-init": "x init"}, guestInitPath},
		"of before":               {map[string]string{"sbin/guest-agent": "x agent"}, guestAgentPath},
		"with one that can't run": {map[string]string{"sbin/safepit-init": "init"}, guestAgentPath},
		"with a directory":        {map[string]string{"sbin/safepit-init/x": "init"}, guestAgentPath},
		"with a link to nothing":  {map[string]string{"sbin/safepit-init": "-> none"}, guestAgentPath},
	} {
		t.Run(name, func(t *testing.T) {
			img := filepath.Join(t.TempDir(), "rootfs.ext4")
			makeImage(t, img, tc.files)
			var c fcInits
			if got := c.of(img); got != tc.want {
				t.Errorf("template: %s, want %s", got, tc.want)
			}
			if got, err := diskInit(img); err != nil || got != tc.want {
				t.Errorf("disk: %s, %v, want %s", got, err, tc.want)
			}
		})
	}
	img := filepath.Join(t.TempDir(), "rootfs.ext4")
	if _, err := diskInit(img); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a disk that is not there: %v", err)
	}
	var c fcInits
	if got := c.of(img); got != guestAgentPath {
		t.Errorf("a template that is not there: %s", got)
	}
	if err := os.WriteFile(img, []byte("no file system"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := diskInit(img); err != nil || got != guestAgentPath {
		t.Errorf("a disk that can't be read: %s, %v", got, err)
	}
}

// The image is read once, and again when it is another file or has another time.
func TestTemplateInitIsRemembered(t *testing.T) {
	img := filepath.Join(t.TempDir(), "rootfs.ext4")
	makeImage(t, img, map[string]string{"sbin/safepit-init": "x init"})
	var c fcInits
	if got := c.of(img); got != guestInitPath {
		t.Fatal(got)
	}
	st, err := os.Stat(img)
	if err != nil {
		t.Fatal(err)
	}
	// The same size, time and inode: what is in it now is not looked at.
	fh, err := os.OpenFile(img, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = fh.WriteAt(make([]byte, 4096), 0)
	if err := errors.Join(err, fh.Close(), os.Chtimes(img, st.ModTime(), st.ModTime())); err != nil {
		t.Fatal(err)
	}
	if got := c.of(img); got != guestInitPath {
		t.Errorf("it was read again: %s", got)
	}
	later := st.ModTime().Add(time.Second)
	if err := os.Chtimes(img, later, later); err != nil {
		t.Fatal(err)
	}
	if got := c.of(img); got != guestAgentPath {
		t.Errorf("with another time: %s", got)
	}
	makeImage(t, img, map[string]string{"sbin/safepit-init": "x init"})
	if err := os.Chtimes(img, later, later); err != nil {
		t.Fatal(err)
	}
	if got := c.of(img); got != guestInitPath {
		t.Errorf("another file with the same size and time: %s", got)
	}
}

// A VM starts with the init that its own disk has, and a template that gets one
// needs another snapshot.
func TestFirecrackerBootsTheInitOfTheDisk(t *testing.T) {
	f, ctl := fakeFirecracker(t)
	f.Binary = f.KernelPath // any file: the name of a snapshot has its size and time
	old := map[string]string{"sbin/guest-agent": "x agent"}
	with := map[string]string{"sbin/guest-agent": "x agent", "sbin/safepit-init": "x init"}
	keys := map[string]bool{}
	for id, tc := range map[string]struct {
		files map[string]string
		want  string
	}{"old": {old, " init=/sbin/guest-agent "}, "new": {with, " init=/sbin/safepit-init "}} {
		makeImage(t, f.templateRootfs(Spec{}), tc.files)
		if _, err := f.Create(t.Context(), Spec{ID: id, VCPUs: 1, MemoryMiB: 256, DiskMiB: 64}); err != nil {
			t.Fatal(err)
		}
		if got := bootedWith(t, ctl); !strings.Contains(got, tc.want) {
			t.Errorf("%s: %q", id, got)
		}
		key, err := f.warmKey(Spec{})
		if err != nil {
			t.Fatal(err)
		}
		keys[key] = true
		if err := f.Destroy(t.Context(), id); err != nil {
			t.Fatal(err)
		}
	}
	if len(keys) != 2 {
		t.Errorf("snapshots: %v", keys)
	}

	// A snapshot of the disk made before the template had an init.
	makeImage(t, f.templateRootfs(Spec{}), with)
	disk := filepath.Join(t.TempDir(), "disk")
	makeImage(t, disk, old)
	d := diskStore(t)
	fh, err := os.Open(disk)
	if err != nil {
		t.Fatal(err)
	}
	defer fh.Close()
	m := &snapshot.Manifest{Runtime: f.Name(), Template: "base", RootOnly: true}
	if _, err := snapshot.PutFile(t.Context(), d, m, "snapshots/old/", "rootfs", fh, snapshot.BlockOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.bootFrom(t.Context(), Spec{ID: "saved", VCPUs: 1, MemoryMiB: 256, DiskMiB: 64}, d, m); err != nil {
		t.Fatal(err)
	}
	if got := bootedWith(t, ctl); !strings.Contains(got, " init=/sbin/guest-agent ") {
		t.Errorf("an old disk under a new template: %q", got)
	}
}

// An image that becomes a disk gets the init of the template too, and no group of
// its file system is left for the kernel of the sandbox to fill with zeros.
func TestFirecrackerSaveTreeWithInit(t *testing.T) {
	f, _ := fakeFirecracker(t)
	makeImage(t, f.templateRootfs(Spec{}), map[string]string{"sbin/guest-agent": "x agent", "sbin/safepit-init": "x init"})
	bin := t.TempDir()
	real, err := exec.LookPath("mkfs.ext4")
	if err != nil {
		t.Fatal(err)
	}
	kept, said := filepath.Join(bin, "kept.ext4"), filepath.Join(bin, "args")
	script := "#!/bin/sh\necho \"$*\" > '" + said + "'\n'" + real + "' \"$@\" || exit\nfor img; do :; done\ncp \"$img\" '" + kept + "'\n"
	if err := os.WriteFile(filepath.Join(bin, "mkfs.ext4"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	dir := filepath.Join(t.TempDir(), "tree")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := f.SaveTree(t.Context(), dir, Spec{DiskMiB: 200}, diskStore(t), "snapshots/t/"); err != nil {
		t.Fatal(err)
	}
	if got, err := diskInit(kept); err != nil || got != guestInitPath {
		t.Errorf("init %s, %v", got, err)
	}
	fh, err := os.Open(kept)
	if err != nil {
		t.Fatal(err)
	}
	defer fh.Close()
	st, err := fh.Stat()
	if err != nil {
		t.Fatal(err)
	}
	img, err := ext4.Open(fh, st.Size())
	if err != nil {
		t.Fatal(err)
	}
	r, err := img.Open(guestInitPath)
	if err != nil {
		t.Fatal(err)
	}
	if b, err := io.ReadAll(r); err != nil || string(b) != "init" {
		t.Errorf("%q, %v", b, err)
	}
	if b, err := os.ReadFile(said); err != nil || !strings.Contains(string(b), " -E lazy_itable_init=0,lazy_journal_init=0 ") {
		t.Errorf("mkfs.ext4 %s, %v", b, err)
	}
	dump, err := exec.LookPath("dumpe2fs")
	if err != nil {
		t.Skip("no dumpe2fs")
	}
	out, err := exec.Command(dump, kept).Output()
	if err != nil {
		t.Fatal(err)
	}
	if groups, zeroed := strings.Count(string(out), ": (Blocks "), strings.Count(string(out), "ITABLE_ZEROED"); groups == 0 || zeroed != groups {
		t.Errorf("%d of %d groups are ready", zeroed, groups)
	}
}
