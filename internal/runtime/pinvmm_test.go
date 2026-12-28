package runtime

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
)

func TestMovedVCPUsDie(t *testing.T) {
	const vendor, cpuinfo = "sys/class/dmi/id/sys_vendor", "proc/cpuinfo"
	for name, c := range map[string]struct {
		files map[string]string
		want  bool
	}{
		"EC2 with nested virtualization": {map[string]string{vendor: "Amazon EC2\n", cpuinfo: "processor\t: 0\nflags\t\t: fpu vmx hypervisor lahf_lm\n"}, true},
		"EC2 bare metal":                 {map[string]string{vendor: "Amazon EC2\n", cpuinfo: "processor\t: 0\nflags\t\t: fpu vmx lahf_lm\n"}, false},
		"a VM of another cloud":          {map[string]string{vendor: "Microsoft Corporation\n", cpuinfo: "processor\t: 0\nflags\t\t: fpu vmx hypervisor\n"}, false},
		"nothing to read":                {nil, false},
	} {
		root := t.TempDir()
		for p, text := range c.files {
			p = filepath.Join(root, p)
			if err := errors.Join(os.MkdirAll(filepath.Dir(p), 0o755), os.WriteFile(p, []byte(text), 0o644)); err != nil {
				t.Fatal(err)
			}
		}
		if got := movedVCPUsDie(root); got != c.want {
			t.Errorf("%s: %t, want %t", name, got, c.want)
		}
		// It is a reason for a warning. Only the operator turns pinning on.
		for _, on := range []bool{false, true} {
			f := &Firecracker{}
			if f.openPins(root, on); f.pins.on != on {
				t.Errorf("%s: pinned: %t, asked for: %t", name, f.pins.on, on)
			}
		}
	}
}

// pinned notes the VMMs that f pins, and what they had been asked by then.
type pinned struct {
	mu    sync.Mutex
	pids  []int
	asked [][]string
}

func notePins(f *Firecracker, ctl *fakeVMMCtl) *pinned {
	p := &pinned{}
	f.pins.on = true
	f.pins.pin = func(pid int, _ func() uint32) error {
		p.mu.Lock()
		defer p.mu.Unlock()
		var asked []string
		ctl.mu.Lock()
		for _, c := range ctl.calls {
			asked = append(asked, c.Method+" "+c.Path)
		}
		ctl.mu.Unlock()
		p.pids, p.asked = append(p.pids, pid), append(p.asked, asked)
		return nil
	}
	return p
}

// first is what the VMM had been asked when it was first pinned.
func (p *pinned) first(t *testing.T, vmm *fakeVMM) []string {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	i := slices.Index(p.pids, vmm.pid())
	if i < 0 {
		t.Fatalf("VMM %d can move; pinned: %v", vmm.pid(), p.pids)
	}
	return p.asked[i]
}

// Whichever way a VM starts, its VMM gets its CPU before it is asked to make vCPUs.
func TestVMMsArePinned(t *testing.T) {
	before := func(t *testing.T, p *pinned, ctl *fakeVMMCtl) {
		t.Helper()
		vmms := ctl.vmmsCopy()
		if asked := p.first(t, vmms[len(vmms)-1]); slices.Contains(asked, "PUT /snapshot/load") || slices.Contains(asked, "PUT /actions") {
			t.Errorf("pinned after %q, want before the VM is there", asked)
		}
	}
	t.Run("boot and adopt", func(t *testing.T) {
		f, ctl, procs := jailedFake(t)
		p := notePins(f, ctl)
		k := startKept(t, f, ctl)
		before(t, p, ctl)
		g := nextLife(t, f, procs)
		p = notePins(g, ctl)
		if _, err := g.Adopt(t.Context(), Spec{ID: "sb1", DiskMiB: 1, MemoryMiB: 256}, k); err != nil {
			t.Fatal(err)
		}
		p.first(t, ctl.vmmsCopy()[0])
	})
	t.Run("restore", func(t *testing.T) {
		f, ctl := warmFirecracker(t, nil)
		openWarm(t, f)
		waitWarm(t, f)
		p := notePins(f, ctl)
		ctl.takeCalls()
		if inst, err := f.Create(t.Context(), Spec{ID: "sb"}); err != nil || !inst.GuestTold {
			t.Fatalf("not restored: %+v, %v", inst, err)
		}
		before(t, p, ctl)
	})
	t.Run("not asked for", func(t *testing.T) {
		f, ctl, _ := jailedFake(t)
		p := notePins(f, ctl)
		f.pins.on = false
		startKept(t, f, ctl)
		if len(p.pids) != 0 {
			t.Errorf("pinned %v", p.pids)
		}
	})
}
