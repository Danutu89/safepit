//go:build linux

package runtime

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/guest"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/snapshot"
)

// remote hides that a store is on this disk, as one in a bucket.
type remote struct{ snapshot.SnapshotStore }

func (r remote) LocalPath(key string) (string, error) {
	return r.SnapshotStore.(*snapshot.Disk).LocalPath(key)
}

// saveError adds to the error of a failed save, or of a call after it, why the
// sandbox ended, if it did: runsc only says that nobody answers any more.
func saveError(rt Runtime, id string, err error) error {
	c, ok := rt.(ExitChecker)
	if err == nil || !ok {
		return err
	}
	why, ended := c.Exited(id)
	for end := time.Now().Add(time.Second); !ended && time.Now().Before(end); why, ended = c.Exited(id) {
		time.Sleep(20 * time.Millisecond)
	}
	if !ended {
		return fmt.Errorf("%w (the sandbox still runs)", err)
	}
	if g, ok := rt.(*GVisor); ok {
		for _, name := range []string{"memory.events", "memory.current", "memory.stat"} {
			b, err := os.ReadFile(filepath.Join(filepath.Dir(g.memoryEvents(id)), name))
			why += fmt.Sprintf("; %s: %q", name, b)
			if err != nil {
				why += " " + err.Error()
			}
		}
	}
	return fmt.Errorf("%w (the sandbox ended: %s)", err, why)
}

// testRealSaves: what Saver promises, on a real guest. It is the same for every
// runtime with an isolation.
func testRealSaves(t *testing.T, rt interface {
	Runtime
	Saver
}, guestOf func(id string) *guest.Client) {
	disk, err := snapshot.NewDisk(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	spec := Spec{ID: "savesrc", MemoryMiB: 256, DiskMiB: 1100}
	if _, err := rt.Create(t.Context(), spec); err != nil {
		t.Fatal(err)
	}
	src := guestOf(spec.ID)
	realShell(t, src, "echo one > /etc/mine; mkdir /made; rm /etc/issue; (sleep 1000 >/dev/null 2>&1 &); echo run > /run/mine; sync")
	var saved []*snapshot.Manifest
	for _, store := range []snapshot.SnapshotStore{disk, remote{disk}} {
		for _, rootOnly := range []bool{true, false} {
			calls := 0
			step(t, "save", func() error {
				m, err := rt.Save(t.Context(), spec.ID, store, snapshot.NamedPrefix("s"+string(rune('0'+len(saved)))), SaveOptions{RootOnly: rootOnly, Done: func() { calls++ }})
				if err == nil {
					saved = append(saved, m)
				}
				return saveError(rt, spec.ID, err)
			})
			if calls != 1 {
				t.Errorf("Done was called %d times", calls)
			}
		}
	}
	// The source goes on, and what it does later is in none of them. Firecracker
	// ended the connections to it.
	src = guestOf(spec.ID)
	if r := realShell(t, src, "echo two > /etc/mine; cat /run/mine"); r.Stdout != "run\n" {
		t.Fatalf("the source after the saves: %+v", r)
	}
	if err := rt.Destroy(t.Context(), spec.ID); err != nil {
		t.Fatal(err)
	}
	for i, saved := range saved {
		m, err := snapshot.GetManifest(t.Context(), disk, snapshot.NamedPrefix("s"+string(rune('0'+i))))
		if err != nil || m.RootOnly != saved.RootOnly || m.RootOnly != (i%2 == 0) {
			t.Fatalf("snapshot %d: %+v, %v", i, m, err)
		}
		list := func(dir string) string {
			t.Helper()
			l, err := rt.SnapshotFiles(t.Context(), disk, m, dir, 10000)
			if err != nil {
				t.Fatalf("snapshot %d: %s: %v", i, dir, err)
			}
			if rt.Name() == "gvisor" { // the list of the names says what the archive does
				if m.Part(gvUpperList) == "" {
					t.Fatalf("snapshot %d has no list: %+v", i, m)
				}
				old := *m
				old.Parts = map[string]string{gvUpperPart: m.Part(gvUpperPart)}
				if want, err := rt.SnapshotFiles(t.Context(), disk, &old, dir, 10000); err != nil || !reflect.DeepEqual(l, want) {
					t.Errorf("snapshot %d: %s: the list has %+v, the archive %+v, %v", i, dir, l, want, err)
				}
			}
			return " " + names(l) + " "
		}
		if etc, root := list("/etc"), list("/"); !strings.Contains(etc, " mine ") || !strings.Contains(etc, " passwd ") || strings.Contains(etc, " issue ") || !strings.Contains(root, " made ") {
			t.Errorf("snapshot %d: the files of /etc are%s, of /%s", i, etc, root)
		}
		if _, err := rt.SnapshotFiles(t.Context(), disk, m, "/none", 10000); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("snapshot %d: a directory that is not there: %v", i, err)
		}
		// Twice: nothing of the snapshot goes with the first one.
		for _, id := range []string{"savea", "saveb"} {
			spec := Spec{ID: id, MemoryMiB: 256, DiskMiB: 1100, Env: map[string]string{"NEW": "env"}}
			if m.RootOnly {
				spec.MemoryMiB, spec.DiskMiB = 320, 1300 // they are free to change
			}
			step(t, "restore", func() error {
				_, err := rt.Restore(t.Context(), spec, disk, m)
				return err
			})
			c := guestOf(id)
			want := "one\nmissing\n1\n"
			if m.RootOnly {
				want = "one\nmissing\n0\n"
			}
			r := realShell(t, c, "cat /etc/mine; cat /etc/issue 2>/dev/null || echo missing; pgrep -c sleep; echo changed > /etc/mine; sync")
			if r.Stdout != want {
				t.Errorf("snapshot %d as %s: %+v", i, id, r)
			}
			if m.RootOnly {
				if r := realShell(t, c, "df -Pm / | tail -1 | awk '{print ($2 > 1150)}'"); r.Stdout != "1\n" {
					t.Errorf("snapshot %d as %s: the disk did not grow: %+v", i, id, r)
				}
			}
		}
		// One of them can be saved, too.
		if i == 0 {
			again, err := rt.Save(t.Context(), "savea", disk, "snapshots/again/", SaveOptions{})
			if err != nil {
				t.Fatal(saveError(rt, "savea", err))
			}
			if err := rt.Destroy(t.Context(), "savea"); err != nil {
				t.Fatal(err)
			}
			if _, err := rt.Restore(t.Context(), Spec{ID: "savea", MemoryMiB: 320, DiskMiB: 1300}, disk, again); err != nil {
				t.Fatal(err)
			}
			if r := realShell(t, guestOf("savea"), "cat /etc/mine; cat /etc/issue 2>/dev/null || echo missing"); r.Stdout != "changed\nmissing\n" {
				t.Errorf("saved again: %+v", r)
			}
		}
		for _, id := range []string{"savea", "saveb"} {
			if err := rt.Destroy(t.Context(), id); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// testRealTree: a whole system from a directory becomes a sandbox like any
// other: it is copied, saved and restored, without the template.
func testRealTree(t *testing.T, rt interface {
	Runtime
	Saver
}, guestOf func(id string) *guest.Client, tree string) {
	disk, err := snapshot.NewDisk(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(os.WriteFile(filepath.Join(tree, "etc/only-here"), []byte("tree\n"), 0o640), os.Chown(filepath.Join(tree, "etc/only-here"), 1000, 1000),
		os.Link(filepath.Join(tree, "etc/only-here"), filepath.Join(tree, "etc/linked")), os.RemoveAll(filepath.Join(tree, "etc/issue")), os.RemoveAll(filepath.Join(tree, "sbin/guest-agent")),
		os.RemoveAll(filepath.Join(tree, "workspace"))); err != nil {
		t.Fatal(err)
	}
	var m *snapshot.Manifest
	step(t, "save the tree", func() (err error) {
		m, err = rt.SaveTree(t.Context(), tree, Spec{}, disk, "snapshots/tree/")
		return err
	})
	if !m.RootOnly || !m.NoTemplate {
		t.Fatalf("manifest %+v", m)
	}
	l, err := rt.SnapshotFiles(t.Context(), disk, m, "etc", 10000)
	if err != nil {
		t.Fatal(err)
	}
	if i := slices.IndexFunc(l, func(e proto.FileEntry) bool { return e.Name == "linked" }); i < 0 || l[i].Size != 5 || l[i].Mode != "-rw-r-----" {
		t.Errorf("files: %s", names(l))
	}
	spec := Spec{ID: "treea", MemoryMiB: 256, DiskMiB: max(m.DiskMiB, 1100), NoTemplate: true}
	step(t, "start it", func() error {
		_, err := rt.Restore(t.Context(), spec, disk, m)
		return err
	})
	check := "cat /etc/only-here; stat -c '%u %h' /etc/linked; cat /etc/issue 2>/dev/null || echo missing"
	const want = "tree\n1000 2\nmissing\n"
	if r := realShell(t, guestOf(spec.ID), check+"; echo more > /etc/more"); r.Stdout != want {
		t.Fatalf("the sandbox of the tree: %+v", r)
	}
	for i, rootOnly := range []bool{false, true} {
		if rootOnly { // the other one has in its memory what is not on the disk yet
			realShell(t, guestOf(spec.ID), "sync")
		}
		again, err := rt.Save(t.Context(), spec.ID, disk, "snapshots/"+string(rune('a'+i))+"/", SaveOptions{RootOnly: rootOnly})
		if err != nil || !again.NoTemplate {
			t.Fatalf("%+v, %v", again, saveError(rt, spec.ID, err))
		}
		copied := spec
		copied.ID = "treeb"
		if _, err := rt.Restore(t.Context(), copied, disk, again); err != nil {
			t.Fatal(err)
		}
		if r := realShell(t, guestOf("treeb"), check+"; cat /etc/more"); r.Stdout != want+"more\n" {
			t.Errorf("a copy of it (root only: %v): %+v", rootOnly, r)
		}
		if err := rt.Destroy(t.Context(), "treeb"); err != nil {
			t.Fatal(err)
		}
	}
	// As the node hibernates it.
	h, err := rt.Snapshot(t.Context(), spec.ID, disk, "sandboxes/treea/hibernate/")
	if err != nil {
		t.Fatal(saveError(rt, spec.ID, err))
	}
	if err := rt.Destroy(t.Context(), spec.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Restore(t.Context(), spec, disk, h); err != nil {
		t.Fatal(err)
	}
	if r := realShell(t, guestOf(spec.ID), check); r.Stdout != want {
		t.Errorf("after a hibernation: %+v", r)
	}
}

func TestRealGVisorSaves(t *testing.T) {
	g := realGVisor(t)
	testRealSaves(t, g, func(id string) *guest.Client { return realGuest(t, g, id) })
}

func TestRealGVisorTree(t *testing.T) {
	g := realGVisor(t)
	tree := filepath.Join(t.TempDir(), "tree")
	if out, err := exec.Command("cp", "-a", filepath.Join(g.TemplatesDir, "base", "rootfs"), tree).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	testRealTree(t, g, func(id string) *guest.Client { return realGuest(t, g, id) }, tree)
}

func TestRealFirecrackerSaves(t *testing.T) {
	f := realFirecracker(t, Options{})
	testRealSaves(t, f, func(id string) *guest.Client { return realFCGuest(t, f, id) })
}

func TestRealFirecrackerTree(t *testing.T) {
	f := realFirecracker(t, Options{})
	// The template's image, read without mounting it.
	tree := filepath.Join(t.TempDir(), "tree")
	if err := os.Mkdir(tree, 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("debugfs", "-R", "rdump / "+tree, f.templateRootfs(Spec{})).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	testRealTree(t, f, func(id string) *guest.Client { return realFCGuest(t, f, id) }, tree)
}
