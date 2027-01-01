package runtime

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/snapshot"
)

// streamingFake is a node whose Firecracker says where the memory is. captured
// counts the copies.
func streamingFake(t *testing.T, version string) (f *Firecracker, ctl *fakeVMMCtl, captured *int) {
	t.Helper()
	f, ctl = fakeFirecracker(t)
	f.FirecrackerVersion = version
	f.warm.room = func() (Room, error) { return Room{DiskBytes: 1 << 40, MemoryBytes: 8 << 30}, nil }
	captured = new(int)
	f.readMemory = func(_ context.Context, _ int, regions []uffdRegion, size int64, room func(int64) error) (*os.File, error) {
		if len(regions) != 2 || regions[1].Base != 805306368 || size != 512<<20 {
			t.Errorf("regions %+v for %d bytes", regions, size)
		}
		if err := room(100 << 20); err != nil {
			return nil, err
		}
		*captured++
		fh, err := os.CreateTemp(t.TempDir(), "mem")
		if err == nil {
			_, err = fh.WriteString("READ FROM THE VMM")
		}
		return fh, errors.Join(err, func() error { _, err := fh.Seek(0, io.SeekStart); return err }())
	}
	if _, err := f.Create(t.Context(), Spec{ID: "sb", DiskMiB: 1}); err != nil {
		t.Fatal(err)
	}
	ctl.takeCalls()
	return f, ctl, captured
}

// What goes to a store elsewhere is read from the VMM, which writes no memory file.
func TestMemoryGoesToTheStoreWithoutAFile(t *testing.T) {
	for _, how := range []string{"snapshot", "save", "hibernate"} {
		t.Run(how, func(t *testing.T) {
			f, ctl, captured := streamingFake(t, forkVersion)
			d := diskStore(t)
			var mu sync.Mutex
			store := distant{d, func(key string) {
				mu.Lock()
				defer mu.Unlock()
				if left, _ := filepath.Glob(f.layout("sb").hostPath("snap.mem*")); len(left) != 0 {
					t.Errorf("%s is sent with %v there", key, left)
				}
			}}
			var m *snapshot.Manifest
			var err error
			switch how {
			case "snapshot":
				m, err = f.Snapshot(t.Context(), "sb", store, "s/")
			case "save":
				m, err = f.Save(t.Context(), "sb", store, "s/", SaveOptions{})
			default:
				m, err = f.Hibernate(t.Context(), "sb", store, "s/")
			}
			if err != nil {
				t.Fatal(err)
			}
			if asked := createRequests(t, ctl); len(asked) != 1 || asked[0].MemFilePath != "" || asked[0].MemMapPath != memoryMap || asked[0].SnapshotType != "Full" {
				t.Errorf("asked for %+v", asked)
			}
			if blob(t, d, m.Part("mem")) != "READ FROM THE VMM" || blob(t, d, m.Part("vmstate")) != fakeVMState || m.Part("rootfs") == "" {
				t.Errorf("stored %+v", m.Parts)
			}
			if *captured != 1 || f.capturing.Load() != 0 {
				t.Errorf("%d copies, %d bytes still counted", *captured, f.capturing.Load())
			}
			if left, _ := filepath.Glob(f.layout("sb").hostPath("snap.*")); len(left) != 0 {
				t.Errorf("left: %v", left)
			}
		})
	}
}

// Everywhere else the VMM writes its file as before.
func TestMemoryGoesOverAFile(t *testing.T) {
	refused := errors.New("no")
	for name, c := range map[string]struct {
		version string
		here    bool // the store is on this disk
		change  func(f *Firecracker, ctl *fakeVMMCtl)
		tried   bool
	}{
		"official":           {version: officialVersion},
		"a store here":       {version: forkVersion, here: true},
		"mapped by the VMM":  {version: forkVersion, change: func(f *Firecracker, _ *fakeVMMCtl) { f.insts["sb"].ownMemory = false }},
		"an older VMM":       {version: forkVersion, change: func(f *Firecracker, _ *fakeVMMCtl) { f.insts["sb"].vmmVersion = officialVersion }},
		"it can't be read":   {version: forkVersion, tried: true, change: func(f *Firecracker, _ *fakeVMMCtl) { f.readMemory = failingRead(refused) }},
		"another size":       {version: forkVersion, tried: true, change: func(f *Firecracker, _ *fakeVMMCtl) { f.insts["sb"].spec.MemoryMiB = 1024 }},
		"no room":            {version: forkVersion, tried: true, change: func(f *Firecracker, _ *fakeVMMCtl) { f.warm.room = roomOf(199 << 20) }},
		"room for one alone": {version: forkVersion, tried: true, change: func(f *Firecracker, _ *fakeVMMCtl) { f.warm.room = roomOf(300 << 20); f.capturing.Store(100 << 20) }},
	} {
		t.Run(name, func(t *testing.T) {
			f, ctl, captured := streamingFake(t, c.version)
			if c.change != nil {
				c.change(f, ctl)
			}
			before := f.capturing.Load()
			d := diskStore(t)
			var store snapshot.SnapshotStore = distant{d, nil}
			if c.here {
				store = d
			}
			m, err := f.Snapshot(t.Context(), "sb", store, "s/")
			if err != nil {
				t.Fatal(err)
			}
			asked := createRequests(t, ctl)
			if last := asked[len(asked)-1]; last.MemFilePath != "snap.mem" || last.MemMapPath != "" {
				t.Errorf("asked for %+v", last)
			}
			if tried := asked[0].MemMapPath != ""; tried != c.tried || *captured != 0 {
				t.Errorf("asked where the memory is: %t, want %t; %d copies", tried, c.tried, *captured)
			}
			if blob(t, d, m.Part("mem")) != fakeMem {
				t.Error("the memory is not that of the VM")
			}
			if n := f.capturing.Load(); n != before {
				t.Errorf("%d bytes are counted, %d before", n, before)
			}
		})
	}
}

func roomOf(memory int64) func() (Room, error) {
	return func() (Room, error) { return Room{DiskBytes: 1 << 40, MemoryBytes: memory}, nil }
}

func failingRead(err error) func(context.Context, int, []uffdRegion, int64, func(int64) error) (*os.File, error) {
	return func(context.Context, int, []uffdRegion, int64, func(int64) error) (*os.File, error) { return nil, err }
}

// A client that leaves ends it, instead of having the VMM write a file.
func TestCaptureThatIsCancelled(t *testing.T) {
	f, ctl, _ := streamingFake(t, forkVersion)
	ctx, cancel := context.WithCancel(t.Context())
	f.readMemory = func(ctx context.Context, _ int, _ []uffdRegion, _ int64, _ func(int64) error) (*os.File, error) {
		cancel()
		return nil, ctx.Err()
	}
	if _, err := f.Snapshot(ctx, "sb", distant{diskStore(t), nil}, "s/"); !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v", err)
	}
	if got := states(ctl.takeCalls()); got != "pause memory resume" {
		t.Errorf("the VMM was told %q", got)
	}
}

// Memory and disk go to a store elsewhere at the same time.
func TestPartsAreSentAtOnce(t *testing.T) {
	f, _ := fakeFirecracker(t)
	if _, err := f.Create(t.Context(), Spec{ID: "sb", DiskMiB: 1}); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	there := map[string]bool{}
	both := make(chan struct{})
	store := distant{diskStore(t), func(key string) {
		if !strings.HasSuffix(key, "/mem") && !strings.HasSuffix(key, "/rootfs") {
			return
		}
		mu.Lock()
		if there[key] = true; len(there) == 2 {
			close(both)
		}
		mu.Unlock()
		select {
		case <-both:
		case <-time.After(10 * time.Second):
			t.Errorf("%s is sent alone", key)
		}
	}}
	m, err := f.Snapshot(t.Context(), "sb", store, "s/")
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Parts) != 3 {
		t.Errorf("parts %v", m.Parts)
	}
}

// The first part that fails ends the others, and is what the caller hears of.
func TestAPartThatFailsEndsTheOthers(t *testing.T) {
	f, ctl := fakeFirecracker(t)
	if _, err := f.Create(t.Context(), Spec{ID: "sb", DiskMiB: 1}); err != nil {
		t.Fatal(err)
	}
	full := errors.New("the bucket is full")
	ctl.takeCalls()
	d := diskStore(t)
	_, err := f.Snapshot(t.Context(), "sb", failingPart{remoteStore{&putCounter{Disk: d}}, "/mem", full}, "s/")
	if !errors.Is(err, full) || errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "store mem") {
		t.Fatalf("got %v", err)
	}
	if _, err := snapshot.GetManifest(t.Context(), d, "s/"); err == nil {
		t.Error("half a snapshot has a manifest")
	}
	if got := states(ctl.takeCalls()); got != "pause memory resume" {
		t.Errorf("the VMM was told %q", got)
	}
}

// failingPart is a store where one part fails, and the others wait until they are
// told to stop.
type failingPart struct {
	remoteStore
	part string
	err  error
}

func (s failingPart) Put(ctx context.Context, key string, r io.Reader) (int64, error) {
	if strings.HasSuffix(key, s.part) {
		return 0, s.err
	}
	<-ctx.Done()
	return 0, ctx.Err()
}

// A VM that can grow has the addresses for it from the start, whatever its guest has.
// A VMM that names more than any VM may have is not believed.
func TestMemoryOfAVMThatCanGrow(t *testing.T) {
	for name, c := range map[string]struct {
		more  int64 // of the device, in MiB
		reads bool
	}{"as much again": {512, true}, "the most": {2048, true}, "too much": {2048 + 128, false}} {
		t.Run(name, func(t *testing.T) {
			f, ctl, _ := streamingFake(t, forkVersion)
			ctl.memMap = fmt.Sprintf(`[{"base_host_virt_addr":65536,"size":%d,"offset":0},{"base_host_virt_addr":1099511627776,"size":%d,"offset":%d}]`, 512<<20, c.more<<20, 512<<20)
			var size int64
			f.readMemory = func(_ context.Context, _ int, _ []uffdRegion, n int64, _ func(int64) error) (*os.File, error) {
				size = n
				return os.CreateTemp(t.TempDir(), "mem")
			}
			if _, err := f.Snapshot(t.Context(), "sb", distant{diskStore(t), nil}, "s/"); err != nil {
				t.Fatal(err)
			}
			if want := (512 + c.more) << 20; c.reads && size != want || !c.reads && size != 0 {
				t.Errorf("read %d MiB", size>>20)
			}
			asked := createRequests(t, ctl)
			if overAFile := asked[len(asked)-1].MemFilePath != ""; overAFile == c.reads {
				t.Errorf("asked for %+v", asked)
			}
		})
	}
}
