//go:build linux

package runtime

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

// realReady waits for n ready VMs of the size of spec, which it creates once so
// that the node knows it.
func realReady(t *testing.T, f *Firecracker, spec Spec, n int) {
	t.Helper()
	ready := func() int {
		st, _ := f.ReadyVMs()
		for _, s := range st.Sizes {
			if s.MemoryMiB == effectiveMemoryMiB(spec) && s.DiskMiB == effectiveDiskMiB(spec) {
				return s.VMs
			}
		}
		return 0
	}
	waitWarm(t, f)
	spec.ID = "size"
	if _, err := f.Create(t.Context(), spec); err != nil {
		t.Fatal(err)
	}
	if err := f.Destroy(t.Context(), spec.ID); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(time.Minute); ready() < n; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			st, _ := f.ReadyVMs()
			t.Fatalf("%d ready VMs, want %d: %+v", ready(), n, st)
		}
	}
}

// Ready VMs are copies of one VM that waited, all of them, with the same random
// generator. The sandboxes made from them share nothing, neither with each other
// nor with those restored when there are none left.
func TestRealFirecrackerReadyVMIsolation(t *testing.T) {
	f := realFirecracker(t, Options{ReadyVMs: 6})
	realReady(t, f, Spec{}, 6)
	stopFilling(f)
	time.Sleep(3 * time.Second) // their clocks stand still
	before, _ := f.ReadyVMs()
	testRealIsolation(t, f)
	if st, _ := f.ReadyVMs(); st.Served-before.Served != 6 || st.Missed-before.Missed != 2 {
		t.Errorf("%+v, before %+v: want 6 sandboxes made from ready VMs and 2 not", st, before)
	}
}

// What a ready VM holds and saves, and that its VMM is the first to go when the
// machine is out of memory, but no longer once it is a sandbox.
func TestRealFirecrackerReadyVMs(t *testing.T) {
	f := realFirecracker(t, Options{ReadyVMs: 6, ReadyMemoryMiB: 4096})
	b, err := os.ReadFile("/proc/self/oom_score_adj")
	if err != nil {
		t.Fatal(err)
	}
	own := strings.TrimSpace(string(b))
	score := func(in *fcInst) string {
		b, err := os.ReadFile(oomScoreFile(in.proc.(*execProcess).pid()))
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(b))
	}
	specs := []Spec{{}, {MemoryMiB: 8192, VCPUs: 4}}
	for _, spec := range specs {
		realReady(t, f, spec, 3)
	}
	stopFilling(f)
	for _, id := range readyIDs(f) {
		in, err := f.get(id)
		if err != nil {
			t.Fatal(err)
		}
		if got := score(in); got != readyOOMScore {
			t.Errorf("the OOM score of a ready VMM is %s, want %s", got, readyOOMScore)
		}
		t.Logf("a ready VM of %d MiB holds %d MiB", effectiveMemoryMiB(in.spec), vmmMemory(in)>>20)
	}
	for _, spec := range specs {
		for i := range 5 {
			spec.ID = fmt.Sprintf("sb-%d-%d", spec.MemoryMiB, i)
			before, _ := f.ReadyVMs()
			start := time.Now()
			if _, err := f.Create(t.Context(), spec); err != nil {
				t.Fatal(err)
			}
			took := time.Since(start)
			after, _ := f.ReadyVMs()
			ready := after.Served > before.Served
			t.Logf("create, %d MiB, from a ready VM %t: %v", effectiveMemoryMiB(spec), ready, took.Round(100*time.Microsecond))
			if ready != (i < 3) {
				t.Errorf("%s: from a ready VM %t", spec.ID, ready)
			}
			in, err := f.get(spec.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got := score(in); got != own {
				t.Errorf("the OOM score of a sandbox is %s, want %s", got, own)
			}
			if r := realShell(t, realFCGuest(t, f, spec.ID), "hostname"); r.Stdout != spec.ID+"\n" {
				t.Errorf("%s: %+v", spec.ID, r)
			}
		}
	}
}
