package runtime

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/Danutu89/safepit/internal/snapshot"
)

func TestForkCopiesTheSourceOnceAndWakesIt(t *testing.T) {
	f, ctl := fakeFirecracker(t)
	if _, err := f.Create(t.Context(), Spec{ID: "src", DiskMiB: 1}); err != nil {
		t.Fatal(err)
	}
	disk := f.layout("src").hostPath("rootfs.ext4")
	want, err := os.ReadFile(disk)
	if err != nil {
		t.Fatal(err)
	}
	for _, paused := range []bool{false, true} {
		if paused {
			if err := f.Pause(t.Context(), "src"); err != nil {
				t.Fatal(err)
			}
		}
		ctl.takeCalls()
		done := 0
		inst, err := f.Fork(t.Context(), "src", Spec{ID: "copy", DiskMiB: 1}, func() {
			done++
			// The next fork may start now.
			left, _ := filepath.Glob(filepath.Join(f.DataDir, "src", "snap.*"))
			if len(left) != 0 {
				t.Errorf("left with the source: %v", left)
			}
		})
		if err != nil {
			t.Fatal(err)
		}
		if inst.ID != "copy" || inst.GuestTold || done != 1 {
			t.Errorf("instance %+v, done called %d times", inst, done)
		}
		var patches []string
		for _, c := range ctl.takeCalls() {
			if c.Method == http.MethodPatch {
				patches = append(patches, c.Body)
			}
		}
		if all := strings.Join(patches, " "); paused && all != "" || !paused && (len(patches) != 2 || !strings.Contains(patches[0], "Paused") || !strings.Contains(patches[1], "Resumed")) {
			t.Errorf("paused before: %v; the fork set the source to %q", paused, all)
		}
		l := f.layout("copy")
		for name, want := range map[string]string{"snap.state": fakeVMState, "snap.mem": fakeMem, "rootfs.ext4": string(want)} {
			if got, err := os.ReadFile(l.hostPath(name)); err != nil || string(got) != want {
				t.Errorf("%s of the fork: %d bytes, %v", name, len(got), err)
			}
		}
		if err := os.WriteFile(l.hostPath("rootfs.ext4"), []byte("changed"), 0o600); err != nil {
			t.Fatal(err)
		}
		if got, err := os.ReadFile(disk); err != nil || string(got) != string(want) {
			t.Errorf("the fork writes on the disk of its source: %v", err)
		}
		if err := f.Destroy(t.Context(), "copy"); err != nil {
			t.Fatal(err)
		}
	}
}

// The node lets the next fork start when done is called, while this one still
// runs: it must not remove the snapshot that the next one writes.
func TestForksOneAfterAnotherKeepTheirSnapshots(t *testing.T) {
	f, _ := fakeFirecracker(t)
	if _, err := f.Create(t.Context(), Spec{ID: "src", DiskMiB: 1}); err != nil {
		t.Fatal(err)
	}
	var source sync.Mutex
	var wg sync.WaitGroup
	for i := range 40 {
		source.Lock()
		wg.Add(1)
		go func() {
			defer wg.Done()
			id := fmt.Sprintf("copy%d", i)
			if _, err := f.Fork(t.Context(), "src", Spec{ID: id, DiskMiB: 1}, source.Unlock); err != nil {
				t.Errorf("%s: %v", id, err)
				return
			}
			if got, err := os.ReadFile(f.layout(id).hostPath("snap.mem")); err != nil || string(got) != fakeMem {
				t.Errorf("the memory of %s: %d bytes, %v", id, len(got), err)
			}
			if err := f.Destroy(t.Context(), id); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
}

func TestFailedForkWakesTheSourceAndLeavesNothing(t *testing.T) {
	secret := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(secret, []byte("HOST"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := func(name string) func(*Firecracker) {
		return func(f *Firecracker) {
			p := f.layout("src").hostPath(name)
			os.Remove(p)
			if err := os.Symlink(secret, p); err != nil {
				t.Fatal(err)
			}
		}
	}
	for name, c := range map[string]struct {
		refuse string
		breaks func(*Firecracker)
	}{
		"no snapshot":                      {refuse: "/snapshot/create"},
		"no restore":                       {refuse: "/snapshot/load"},
		"a disk that is a link to a file":  {breaks: link("rootfs.ext4")},
		"a source that has lost its disk":  {breaks: func(f *Firecracker) { os.Remove(f.layout("src").hostPath("rootfs.ext4")) }},
		"a fork with the name of a source": {},
	} {
		t.Run(name, func(t *testing.T) {
			f, ctl := fakeFirecracker(t)
			if _, err := f.Create(t.Context(), Spec{ID: "src", DiskMiB: 1}); err != nil {
				t.Fatal(err)
			}
			id := "copy"
			if c.breaks != nil {
				c.breaks(f)
			} else if c.refuse == "" {
				id = "src"
			}
			ctl.refuse = func(path string) bool { return path == c.refuse }
			ctl.takeCalls()
			done := 0
			if _, err := f.Fork(t.Context(), "src", Spec{ID: id, DiskMiB: 1}, func() { done++ }); err == nil {
				t.Fatal("the fork succeeded")
			}
			if done != 1 {
				t.Errorf("done called %d times", done)
			}
			state := ""
			for _, c := range ctl.takeCalls() {
				if c.Method == http.MethodPatch {
					state = c.Body
				}
			}
			if strings.Contains(state, "Paused") {
				t.Error("the source is left paused")
			}
			if id == "copy" {
				wantNoEntries(t, f.layout("copy").sandboxDir)
				if _, err := f.get("copy"); !errors.Is(err, ErrNotFound) {
					t.Errorf("the fork is still known: %v", err)
				}
			}
			if left, _ := filepath.Glob(filepath.Join(f.DataDir, "src", "snap.*")); len(left) != 0 {
				t.Errorf("left with the source: %v", left)
			}
			if _, err := f.get("src"); err != nil {
				t.Errorf("the source is gone: %v", err)
			}
		})
	}
}

func TestForkOfAnUnknownSandbox(t *testing.T) {
	f, _ := fakeFirecracker(t)
	var done atomic.Int32
	if _, err := f.Fork(t.Context(), "nope", Spec{ID: "copy"}, func() { done.Add(1) }); !errors.Is(err, ErrNotFound) || done.Load() != 1 {
		t.Fatalf("%v, done called %d times", err, done.Load())
	}
	wantNoEntries(t, f.DataDir)
}

// The memory files of forks count for the source while it runs again, and the
// next fork may start meanwhile: the limit goes back only after the last one.
func TestMemoryLimitCoversEveryForkInProgress(t *testing.T) {
	f, _ := fakeFirecracker(t)
	f.Jailer, f.CgroupRoot = "/usr/bin/jailer", t.TempDir()
	f.JailerUID, f.JailerGID = os.Getuid(), os.Getgid()
	in := &fcInst{id: "a", spec: Spec{ID: "a", MemoryMiB: 100}, layout: f.layout("a")}
	limit := filepath.Join(f.cgroup("a"), "memory.max")
	if err := os.MkdirAll(filepath.Dir(limit), 0o755); err != nil {
		t.Fatal(err)
	}
	high := filepath.Join(f.cgroup("a"), "memory.high")
	const normal, two = "171966464", "381681664"       // 164 and 364 MiB
	const normalMax, twoMax = "239075328", "448790528" // 64 more
	for _, name := range []string{limit, high} {
		if err := os.WriteFile(name, []byte("1"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want := func(wantHigh, wantMax string) {
		t.Helper()
		for name, want := range map[string]string{high: wantHigh, limit: wantMax} {
			if got, err := os.ReadFile(name); err != nil || string(got) != want {
				t.Errorf("%s %q, want %q (%v)", filepath.Base(name), got, want, err)
			}
		}
	}
	first := f.roomForMemoryFile(in)
	second := f.roomForMemoryFile(in)
	want(two, twoMax)
	var wg sync.WaitGroup
	for _, done := range []func(){first, first, second} {
		wg.Add(1)
		go func() { defer wg.Done(); done() }()
	}
	wg.Wait()
	want(normal, normalMax)
}

func TestForkNeedsNoStore(t *testing.T) {
	var _ Forker = (*Firecracker)(nil)
	f, _ := fakeFirecracker(t)
	if _, err := f.Create(t.Context(), Spec{ID: "src", DiskMiB: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Fork(t.Context(), "src", Spec{ID: "one", DiskMiB: 1}, func() {}); err != nil {
		t.Fatal(err)
	}
	// A fork is a sandbox like any other: it can be forked and hibernated.
	if _, err := f.Fork(t.Context(), "one", Spec{ID: "two", DiskMiB: 1}, func() {}); err != nil {
		t.Fatal(err)
	}
	store, err := snapshot.NewDisk(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	m, err := f.Snapshot(t.Context(), "two", store, "p/")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Restore(t.Context(), Spec{ID: "three", DiskMiB: 1}, store, m); err != nil {
		t.Fatal(err)
	}
}
