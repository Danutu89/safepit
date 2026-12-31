package runtime

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestSafeRestores(t *testing.T) {
	const metal = "processor\t: 0\nflags\t\t: fpu vme vmx ept\n\nprocessor\t: 1\nflags\t\t: fpu vme vmx ept\n"
	const vm = "processor\t: 0\nflags\t\t: fpu vme vmx hypervisor ept\n"
	dell := map[string]string{"proc/cpuinfo": metal, "sys/class/dmi/id/sys_vendor": "Dell Inc.\n", "sys/class/dmi/id/product_name": "PowerEdge R640\n", "sys/class/dmi/id/bios_vendor": "Dell Inc.\n"}
	with := func(changes ...string) map[string]string {
		m := map[string]string{}
		for k, v := range dell {
			m[k] = v
		}
		for i := 0; i < len(changes); i += 2 {
			m[changes[i]] = changes[i+1]
		}
		return m
	}
	for name, c := range map[string]struct {
		arch  string
		files map[string]string
		want  int
	}{
		"a server":                              {"amd64", dell, 12},
		"a metal instance of a cloud":           {"amd64", with("sys/class/dmi/id/sys_vendor", "Amazon EC2", "sys/class/dmi/id/product_name", "m5.metal"), 12},
		"a VM":                                  {"amd64", with("proc/cpuinfo", vm), 1},
		"a VM that hides the flag":              {"amd64", with("sys/class/dmi/id/sys_vendor", "QEMU", "sys/class/dmi/id/product_name", "Standard PC (Q35 + ICH9, 2009)"), 1},
		"a VM with the name of a real computer": {"amd64", with("sys/class/dmi/id/bios_vendor", "Proxmox distribution of EDK II"), 1},
		"Azure":                                 {"amd64", with("sys/class/dmi/id/sys_vendor", "Microsoft Corporation", "sys/class/dmi/id/product_name", "Virtual Machine"), 1},
		"Xen":                                   {"amd64", with("sys/hypervisor/type", "xen\n"), 1},
		"no firmware to read":                   {"amd64", map[string]string{"proc/cpuinfo": metal}, 1},
		"no model":                              {"amd64", with("sys/class/dmi/id/product_name", "\n"), 1},
		"no flags":                              {"amd64", with("proc/cpuinfo", "processor\t: 0\n"), 1},
		"nothing to read":                       {"amd64", nil, 1},
		"arm64":                                 {"arm64", dell, 1},
	} {
		root := t.TempDir()
		for p, text := range c.files {
			p = filepath.Join(root, p)
			if err := errors.Join(os.MkdirAll(filepath.Dir(p), 0o755), os.WriteFile(p, []byte(text), 0o644)); err != nil {
				t.Fatal(err)
			}
		}
		if got, why := safeRestores(c.arch, root, 24); got != c.want || why == "" {
			t.Errorf("%s: %d loads at once (%s), want %d", name, got, why, c.want)
		}
	}
}

// restoring creates n sandboxes from one template snapshot at once.
func createAtOnce(t *testing.T, f *Firecracker, n int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			inst, err := f.Create(ctx, Spec{ID: fmt.Sprintf("sb%d", i)})
			if err != nil {
				t.Errorf("sb%d: %v", i, err)
			} else if !inst.GuestTold {
				t.Errorf("sb%d booted", i)
			}
		}()
	}
	wg.Wait()
}

// When the VMM maps the memory file, its guest runs on memory that is not there
// yet: until it answers, it counts as a load.
func TestLoadsWithoutFilledMemoryTakeTurnsUntilTheGuestAnswers(t *testing.T) {
	for _, loads := range []int{1, 3} {
		t.Run(fmt.Sprint(loads), func(t *testing.T) {
			var counting atomic.Bool
			var mu sync.Mutex
			running, most := 0, 0
			started := map[*fakeVMM]bool{}
			f, ctl := warmFirecracker(t, func(v *fakeVMM, r *http.Request) {
				if !counting.Load() || r.URL.Path != "/healthz" {
					return
				}
				mu.Lock()
				first := !started[v]
				started[v] = true
				if first {
					running++
					most = max(most, running)
				}
				mu.Unlock()
				if first {
					time.Sleep(20 * time.Millisecond) // the others get their chance
					mu.Lock()
					running--
					mu.Unlock()
				}
			})
			_ = ctl
			f.restores.open(loads, 2)
			openWarm(t, f)
			waitWarm(t, f)
			counting.Store(true)
			createAtOnce(t, f, 8)
			if most != loads {
				t.Errorf("%d guests started at once, want %d", most, loads)
			}
		})
	}
}

// Filling the memory of a VM, the copy of its disk and the start of its guest
// don't hold up the load of the next one, even where loads take turns.
func TestALoadDoesNotWaitForTheMemoryOfAnother(t *testing.T) {
	f, ctl := warmFirecracker(t, nil)
	f.restores.open(1, 2)
	var loading, mostLoads, filling, mostFills atomic.Int32
	raise := func(now, most *atomic.Int32) {
		n := now.Add(1)
		for m := most.Load(); n > m && !most.CompareAndSwap(m, n); m = most.Load() {
		}
	}
	ctl.onLoad = func() {
		raise(&loading, &mostLoads)
		time.Sleep(5 * time.Millisecond)
		loading.Add(-1)
	}
	both := make(chan struct{})
	var second sync.Once
	f.fillMemory = func(ctx context.Context, _ *net.UnixListener, mem *os.File, _ int) error {
		raise(&filling, &mostFills)
		defer filling.Add(-1)
		if filling.Load() == 2 {
			second.Do(func() { close(both) })
		}
		select {
		case <-both:
			return nil
		case <-time.After(5 * time.Second):
			return errors.New("no other sandbox loads while the memory of this one is filled")
		}
	}
	openWarm(t, f)
	waitWarm(t, f)
	createAtOnce(t, f, 8)
	if mostLoads.Load() != 1 || mostFills.Load() != 2 {
		t.Errorf("%d loads and %d fills at once, want 1 and 2", mostLoads.Load(), mostFills.Load())
	}
}

// A load or a fill that fails, and a client that leaves, give their turn back.
func TestFailedRestoresGiveTheirTurnBack(t *testing.T) {
	f, ctl := warmFirecracker(t, nil)
	f.restores.open(1, 1)
	var fail atomic.Value
	fail.Store("")
	ctl.refuse = func(path string) bool { return path == "/snapshot/load" && fail.Load() == "load" }
	f.fillMemory = func(ctx context.Context, _ *net.UnixListener, _ *os.File, _ int) error {
		if fail.Load() == "fill" {
			return errors.New("no memory")
		}
		return ctx.Err()
	}
	openWarm(t, f)
	waitWarm(t, f)
	for i, what := range []string{"load", "fill"} {
		fail.Store(what)
		// It boots instead, and the snapshot goes: the next one is made again.
		if _, err := f.Create(t.Context(), Spec{ID: "failed" + what}); err != nil {
			t.Fatalf("%d: %v", i, err)
		}
		fail.Store("")
		if len(f.restores.loads) != 0 || len(f.restores.fills) != 0 {
			t.Fatalf("after a failed %s: %d loads and %d fills never ended", what, len(f.restores.loads), len(f.restores.fills))
		}
		waitWarm(t, f)
	}

	leave, err := f.restores.load(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if _, err := f.restores.load(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("a second load: %v", err)
	}
	leave()
	leave()
	if leave, err = f.restores.load(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(f.restores.loads) != 1 {
		t.Error("leaving twice gave two turns back")
	}
	leave()
}

func TestBareMetalRestores(t *testing.T) {
	for cpus, want := range map[int]int{1: 4, 8: 4, 12: 6, 32: 16, 128: 16} {
		if got := bareMetalRestores(cpus); got != want {
			t.Errorf("%d CPUs: %d, want %d", cpus, got, want)
		}
	}
}

func TestMemoryFills(t *testing.T) {
	for cpus, want := range map[int]int{1: 2, 4: 2, 16: 4, 128: 8} {
		if got := memoryFills(cpus); got != want {
			t.Errorf("%d CPUs: %d, want %d", cpus, got, want)
		}
	}
	if strings.ToLower(strings.Join(virtualMachines, "")) != strings.Join(virtualMachines, "") {
		t.Error("the names of VMs are compared in lower case")
	}
}
