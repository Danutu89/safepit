package templates

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/ext4"
)

// agentOf is the start of a Linux program for an architecture, and a text.
func agentOf(machine byte, text string) string {
	return "\x7fELF\x02\x01\x01" + strings.Repeat("\x00", 11) + string([]byte{machine, 0}) + text
}

type file struct{ name, data string }

func archiveOf(t testing.TB, files ...file) []byte {
	t.Helper()
	var b bytes.Buffer
	zw := gzip.NewWriter(&b)
	tw := tar.NewWriter(zw)
	for _, f := range files {
		h := &tar.Header{Name: f.name, Typeflag: tar.TypeReg, Mode: 0o755, Size: int64(len(f.data)), Uid: os.Getuid(), Gid: os.Getgid()}
		if to, ok := strings.CutPrefix(f.data, "-> "); ok {
			h.Typeflag, h.Linkname, h.Size, f.data = tar.TypeSymlink, to, 0, ""
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(tw, f.data); err != nil {
			t.Fatal(err)
		}
	}
	if err := errors.Join(tw.Close(), zw.Close()); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// template is a whole one, of a version.
func template(t testing.TB, v string) []byte {
	return archiveOf(t, file{"sbin", "-> usr/sbin"}, file{"usr/sbin/guest-agent", agentOf(183, v)}, file{"etc/version", v})
}

func open(t testing.TB, data string) *Dir {
	t.Helper()
	d, err := Open(data)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	d.free = func(string) (int64, error) { return 1 << 40, nil }
	// What mkfs.ext4 -d does, as far as these tests look: the tree is in it.
	d.mkfs = func(_ context.Context, args ...string) error {
		b, err := os.ReadFile(filepath.Join(args[len(args)-2], "etc", "version"))
		return errors.Join(err, os.WriteFile(args[len(args)-1], b, 0o644))
	}
	return d
}

func (d *Dir) try(t testing.TB, ctx context.Context, b []byte, change func(*Template)) (bool, error) {
	t.Helper()
	a, err := d.NewArchive()
	if err != nil {
		return false, err
	}
	if _, err := a.Write(b); err != nil {
		a.Close()
		return false, err
	}
	tpl := Template{Name: "docker", Runtime: Firecracker, Arch: "arm64", Sum: a.Sum()}
	if change != nil {
		change(&tpl)
	}
	return d.Install(ctx, a, tpl)
}

func onGVisor(t *Template) { t.Runtime = GVisor }

// versionIn is what sandboxes would start from; "" is no template.
func versionIn(d *Dir, runtime string) string {
	p := d.root("docker", runtime)
	if runtime == GVisor {
		p = filepath.Join(p, "etc", "version")
	}
	b, _ := os.ReadFile(p)
	return string(b)
}

func names(t testing.TB, dir string) []string {
	t.Helper()
	l, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range l {
		out = append(out, e.Name())
	}
	return out
}

func TestInstall(t *testing.T) {
	for _, rt := range []string{Firecracker, GVisor} {
		t.Run(rt, func(t *testing.T) {
			d := open(t, t.TempDir())
			is := func(tp *Template) { tp.Runtime = rt }
			if s, err := d.State("docker", rt); err != nil || s.Installed {
				t.Fatalf("before: %+v, %v", s, err)
			}
			var sums []string
			for _, v := range []string{"one", "two", "three"} {
				var sum string
				inUse, err := d.try(t, t.Context(), template(t, v), func(tp *Template) { is(tp); sum = tp.Sum })
				if err != nil || inUse {
					t.Fatalf("%s: %v, %v", v, inUse, err)
				}
				if got := versionIn(d, rt); got != v {
					t.Fatalf("installed %q, not %s", got, v)
				}
				if s, err := d.State("docker", rt); err != nil || !s.Installed || s.Sum != sum || s.Selfhost {
					t.Fatalf("state: %+v, %v", s, err)
				}
				sums = append(sums, sum)
			}
			if sums[0] == sums[1] {
				t.Fatal("the test installs the same thing twice")
			}
			if got := names(t, d.path); !slices.Equal(got, []string{".lock", "docker"}) {
				t.Errorf("left: %v", got)
			}
			if got := names(t, filepath.Join(d.path, "docker")); !slices.Equal(got, []string{recordName, filepath.Base(d.root("docker", rt))}) {
				t.Errorf("left: %v", got)
			}
			if st, err := os.Stat(d.root("docker", rt)); err != nil || st.Mode().Perm()&0o044 != 0o044 {
				t.Errorf("mode: %v, %v", st.Mode(), err)
			}
			// The other runtime has nothing of it.
			if s, err := d.State("docker", map[string]string{Firecracker: GVisor, GVisor: Firecracker}[rt]); err != nil || s.Installed {
				t.Errorf("the other runtime: %+v, %v", s, err)
			}
			// Files that somebody else put there are not known by their checksum.
			if err := os.RemoveAll(d.root("docker", rt)); err != nil {
				t.Fatal(err)
			}
			if rt == GVisor {
				err := os.Mkdir(d.root("docker", rt), 0o755)
				if err != nil {
					t.Fatal(err)
				}
			} else if err := os.WriteFile(d.root("docker", rt), []byte("mine"), 0o644); err != nil {
				t.Fatal(err)
			}
			if s, err := d.State("docker", rt); err != nil || !s.Installed || s.Sum != "" {
				t.Errorf("files of somebody else: %+v, %v", s, err)
			}
		})
	}
}

// Whatever goes wrong, the old template stays, and nothing else.
func TestInstallFails(t *testing.T) {
	enough := func(string) (int64, error) { return 1 << 40, nil }
	good := func(t testing.TB) []byte { return template(t, "new") }
	for name, c := range map[string]struct {
		archive func(testing.TB) []byte
		change  func(*Template)
		dir     func(*Dir)
		ended   bool
		only    string // a runtime
		want    string
	}{
		"checksum":    {archive: good, change: func(t *Template) { t.Sum = strings.Repeat("0", 64) }, want: "checksum mismatch"},
		"no checksum": {archive: good, change: func(t *Template) { t.Sum = "" }, want: "checksum mismatch"},
		"name":        {archive: good, change: func(t *Template) { t.Name = "../docker" }, want: "no template"},
		"runtime":     {archive: good, change: func(t *Template) { t.Runtime = "local" }, want: "no template"},
		"cut":         {archive: func(t testing.TB) []byte { return good(t)[:80] }, want: "can't be read"},
		"names": {archive: func(t testing.TB) []byte {
			return archiveOf(t, file{"etc/version", "new"}, file{"../docker/rootfs.ext4", "new"})
		}, want: "leads out"},
		"no agent":       {archive: func(t testing.TB) []byte { return archiveOf(t, file{"etc/version", "new"}) }, want: "not a template"},
		"agent is a dir": {archive: func(t testing.TB) []byte { return archiveOf(t, file{"sbin/guest-agent/x", "new"}) }, want: "not a template"},
		"agent leads out": {archive: func(t testing.TB) []byte {
			return archiveOf(t, file{"sbin/guest-agent", "-> /../../../../../../../../bin/sh"})
		}, want: "not a template"},
		"agent is a text":  {archive: func(t testing.TB) []byte { return archiveOf(t, file{"sbin/guest-agent", "#!/bin/sh\necho no program"}) }, want: "not a Linux program"},
		"architecture":     {archive: good, change: func(t *Template) { t.Arch = "amd64" }, want: "another architecture"},
		"agent refused":    {archive: good, change: func(t *Template) { t.Agent = func(io.Reader) error { return errors.New("another release") } }, want: "another release"},
		"stopped":          {archive: good, ended: true, want: "canceled"},
		"full at download": {archive: good, dir: func(d *Dir) { d.free = func(string) (int64, error) { return spare - 1, nil } }, want: "MiB free"},
		"full at the image": {archive: good, only: Firecracker, dir: func(d *Dir) {
			// Room for the archive, not for the image.
			d.free = func(string) (int64, error) { return spare + 100, nil }
		}, want: "MiB free"},
		"free space unknown": {archive: good, dir: func(d *Dir) { d.free = func(string) (int64, error) { return 0, errors.New("statfs") } }, want: "statfs"},
		"mkfs": {archive: good, only: Firecracker, dir: func(d *Dir) {
			d.mkfs = func(_ context.Context, args ...string) error {
				return errors.Join(os.WriteFile(args[len(args)-1], []byte("half"), 0o644), errors.New("mkfs broke"))
			}
		}, want: "mkfs broke"},
		"swap": {archive: good, only: GVisor, dir: func(d *Dir) {
			// A leftover that can't be set aside stops it before the swap.
			next := filepath.Join(d.path, "docker", nextName)
			old := filepath.Join(d.path, "docker")
			_ = os.Mkdir(next, 0o755)
			_ = os.Chmod(old, 0o555)
		}, want: "permission denied"},
	} {
		for _, rt := range []string{Firecracker, GVisor} {
			for _, first := range []bool{false, true} {
				if c.only != "" && c.only != rt || name == "swap" && (first || os.Geteuid() == 0) {
					continue
				}
				t.Run(name+"/"+rt+map[bool]string{true: "/first", false: "/again"}[first], func(t *testing.T) {
					t.Parallel()
					d := open(t, t.TempDir())
					want, left := "", []string{".lock"}
					if !first {
						if _, err := d.try(t, t.Context(), template(t, "old"), func(tp *Template) { tp.Runtime = rt }); err != nil {
							t.Fatal(err)
						}
						want, left = "old", append(left, "docker")
					}
					before, err := d.State("docker", rt)
					if err != nil {
						t.Fatal(err)
					}
					if c.dir != nil {
						c.dir(d)
					}
					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()
					if c.ended {
						cancel()
					}
					_, err = d.try(t, ctx, c.archive(t), func(tp *Template) {
						tp.Runtime = rt
						if c.change != nil {
							c.change(tp)
						}
					})
					_ = os.Chmod(filepath.Join(d.path, "docker"), 0o755)
					if err == nil || !strings.Contains(err.Error(), c.want) {
						t.Errorf("error: %v", err)
					}
					if got := versionIn(d, rt); got != want {
						t.Errorf("the template is %q, not %q", got, want)
					}
					if s, err := d.State("docker", rt); err != nil || s != before {
						t.Errorf("state: %+v, %v; before %+v", s, err, before)
					}
					if got := names(t, d.path); !slices.Equal(got, left) {
						t.Errorf("left: %v", got)
					}
					// And the next one works.
					d.free = enough
					d2 := d
					if name == "mkfs" {
						d.Close()
						d2 = open(t, d.data)
					}
					if _, err := d2.try(t, t.Context(), good(t), func(tp *Template) { tp.Runtime = rt }); err != nil || versionIn(d2, rt) != "new" {
						t.Errorf("after it: %q, %v", versionIn(d2, rt), err)
					}
				})
			}
		}
	}
}

// A create in the middle of it gets the old template or the new one, whole.
func TestNoGap(t *testing.T) {
	for _, rt := range []string{Firecracker, GVisor} {
		t.Run(rt, func(t *testing.T) {
			d := open(t, t.TempDir())
			is := func(tp *Template) { tp.Runtime = rt }
			if _, err := d.try(t, t.Context(), template(t, "v0"), is); err != nil {
				t.Fatal(err)
			}
			stop := make(chan struct{})
			var wg sync.WaitGroup
			wg.Add(1)
			var looked int
			go func() {
				defer wg.Done()
				for {
					select {
					case <-stop:
						return
					default:
					}
					st, err := os.Stat(d.root("docker", rt))
					if err != nil || st.IsDir() != (rt == GVisor) {
						t.Errorf("a create would fail: %v", err)
						return
					}
					looked++
				}
			}()
			for i := range 20 {
				if _, err := d.try(t, t.Context(), template(t, "v"+string(rune('a'+i))), is); err != nil {
					t.Fatal(err)
				}
			}
			close(stop)
			wg.Wait()
			if looked == 0 {
				t.Error("nothing looked at the template meanwhile")
			}
		})
	}
}

// bundle is what the gVisor runtime has of a sandbox.
func bundle(t testing.TB, data, id, root string) string {
	t.Helper()
	dir := filepath.Join(data, "containers", id, "bundle")
	b, err := json.Marshal(map[string]any{"root": map[string]any{"path": root, "readonly": true}})
	if err = errors.Join(err, os.MkdirAll(dir, 0o700), os.WriteFile(filepath.Join(dir, "config.json"), b, 0o600)); err != nil {
		t.Fatal(err)
	}
	return filepath.Dir(dir)
}

// The files that a gVisor sandbox runs on stay until it ends.
func TestOldTreeInUse(t *testing.T) {
	data := t.TempDir()
	d := open(t, data)
	if _, err := d.try(t, t.Context(), template(t, "one"), onGVisor); err != nil {
		t.Fatal(err)
	}
	sb := bundle(t, data, "sb1", d.root("docker", GVisor))
	bundle(t, data, "sb2", filepath.Join(data, "templates", "base", "rootfs"))
	old := func() (v []string) {
		l, _ := filepath.Glob(filepath.Join(d.path, "docker", oldPrefix+"*", "etc", "version"))
		for _, p := range l {
			b, _ := os.ReadFile(p)
			v = append(v, string(b))
		}
		return v
	}
	if inUse, err := d.try(t, t.Context(), template(t, "two"), onGVisor); err != nil || !inUse {
		t.Fatalf("in use: %v, %v", inUse, err)
	}
	if got := old(); !slices.Equal(got, []string{"one"}) || versionIn(d, GVisor) != "two" {
		t.Fatalf("old: %v, now %q", got, versionIn(d, GVisor))
	}
	// One that started since runs on the new files: it alone keeps them.
	if err := os.RemoveAll(sb); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(bundle(t, data, "sb3", d.root("docker", GVisor)), "bundle", "config.json")
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(p, later, later); err != nil {
		t.Fatal(err)
	}
	if inUse, err := d.Prune("docker"); err != nil || inUse || len(old()) != 0 {
		t.Errorf("nobody runs on them: %v, %v, %v", inUse, err, old())
	}
	// What can't be read may be a sandbox: its files stay.
	if err := os.WriteFile(p, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if inUse, err := d.try(t, t.Context(), template(t, "three"), onGVisor); err == nil || !inUse || versionIn(d, GVisor) != "three" || !slices.Equal(old(), []string{"two"}) {
		t.Errorf("a broken bundle: %v, %v, %v", inUse, err, old())
	}
}

// A process that was killed leaves nothing that stays, and no lock.
func TestAfterACrash(t *testing.T) {
	data := t.TempDir()
	d := open(t, data)
	if _, err := d.try(t, t.Context(), template(t, "one"), onGVisor); err != nil {
		t.Fatal(err)
	}
	if other, err := Open(data); err == nil || !strings.Contains(err.Error(), "another sp template command") {
		t.Fatalf("two at once: %v, %v", other, err)
	}
	d.Close()
	// Between the swap and the new name of the old directory, with a sandbox on it.
	bundle(t, data, "sb1", d.root("docker", GVisor))
	for _, p := range []string{filepath.Join(d.path, stagePrefix+"123", "tree"), filepath.Join(d.path, "docker", nextName, "etc")} {
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	d = open(t, data)
	if got := names(t, d.path); !slices.Equal(got, []string{".lock", "docker"}) {
		t.Errorf("left: %v", got)
	}
	if inUse, err := d.try(t, t.Context(), template(t, "two"), onGVisor); err != nil || !inUse || versionIn(d, GVisor) != "two" {
		t.Fatalf("after it: %v, %v", inUse, err)
	}
	if l, _ := filepath.Glob(filepath.Join(d.path, "docker", ".[no]*")); len(l) != 2 { // of the crash, and of "one"
		t.Errorf("kept: %v", l)
	}
	if err := os.RemoveAll(filepath.Join(data, "containers")); err != nil {
		t.Fatal(err)
	}
	if inUse, err := d.Prune("docker"); err != nil || inUse {
		t.Errorf("prune: %v, %v", inUse, err)
	}
	if got := names(t, filepath.Join(d.path, "docker")); !slices.Equal(got, []string{recordName, "rootfs"}) {
		t.Errorf("left: %v", got)
	}
}

// Files go to the directory of the template, never through a link.
func TestLinks(t *testing.T) {
	data, outside := t.TempDir(), t.TempDir()
	d := open(t, data)
	if err := os.Symlink(outside, filepath.Join(d.path, "docker")); err != nil {
		t.Fatal(err)
	}
	for _, rt := range []string{Firecracker, GVisor} {
		if _, err := d.try(t, t.Context(), template(t, "new"), func(tp *Template) { tp.Runtime = rt }); err == nil || !strings.Contains(err.Error(), "not a directory") {
			t.Errorf("%s: %v", rt, err)
		}
	}
	if got := names(t, outside); len(got) != 0 {
		t.Errorf("written through the link: %v", got)
	}
	if err := os.Remove(filepath.Join(d.path, "docker")); err != nil {
		t.Fatal(err)
	}
	// A root that is a link is replaced itself; what it leads to stays.
	mine := filepath.Join(outside, "mine")
	if err := errors.Join(os.Mkdir(filepath.Join(d.path, "docker"), 0o755), os.WriteFile(mine, []byte("mine"), 0o644),
		os.Symlink(mine, d.root("docker", Firecracker)), os.Symlink(outside, d.root("docker", GVisor))); err != nil {
		t.Fatal(err)
	}
	for _, rt := range []string{Firecracker, GVisor} {
		if _, err := d.try(t, t.Context(), template(t, "new"), func(tp *Template) { tp.Runtime = rt }); err != nil || versionIn(d, rt) != "new" {
			t.Errorf("%s: %q, %v", rt, versionIn(d, rt), err)
		}
	}
	if b, err := os.ReadFile(mine); string(b) != "mine" || len(names(t, outside)) != 1 {
		t.Errorf("what the links led to: %q, %v", b, err)
	}
}

func TestOpenRefuses(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing")
	if _, err := Open(missing); err == nil || !strings.Contains(err.Error(), "--data-dir") {
		t.Errorf("missing: %v", err)
	}
	if _, err := os.Stat(missing); !errors.Is(err, fs.ErrNotExist) {
		t.Error("it was made")
	}
}

func TestSelfhostState(t *testing.T) {
	data := t.TempDir()
	d := open(t, data)
	if _, err := d.try(t, t.Context(), template(t, "one"), nil); err != nil {
		t.Fatal(err)
	}
	stamp := filepath.Join(data, "selfhost", "template-docker-firecracker")
	if err := errors.Join(os.Mkdir(filepath.Dir(stamp), 0o700), os.WriteFile(stamp, []byte("abc\n"), 0o600)); err != nil {
		t.Fatal(err)
	}
	if s, err := d.State("docker", Firecracker); err != nil || !s.Selfhost {
		t.Errorf("%+v, %v", s, err)
	}
}

// The size and the arguments of the image, and one that mkfs.ext4 really makes.
func TestDiskImage(t *testing.T) {
	d := open(t, t.TempDir())
	var got []string
	var size int64
	d.mkfs = func(_ context.Context, args ...string) error {
		got = args
		st, err := os.Stat(args[len(args)-1])
		if err == nil {
			size = st.Size()
		}
		return err
	}
	for name, want := range map[string]struct {
		label string
		gib   int64
	}{"docker": {"safepit-docker", 4}, "coding-agent": {"safepit-coding-a", 8}, "other": {"safepit-other", 2}} {
		if _, err := d.try(t, t.Context(), template(t, "x"), func(tp *Template) { tp.Name = name }); err != nil {
			t.Fatal(err)
		}
		if size != want.gib<<30 || !slices.Equal(got[:len(got)-2], []string{"-q", "-F", "-L", want.label, "-d"}) {
			t.Errorf("%s: %d GiB, %q", name, size>>30, got)
		}
	}
	if err := CheckTools(Firecracker); err != nil {
		t.Skip(err)
	}
	d.mkfs = runMkfs
	if _, err := d.try(t, t.Context(), template(t, "real"), nil); err != nil {
		t.Fatal(err)
	}
	fh, err := os.Open(d.root("docker", Firecracker))
	if err != nil {
		t.Fatal(err)
	}
	defer fh.Close()
	img, err := ext4.Open(fh, 4<<30)
	if err != nil {
		t.Fatal(err)
	}
	r, err := img.Open("/sbin/guest-agent")
	if err != nil {
		t.Fatal(err)
	}
	if b, err := io.ReadAll(r); err != nil || string(b) != agentOf(183, "real") {
		t.Errorf("the agent in the image: %q, %v", b, err)
	}
	if err := runMkfs(t.Context(), "-d", filepath.Join(d.path, "missing"), filepath.Join(d.path, "missing")); err == nil || !strings.Contains(err.Error(), "mkfs.ext4 could not") {
		t.Errorf("a failure of mkfs: %v", err)
	}
}

// A disk that is really full, on request: SAFEPIT_TEST_SMALL_DISK is a directory
// on one of a few MiB, like a tmpfs.
func TestSmallDisk(t *testing.T) {
	small := os.Getenv("SAFEPIT_TEST_SMALL_DISK")
	if small == "" {
		t.Skip("SAFEPIT_TEST_SMALL_DISK is not set")
	}
	big := bytes.Repeat([]byte("0123456789abcdef"), 64<<20/16)
	for _, rt := range []string{Firecracker, GVisor} {
		data, err := os.MkdirTemp(small, "")
		if err != nil {
			t.Fatal(err)
		}
		defer os.RemoveAll(data)
		d := open(t, data) // it takes the disk for a large one
		is := func(tp *Template) { tp.Runtime = rt }
		if _, err := d.try(t, t.Context(), template(t, "old"), is); err != nil {
			t.Fatal(err)
		}
		if _, err := d.try(t, t.Context(), big, is); !errors.Is(err, syscall.ENOSPC) {
			t.Errorf("%s, while it downloads: %v", rt, err)
		}
		_, err = d.try(t, t.Context(), archiveOf(t, file{"sbin/guest-agent", agentOf(183, "new")}, file{"big", string(big)}), is)
		if !errors.Is(err, syscall.ENOSPC) {
			t.Errorf("%s, while it unpacks: %v", rt, err)
		}
		if got := names(t, d.path); versionIn(d, rt) != "old" || !slices.Equal(got, []string{".lock", "docker"}) {
			t.Errorf("%s: %q, left %v", rt, versionIn(d, rt), got)
		}
	}
}

// As root, files keep the owners that the archive has: runs in a container.
func TestOwners(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("not root")
	}
	if _, err := exec.LookPath("tar"); err != nil {
		t.Skip(err)
	}
	src := t.TempDir()
	if err := errors.Join(os.MkdirAll(filepath.Join(src, "sbin"), 0o755), os.WriteFile(filepath.Join(src, "sbin", "guest-agent"), []byte(agentOf(183, "x")), 0o755),
		os.WriteFile(filepath.Join(src, "his"), nil, 0o640), os.Chown(filepath.Join(src, "his"), 1000, 1001)); err != nil {
		t.Fatal(err)
	}
	b, err := exec.Command("tar", "--numeric-owner", "-C", src, "-cf", "-", ".").Output()
	if err != nil {
		t.Fatal(err)
	}
	d := open(t, t.TempDir())
	if _, err := d.try(t, t.Context(), b, onGVisor); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(filepath.Join(d.root("docker", GVisor), "his"))
	if err != nil {
		t.Fatal(err)
	}
	if s := st.Sys().(*syscall.Stat_t); s.Uid != 1000 || s.Gid != 1001 || st.Mode().Perm() != 0o640 {
		t.Errorf("%d:%d %v", s.Uid, s.Gid, st.Mode())
	}
}

func TestValidName(t *testing.T) {
	for name, want := range map[string]bool{
		"base": true, "php-8.3": true, "8": true, "a..b": true, strings.Repeat("a", 63): true,
		"": false, ".": false, "..": false, ".lock": false, ".pull-1": false, "-a": false, "a/b": false, "../a": false, "a\\b": false,
		"A": false, "a b": false, "a\n": false, "a\x00": false, "é": false, strings.Repeat("a", 64): false,
	} {
		if ValidName(name) != want {
			t.Errorf("%q: %v, want %v", name, !want, want)
		}
	}
}

func TestRemove(t *testing.T) {
	data, outside := t.TempDir(), t.TempDir()
	d := open(t, data)
	for _, rt := range []string{Firecracker, GVisor} {
		if _, err := d.try(t, t.Context(), template(t, "one"), func(tp *Template) { tp.Runtime = rt }); err != nil {
			t.Fatal(err)
		}
	}
	sb := bundle(t, data, "sb1", d.root("docker", GVisor))
	if err := d.Remove("docker"); err == nil || !strings.Contains(err.Error(), "runs on the files") || versionIn(d, GVisor) != "one" {
		t.Fatalf("under a sandbox: %v, %q", err, versionIn(d, GVisor))
	}
	if err := os.RemoveAll(sb); err != nil {
		t.Fatal(err)
	}
	if err := d.Remove("docker"); err != nil {
		t.Fatal(err)
	}
	if got := names(t, d.path); !slices.Equal(got, []string{".lock"}) {
		t.Errorf("left: %v", got)
	}
	if err := d.Remove("docker"); err != nil {
		t.Errorf("again: %v", err)
	}
	// Neither a name nor a link leads out of the directory.
	mine := filepath.Join(outside, "mine")
	if err := errors.Join(os.WriteFile(mine, nil, 0o644), os.Symlink(outside, filepath.Join(d.path, "docker"))); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"docker", "..", "../containers", ""} {
		if err := d.Remove(name); err == nil {
			t.Errorf("%q was removed", name)
		}
	}
	if _, err := os.Stat(mine); err != nil {
		t.Errorf("behind the link: %v", err)
	}
}
