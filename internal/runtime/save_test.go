package runtime

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/snapshot"
)

// distant is a store that is not on this disk. at is called with every Put.
type distant struct {
	snapshot.SnapshotStore
	at func(key string)
}

func (d distant) Put(ctx context.Context, key string, r io.Reader) (int64, error) {
	if d.at != nil {
		d.at(key)
	}
	return d.SnapshotStore.Put(ctx, key, r)
}

func diskStore(t *testing.T) *snapshot.Disk {
	t.Helper()
	d, err := snapshot.NewDisk(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func blob(t *testing.T, s snapshot.SnapshotStore, key string) string {
	t.Helper()
	rc, err := s.Get(t.Context(), key)
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	b, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// states are what the VMMs were told, in order.
func states(calls []apiCall) string {
	var out []string
	for _, c := range calls {
		switch {
		case c.Method == http.MethodPatch && strings.Contains(c.Body, "Paused"):
			out = append(out, "pause")
		case c.Method == http.MethodPatch:
			out = append(out, "resume")
		case c.Path == "/snapshot/create":
			out = append(out, "memory")
		}
	}
	return strings.Join(out, " ")
}

func TestFirecrackerSave(t *testing.T) {
	f, ctl := fakeFirecracker(t)
	if _, err := f.Create(t.Context(), Spec{ID: "src", VCPUs: 2, MemoryMiB: 256, DiskMiB: 2}); err != nil {
		t.Fatal(err)
	}
	disk := f.layout("src").hostPath("rootfs.ext4")
	want, err := os.ReadFile(disk)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name             string
		rootOnly, paused bool
		far              bool
		states           string
	}{
		{name: "full", states: "pause memory resume"},
		{name: "full, far", far: true, states: "pause memory resume"},
		{name: "files", rootOnly: true, states: "pause resume"},
		{name: "files, far", rootOnly: true, far: true, states: "pause resume"},
		{name: "full, far, paused", far: true, paused: true, states: "memory"},
	} {
		t.Run(c.name, func(t *testing.T) {
			d := diskStore(t)
			var store snapshot.SnapshotStore = d
			var mu sync.Mutex // the parts are sent at once
			done, puts := 0, 0
			ctl.takeCalls()
			if c.far {
				store = distant{d, func(string) {
					// Nobody waits for the sending: the VM runs, and may be saved
					// again or deleted.
					mu.Lock()
					defer mu.Unlock()
					puts++
					if calls := ctl.takeCalls(); puts == 1 && states(calls) != c.states {
						t.Errorf("sending while the VMM was told %q", states(calls))
					}
					if left, _ := filepath.Glob(filepath.Join(f.DataDir, "src", "snap.*")); done != 1 || len(left) != 0 {
						t.Errorf("sending with done called %d times and %v", done, left)
					}
				}}
			}
			if c.paused {
				if err := f.Pause(t.Context(), "src"); err != nil {
					t.Fatal(err)
				}
				defer f.Resume(t.Context(), "src")
				ctl.takeCalls()
			}
			m, err := f.Save(t.Context(), "src", store, "snapshots/a/", SaveOptions{RootOnly: c.rootOnly, Done: func() { done++ }})
			if err != nil {
				t.Fatal(err)
			}
			if got := states(ctl.takeCalls()); !c.far && got != c.states {
				t.Errorf("the VMM was told %q", got)
			}
			if done != 1 {
				t.Errorf("done was called %d times", done)
			}
			if left, _ := filepath.Glob(filepath.Join(f.DataDir, "src", "*sav*")); len(left) != 0 {
				t.Errorf("left with the sandbox: %v", left)
			}
			if m.RootOnly != c.rootOnly || m.VCPUs != 2 || m.MemoryMiB != 256 || m.DiskMiB != 2 || m.SandboxID != "src" {
				t.Errorf("manifest %+v", m)
			}
			parts := map[string]string{"rootfs": string(want)}
			if !c.rootOnly {
				parts["mem"], parts["vmstate"] = fakeMem, fakeVMState
			}
			if len(m.Parts) != len(parts) {
				t.Errorf("parts %v", m.Parts)
			}
			for name, want := range parts {
				if blob(t, d, m.Part(name)) != want {
					t.Errorf("%s is not that of the sandbox", name)
				}
			}
			if got, err := snapshot.GetManifest(t.Context(), d, "snapshots/a/"); err != nil || got.RootOnly != c.rootOnly {
				t.Errorf("stored manifest %+v, %v", got, err)
			}

			// It is restored as often as one likes, whatever the others do.
			for _, id := range []string{"one", "two"} {
				ctl.takeCalls()
				if _, err := f.Restore(t.Context(), Spec{ID: id, MemoryMiB: 256, DiskMiB: 3}, d, m); err != nil {
					t.Fatal(err)
				}
				var paths []string
				for _, c := range ctl.takeCalls() {
					paths = append(paths, c.Path)
				}
				if booted := strings.Contains(strings.Join(paths, " "), "/boot-source"); booted != c.rootOnly {
					t.Errorf("restored with %v", paths)
				}
				root := f.layout(id).hostPath("rootfs.ext4")
				got, err := os.ReadFile(root)
				if err != nil || !bytes.HasPrefix(got, want) {
					t.Errorf("the disk of the copy: %d bytes, %v", len(got), err)
				}
				if c.rootOnly && len(got) != 3<<20 {
					t.Errorf("the disk did not grow: %d", len(got))
				}
				if err := os.WriteFile(root, []byte("changed"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if blob(t, d, m.Part("rootfs")) != string(want) {
				t.Error("a sandbox writes on the disk of the snapshot")
			}
			for _, id := range []string{"one", "two"} {
				if err := f.Destroy(t.Context(), id); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

// A node compares the disk of a snapshot with the one that the sandbox really
// has, which may have grown, or be that of an image bigger than was asked for.
func TestFirecrackerSaveTellsTheRealDisk(t *testing.T) {
	f, _ := fakeFirecracker(t)
	if _, err := f.Create(t.Context(), Spec{ID: "src", DiskMiB: 2}); err != nil {
		t.Fatal(err)
	}
	if err := f.GrowDisk(t.Context(), "src", 5); err != nil {
		t.Fatal(err)
	}
	has, err := f.DiskMiB("src")
	if err != nil || has != 5 {
		t.Fatalf("disk %d, %v", has, err)
	}
	for _, rootOnly := range []bool{false, true} {
		m, err := f.Save(t.Context(), "src", diskStore(t), "s/", SaveOptions{RootOnly: rootOnly})
		if err != nil {
			t.Fatal(err)
		}
		if m.DiskMiB != has {
			t.Errorf("root only %v: the snapshot says %d MiB, the disk has %d", rootOnly, m.DiskMiB, has)
		}
	}
}

func TestFailedSaveWakesTheSandbox(t *testing.T) {
	f, ctl := fakeFirecracker(t)
	if _, err := f.Create(t.Context(), Spec{ID: "src", DiskMiB: 1}); err != nil {
		t.Fatal(err)
	}
	full := errors.New("the store is full")
	for _, far := range []bool{false, true} {
		ctl.takeCalls()
		done := 0
		var store snapshot.SnapshotStore = brokenPut{diskStore(t), full}
		if !far {
			store = struct {
				brokenPut
				snapshot.Linker
			}{brokenPut{diskStore(t), full}, diskStore(t)}
		}
		_, err := f.Save(t.Context(), "src", store, "snapshots/a/", SaveOptions{Done: func() { done++ }})
		if !errors.Is(err, full) || done != 1 {
			t.Errorf("got %v, done %d", err, done)
		}
		if got := states(ctl.takeCalls()); got != "pause memory resume" {
			t.Errorf("the VMM was told %q", got)
		}
	}
	ctl.refuse = func(path string) bool { return path == "/snapshot/create" }
	if _, err := f.Save(t.Context(), "src", diskStore(t), "snapshots/a/", SaveOptions{}); err == nil {
		t.Error("saved without a memory file")
	}
	if got := states(ctl.takeCalls()); got != "pause memory resume" {
		t.Errorf("the VMM was told %q", got)
	}
	if _, err := f.Save(t.Context(), "none", diskStore(t), "snapshots/a/", SaveOptions{}); !errors.Is(err, ErrNotFound) {
		t.Errorf("an unknown sandbox: %v", err)
	}
}

type brokenPut struct {
	snapshot.SnapshotStore
	err error
}

func (b brokenPut) Put(context.Context, string, io.Reader) (int64, error) { return 0, b.err }

func TestLocalSave(t *testing.T) {
	l, err := NewLocal("")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if _, err := l.Create(t.Context(), Spec{ID: "src"}); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(l.BaseDir, "src", "root")
	if err := errors.Join(os.MkdirAll(filepath.Join(root, "a/b"), 0o755), os.WriteFile(filepath.Join(root, "a/b/f"), []byte("one"), 0o600)); err != nil {
		t.Fatal(err)
	}
	d := diskStore(t)
	done := 0
	m, err := l.Save(t.Context(), "src", d, "snapshots/a/", SaveOptions{RootOnly: true, Done: func() { done++ }})
	if err != nil || done != 1 || !m.RootOnly {
		t.Fatalf("%+v, %v, done %d", m, err, done)
	}
	if err := l.Destroy(t.Context(), "src"); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Restore(t.Context(), Spec{ID: "dst"}, d, m); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(l.BaseDir, "dst", "root", "a/b/f")); err != nil || string(b) != "one" {
		t.Errorf("restored %q, %v", b, err)
	}
	if got, err := l.SnapshotFiles(t.Context(), d, m, "/a/b", 10); err != nil || len(got) != 1 || got[0].Path != "/a/b/f" || got[0].Size != 3 {
		t.Errorf("files %+v, %v", got, err)
	}
}

// An archive over a directory looks the way the sandbox sees it.
func TestTarFiles(t *testing.T) {
	below := t.TempDir()
	for _, f := range []string{"etc/issue", "etc/passwd", "etc/apt/old", "var/log/x", "usr/bin/ls", "both/below", "plain/f"} {
		p := filepath.Join(below, f)
		if err := errors.Join(os.MkdirAll(filepath.Dir(p), 0o755), os.WriteFile(p, []byte("below"), 0o644)); err != nil {
			t.Fatal(err)
		}
	}
	if err := errors.Join(os.Symlink("usr/bin", filepath.Join(below, "bin")), os.Symlink("/etc", filepath.Join(below, "conf"))); err != nil {
		t.Fatal(err)
	}
	var b bytes.Buffer
	tw := tar.NewWriter(&b)
	put := func(h tar.Header, data string) {
		h.Size, h.Mode = int64(len(data)), 0o755
		if err := tw.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
		io.WriteString(tw, data)
	}
	put(tar.Header{Name: "./", Typeflag: tar.TypeDir}, "")
	put(tar.Header{Name: "./etc/", Typeflag: tar.TypeDir}, "")
	put(tar.Header{Name: "./etc/apt/", Typeflag: tar.TypeDir, PAXRecords: map[string]string{opaqueDir: "y"}}, "")
	put(tar.Header{Name: "./etc/apt/new", Typeflag: tar.TypeReg}, "abc")
	put(tar.Header{Name: "./etc/issue", Typeflag: tar.TypeChar}, "")
	put(tar.Header{Name: "./var", Typeflag: tar.TypeLink, Linkname: "./etc/issue"}, "") // runsc links the whiteouts
	put(tar.Header{Name: "./etc/hard", Typeflag: tar.TypeLink, Linkname: "./etc/apt/new"}, "")
	put(tar.Header{Name: "./both/above", Typeflag: tar.TypeReg}, "a")
	put(tar.Header{Name: "./lnk", Typeflag: tar.TypeSymlink, Linkname: "../../conf/apt"}, "")
	put(tar.Header{Name: "./loop", Typeflag: tar.TypeSymlink, Linkname: "loop"}, "")
	put(tar.Header{Name: "./plain", Typeflag: tar.TypeReg}, "now a file")
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	d := diskStore(t)
	if _, err := d.Put(t.Context(), "s/a.tar", bytes.NewReader(b.Bytes())); err != nil {
		t.Fatal(err)
	}
	putList(t, d, "s/a.list", b.Bytes())
	t.Run("archive", func(t *testing.T) { testTarFiles(t, d, below, "", "s/a.tar") })
	t.Run("list", func(t *testing.T) { testTarFiles(t, d, below, "s/a.list", "none") })
}

func testTarFiles(t *testing.T, d snapshot.SnapshotStore, below, list, key string) {
	for _, store := range []snapshot.SnapshotStore{d, distant{SnapshotStore: d}} {
		for dir, want := range map[string]string{
			"/": "bin both conf etc lnk loop plain usr", "": "bin both conf etc lnk loop plain usr", "etc": "apt hard passwd", "/etc/apt/": "new",
			"/bin": "ls", "conf": "apt hard passwd", "/lnk": "new", "both": "above below", "../etc/../etc": "apt hard passwd", "usr/bin": "ls",
		} {
			got, err := listedFiles(t.Context(), store, list, key, below, dir, 100)
			if err != nil || names(got) != want {
				t.Errorf("%q: %q, %v; want %q", dir, names(got), err, want)
			}
		}
		for dir, want := range map[string]error{"none": fs.ErrNotExist, "/var": fs.ErrNotExist, "/var/log": fs.ErrNotExist, "etc/issue": fs.ErrNotExist,
			"etc/passwd": ErrNotDir, "plain": ErrNotDir, "plain/f": ErrNotDir, "etc/apt/old": fs.ErrNotExist} {
			if got, err := listedFiles(t.Context(), store, list, key, below, dir, 100); !errors.Is(err, want) {
				t.Errorf("%q: %q, %v; want %v", dir, names(got), err, want)
			}
		}
		if _, err := listedFiles(t.Context(), store, list, key, below, "loop", 100); err == nil {
			t.Error("a loop has files")
		}
	}
	got, err := listedFiles(t.Context(), d, list, key, below, "/lnk/../../lnk", 100)
	if err != nil || len(got) != 1 || got[0].Path != "/lnk/new" || got[0].Size != 3 {
		t.Errorf("files %+v, %v", got, err)
	}
	if got, err = listedFiles(t.Context(), d, list, key, below, "etc", 3); err != nil || got[1].Size != 3 {
		t.Errorf("a hard link: %+v, %v", got, err)
	}
	if _, err := listedFiles(t.Context(), d, list, key, below, "etc", 2); !errors.Is(err, ErrTooManyFiles) {
		t.Errorf("over the limit: %v", err)
	}
	if got, err := listedFiles(t.Context(), d, list, key, "", "/", 100); err != nil || names(got) != "both etc lnk loop plain" {
		t.Errorf("over nothing: %q, %v", names(got), err)
	}
}

func names(l []proto.FileEntry) string {
	var out []string
	for _, e := range l {
		out = append(out, e.Name)
	}
	return strings.Join(out, " ")
}

// An image becomes a disk that the node can read back, with the agent of the
// template in it.
func TestFirecrackerSaveTree(t *testing.T) {
	mkfs, err := exec.LookPath("mkfs.ext4")
	if err != nil {
		t.Skip("no mkfs.ext4")
	}
	f, _ := fakeFirecracker(t)
	agent := t.TempDir()
	if err := errors.Join(os.Mkdir(filepath.Join(agent, "sbin"), 0o755), os.WriteFile(filepath.Join(agent, "sbin/guest-agent"), []byte("agent"), 0o755)); err != nil {
		t.Fatal(err)
	}
	img := f.templateRootfs(Spec{})
	if err := errors.Join(os.WriteFile(img, nil, 0o600), os.Truncate(img, 16<<20)); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(mkfs, "-q", "-F", "-d", agent, img).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	dir := filepath.Join(t.TempDir(), "tree")
	if err := errors.Join(os.MkdirAll(filepath.Join(dir, "usr/sbin"), 0o755), os.Symlink("usr/sbin", filepath.Join(dir, "sbin")),
		os.Mkdir(filepath.Join(dir, "etc"), 0o755), os.WriteFile(filepath.Join(dir, "etc/resolv.conf"), []byte("nameserver 1.1.1.1"), 0o644),
		os.WriteFile(filepath.Join(dir, "etc/hosts"), []byte("mine"), 0o644)); err != nil {
		t.Fatal(err)
	}
	d := diskStore(t)
	m, err := f.SaveTree(t.Context(), dir, Spec{}, d, "snapshots/t/")
	if err != nil {
		t.Fatal(err)
	}
	if !m.RootOnly || !m.NoTemplate || m.DiskMiB != 1024 {
		t.Errorf("manifest %+v", m)
	}
	for dir, want := range map[string]string{"/": "dev etc lost+found proc root run sbin sys tmp usr workspace", "/sbin": "guest-agent", "/etc": "group hosts passwd resolv.conf"} {
		if l, err := f.SnapshotFiles(t.Context(), d, m, dir, 100); err != nil || names(l) != want {
			t.Errorf("%s: %s, %v", dir, names(l), err)
		}
	}
	l, err := f.SnapshotFiles(t.Context(), d, m, "/etc", 100)
	if err != nil || l[1].Size != 4 || l[3].Size != 0 {
		t.Errorf("files %+v, %v", l, err)
	}
	if _, err := f.SnapshotFiles(t.Context(), d, m, "/etc/hosts", 100); !errors.Is(err, ErrNotDir) {
		t.Errorf("a file: %v", err)
	}
	if _, err := f.SnapshotFiles(t.Context(), d, m, "/none", 100); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a directory that is not there: %v", err)
	}
	// A disk of a given size: the file system is made smaller to fit, if it can be.
	if m, err := f.SaveTree(t.Context(), dir, Spec{DiskMiB: 200}, d, "snapshots/small/"); err != nil || m.DiskMiB != 200 {
		t.Errorf("on 200 MiB: %+v, %v", m, err)
	}
	if m, err := f.SaveTree(t.Context(), dir, Spec{DiskMiB: 5000}, d, "snapshots/big/"); err != nil || m.DiskMiB != 1024 {
		t.Errorf("on 5000 MiB: %+v, %v", m, err)
	}
	big := make([]byte, 126<<20) // fits by itself, but not with the tables
	for i := range big {
		big[i] = byte(i*i>>7 + 1)
	}
	if err := os.WriteFile(filepath.Join(dir, "big"), big, 0o644); err != nil {
		t.Fatal(err)
	}
	for _, mib := range []int{128, 100} {
		if _, err := f.SaveTree(t.Context(), dir, Spec{DiskMiB: mib}, d, "snapshots/none/"); !errors.Is(err, ErrDiskTooSmall) {
			t.Errorf("126 MiB of files on %d MiB: %v", mib, err)
		}
	}
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(dir), "rootfs-*")); len(left) != 0 {
		t.Errorf("left: %v", left)
	}
}
