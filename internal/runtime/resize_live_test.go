package runtime

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/Danutu89/safepit/internal/snapshot"
)

func TestVMBootsWithRoomToGrow(t *testing.T) {
	f, v := liveFake(t, 6, 2048)
	if v.vm.VCPUCount != 6 || v.vm.MemSizeMiB != 512 || v.mem != (fcHotplugMemory{TotalSizeMiB: 1536, BlockSizeMiB: 2, SlotSizeMiB: 128}) {
		t.Fatalf("the VM has %+v and %+v", v.vm, v.mem)
	}
	if got := v.file("cpu.max"); got != "200000 100000" {
		t.Fatalf("cpu.max %q lets it use more than its size", got)
	}
	spec := Spec{VCPUs: 2, MemoryMiB: 512}
	if got := f.liveArgs(spec); got != " maxcpus=2 memhp_default_state=online_movable" {
		t.Fatalf("kernel arguments %q", got)
	}
	// One that is as large as they get, and one with little memory.
	if got := f.liveArgs(Spec{VCPUs: 8, MemoryMiB: 4096}); got != "" || f.bootVCPUs(Spec{VCPUs: 8}) != 8 {
		t.Fatalf("a large one boots with %q and %d vCPUs", got, f.bootVCPUs(Spec{VCPUs: 8}))
	}
	if got := f.hotplugMemory(Spec{MemoryMiB: 150}); got != (fcHotplugMemory{TotalSizeMiB: 512, BlockSizeMiB: 2, SlotSizeMiB: 128}) {
		t.Fatalf("150 MiB can grow by %+v", got)
	}
	if got := f.hotplugMemory(Spec{MemoryMiB: 1930}); got != nil {
		t.Fatalf("less than a slot: %+v", got)
	}
	f.live.cpus = 4
	if got := f.bootVCPUs(spec); got != 4 {
		t.Fatalf("%d vCPUs on a machine of 4", got)
	}
}

// Whatever a node that doesn't ask for it did, it still does: its snapshots of
// before stay good, too.
func TestNothingChangesWithoutLiveResize(t *testing.T) {
	f, ctl, _ := jailedFake(t)
	f.FirecrackerVersion = "Firecracker v1.19.0"
	f.Binary = f.KernelPath // a file that is there
	key, err := f.warmKey(Spec{})
	if err != nil {
		t.Fatal(err)
	}
	f.openLive(0, 0)
	if f.liveShape(Spec{}) != "" || f.liveArgs(Spec{}) != "" {
		t.Fatal("a VM can grow")
	}
	if _, err := f.Create(t.Context(), Spec{ID: "sb1", DiskMiB: 1}); err != nil {
		t.Fatal(err)
	}
	for _, c := range ctl.takeCalls() {
		if strings.HasPrefix(c.Path, "/hotplug") || strings.HasPrefix(c.Path, "/pmem") || strings.Contains(c.Body, "maxcpus") {
			t.Errorf("%+v", c)
		}
	}
	for _, err := range []error{f.ResizeCPUs(t.Context(), "sb1", 1), f.ResizeMemory(t.Context(), "sb1", 1024)} {
		if !errors.Is(err, ErrNoLiveResize) {
			t.Errorf("resized: %v", err)
		}
	}
	f.live = fcLive{maxVCPUs: 6, cpus: 64}
	cpus, _ := f.warmKey(Spec{})
	f.live = fcLive{maxMemoryMiB: 1 << 14}
	memory, _ := f.warmKey(Spec{})
	if keys := []string{key, cpus, memory}; len(slices.Compact(slices.Sorted(slices.Values(keys)))) != 3 {
		t.Fatalf("other VMs, the same snapshot: %v", keys)
	}

	f.live, f.FirecrackerVersion = fcLive{}, "Firecracker v1.18.0"
	if f.openLive(4, 4096); f.live.maxVCPUs != 4 || f.live.maxMemoryMiB != 0 {
		t.Fatalf("an older Firecracker: %+v", f.live)
	}
	f.live, f.Jailer = fcLive{}, ""
	if f.openLive(4, 4096); f.live != (fcLive{}) {
		t.Fatalf("without the jailer: %+v", f.live)
	}
}

func TestResizeCPUsWhileItRuns(t *testing.T) {
	f, v := liveFake(t, 6, 0)
	size := func() int { in, _ := f.get("sb1"); return f.specOf(in).VCPUs }
	for _, to := range []int{5, 5, 1, 6, 2} {
		if err := f.ResizeCPUs(t.Context(), "sb1", to); err != nil {
			t.Fatalf("%d: %v", to, err)
		}
		if v.online != to || size() != to || v.file("cpu.max") != strconv.Itoa(to)+"00000 100000" {
			t.Fatalf("%d online, %d in the spec, cpu.max %q; want %d", v.online, size(), v.file("cpu.max"), to)
		}
	}
	// While the guest changes them, it may use the larger number.
	if want := []string{"500000 100000", "500000 100000", "600000 100000", "600000 100000"}; !slices.Equal(v.cpuMax, want) {
		t.Fatalf("cpu.max was %q, want %q", v.cpuMax, want)
	}
	for _, to := range []int{0, -1, 7} {
		if err := f.ResizeCPUs(t.Context(), "sb1", to); !errors.Is(err, ErrNoLiveResize) {
			t.Fatalf("%d: %v", to, err)
		}
	}
	if err := f.ResizeCPUs(t.Context(), "sb9", 2); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	if err := f.Pause(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	if err := f.ResizeCPUs(t.Context(), "sb1", 3); !errors.Is(err, ErrNoLiveResize) {
		t.Fatalf("paused: %v", err)
	}
}

func TestResizeCPUsThatFailsChangesNothing(t *testing.T) {
	for name, breaks := range map[string]func(*testing.T, *liveVMM){
		"a guest that does nothing": func(_ *testing.T, v *liveVMM) { v.stuck = true },
		"an old agent":              func(_ *testing.T, v *liveVMM) { v.oldAgent = true },
		"no cgroup": func(t *testing.T, v *liveVMM) {
			if err := os.RemoveAll(v.cgroup); err != nil {
				t.Fatal(err)
			}
		},
	} {
		for _, to := range []int{1, 4} {
			t.Run(name+" "+strconv.Itoa(to), func(t *testing.T) {
				f, v := liveFake(t, 6, 0)
				breaks(t, v)
				if err := f.ResizeCPUs(t.Context(), "sb1", to); err == nil {
					t.Fatal("it worked")
				}
				in, _ := f.get("sb1")
				if f.specOf(in).VCPUs != 2 || v.online != 2 {
					t.Fatalf("%d vCPUs in the spec, %d online", f.specOf(in).VCPUs, v.online)
				}
				if got := v.file("cpu.max"); got != "" && got != "200000 100000" {
					t.Fatalf("cpu.max is %q", got)
				}
			})
		}
	}
}

func TestResizeMemoryWhileItRuns(t *testing.T) {
	f, v := liveFake(t, 0, 2048)
	in, _ := f.get("sb1")
	resize := func(to int) {
		t.Helper()
		if err := f.ResizeMemory(t.Context(), "sb1", to); err != nil {
			t.Fatalf("%d: %v", to, err)
		}
		spec := Spec{MemoryMiB: to}
		if v.plugged != to-512 || f.specOf(in).MemoryMiB != to || v.file("memory.max") != strconv.FormatInt(fcMemoryMaxBytes(spec), 10) ||
			v.file("memory.high") != strconv.FormatInt(effectiveMemoryLimitBytes(spec), 10) {
			t.Fatalf("%d: %d plugged, %d in the spec, limits %s and %s", to, v.plugged, f.specOf(in).MemoryMiB, v.file("memory.max"), v.file("memory.high"))
		}
	}
	const extra = fcCgroupMemExtra + fcWriteRoomMiB
	resize(2048)
	resize(2048)
	resize(1024)
	resize(512)
	// The limit goes up before the guest gets more, and down after it gave it back.
	if want := []int{2048 + extra, 2048 + extra, 1024 + extra}; !slices.Equal(v.limits, want) {
		t.Fatalf("limits at each step %v, want %v", v.limits, want)
	}
	for _, to := range []int{256, 2052, 514} {
		if err := f.ResizeMemory(t.Context(), "sb1", to); !errors.Is(err, ErrNoLiveResize) {
			t.Fatalf("%d MiB: %v", to, err)
		}
	}
	// The file of a fork that still reads it has its place too.
	resize(1024)
	in.memFiles = 1
	if err := f.ResizeMemory(t.Context(), "sb1", 2048); err != nil {
		t.Fatal(err)
	}
	if got := v.limitMiB(); got != 2*2048+extra {
		t.Fatalf("memory.max %d MiB with a memory file", got)
	}
	in.memFiles = 0
	resize(512)

	// The next node finds the same VM, and can go on.
	store, err := snapshot.NewDisk(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	resize(1536)
	m, err := f.Snapshot(t.Context(), "sb1", store, "s/")
	if err != nil || m.MemoryMiB != 1536 {
		t.Fatalf("the snapshot says %+v, %v", m, err)
	}
}

func TestResizeMemoryThatFailsChangesNothing(t *testing.T) {
	const extra = fcCgroupMemExtra + fcWriteRoomMiB
	for name, tc := range map[string]struct {
		breaks         func(*testing.T, *liveVMM)
		to             int
		plugged, limit int
	}{
		"a guest that takes only a part": {func(_ *testing.T, v *liveVMM) { v.most = 700 }, 2048, 512, 1024 + extra},
		"a guest that keeps some":        {func(_ *testing.T, v *liveVMM) { v.least = 128 }, 512, 512, 1024 + extra},
		// It holds more than it had: the limit stays where that fits.
		"a guest that takes and keeps": {func(_ *testing.T, v *liveVMM) { v.most, v.least = 700, 600 }, 2048, 600, 2048 + extra},
		"a cgroup that takes no limit": {func(t *testing.T, v *liveVMM) {
			p := filepath.Join(v.cgroup, "memory.max")
			if err := errors.Join(os.Remove(p), os.Mkdir(p, 0o755)); err != nil {
				t.Fatal(err)
			}
		}, 2048, 512, 0},
		"the same with less": {func(t *testing.T, v *liveVMM) {
			p := filepath.Join(v.cgroup, "memory.max")
			if err := errors.Join(os.Remove(p), os.Mkdir(p, 0o755)); err != nil {
				t.Fatal(err)
			}
		}, 512, 512, 0},
	} {
		t.Run(name, func(t *testing.T) {
			f, v := liveFake(t, 0, 2048)
			if err := f.ResizeMemory(t.Context(), "sb1", 1024); err != nil {
				t.Fatal(err)
			}
			tc.breaks(t, v)
			if err := f.ResizeMemory(t.Context(), "sb1", tc.to); err == nil || errors.Is(err, ErrNoLiveResize) {
				t.Fatalf("got %v", err)
			}
			in, _ := f.get("sb1")
			if got := f.specOf(in).MemoryMiB; got != 1024 || v.plugged != tc.plugged || v.requested != 512 || v.limitMiB() != tc.limit {
				t.Fatalf("%d MiB in the spec, %d of %d plugged, limit %d; want 1024, %d of 512, %d", got, v.plugged, v.requested, v.limitMiB(), tc.plugged, tc.limit)
			}
		})
	}
}

// A VM of before has no such device, and gets a restart as it always did.
func TestResizeMemoryWithoutTheDevice(t *testing.T) {
	f, _ := liveFake(t, 4, 0)
	f.live.maxMemoryMiB = 4096
	if err := f.ResizeMemory(t.Context(), "sb1", 1024); !errors.Is(err, ErrNoLiveResize) {
		t.Fatal(err)
	}
}

func TestBurstCPUs(t *testing.T) {
	f, v := liveFake(t, 6, 0)
	for _, c := range [][2]int{{4, 4}, {32, 6}} {
		got, err := f.BurstCPUs(t.Context(), "sb1", c[0])
		if err != nil || got != c[1] || v.online != c[1] {
			t.Fatalf("%d: %d with %d online, %v", c[0], got, v.online, err)
		}
	}
	in, _ := f.get("sb1")
	if f.specOf(in).VCPUs != 2 || v.file("cpu.max") != "200000 100000" {
		t.Fatalf("it has another size: %+v, cpu.max %q", f.specOf(in), v.file("cpu.max"))
	}
	if _, err := f.BurstCPUs(t.Context(), "sb1", 2); !errors.Is(err, ErrNoLiveResize) {
		t.Fatalf("its own size: %v", err)
	}
	if err := f.ResizeCPUs(t.Context(), "sb1", 4); err != nil || v.online != 4 || v.file("cpu.weight") != "200" {
		t.Fatalf("resized after that: %d online, cpu.weight %q, %v", v.online, v.file("cpu.weight"), err)
	}
	v.stuck = true
	if _, err := f.BurstCPUs(t.Context(), "sb1", 6); err == nil || errors.Is(err, ErrNoLiveResize) {
		t.Fatalf("the guest did nothing: %v", err)
	}
	f, _ = liveFake(t, 0, 2048)
	if _, err := f.BurstCPUs(t.Context(), "sb1", 6); !errors.Is(err, ErrNoLiveResize) {
		t.Fatalf("VMs that can't grow: %v", err)
	}
}
