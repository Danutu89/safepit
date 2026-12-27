//go:build linux

package runtime

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/snapshot"
)

// TEMPORARY, for the figures of docs/PERFORMANCE.md: not to be merged.

func TestRealFirecrackerMeasureReportingCost(t *testing.T) {
	a := realFirecracker(t, Options{NoTemplateSnapshots: true})
	b := realFirecracker(t, Options{NoTemplateSnapshots: true, NoFreePageReporting: true})
	for round := range 2 {
		for _, c := range []struct {
			name string
			f    *Firecracker
		}{{"on", a}, {"off", b}} {
			id := fmt.Sprintf("cost%s%d", c.name, round)
			if _, err := c.f.Create(t.Context(), Spec{ID: id, VCPUs: 2, MemoryMiB: 4096}); err != nil {
				t.Fatal(err)
			}
			g := realFCGuest(t, c.f, id)
			for _, load := range []struct{ name, script string }{
				{"1 GiB, freed and taken again at once", `for i in $(seq 12); do dd if=/dev/zero of=/dev/null bs=1G count=1 2>/dev/null; done`},
				{"1 GiB, 3 s between", `for i in $(seq 3); do dd if=/dev/zero of=/dev/null bs=1G count=1 2>/dev/null; sleep 3; done`},
				{"processes", `for i in $(seq 1500); do /bin/true; done`},
				{"idle 5 s", `sleep 5`},
			} {
				cpu, from := vmmCPU(t, c.f, id), time.Now()
				if r := realShell(t, g, load.script); r.ExitCode != 0 {
					t.Fatalf("%+v", r)
				}
				t.Logf("MEASURE reporting %s, %s: %s, CPU %s", c.name, load.name, time.Since(from).Round(time.Millisecond), vmmCPU(t, c.f, id)-cpu)
			}
			if err := c.f.Destroy(t.Context(), id); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// The page cache of a sandbox that sleeps: what it costs in the snapshot, and
// what it saves the first command.
func TestRealFirecrackerMeasureDropCaches(t *testing.T) {
	f := realFirecracker(t, Options{NoTemplateSnapshots: true})
	store, err := snapshot.NewDisk(f.DataDir + "/store")
	if err != nil {
		t.Fatal(err)
	}
	const work = `cat $(find /usr/bin /usr/lib /root -xdev -type f) > /dev/null; git --version > /dev/null`
	for i, c := range []struct{ name, before string }{
		{"cache kept", ""},
		{"dropped, asleep at once", "sync; echo 3 > /proc/sys/vm/drop_caches"},
		{"dropped, asleep after 12 s", "sync; echo 3 > /proc/sys/vm/drop_caches; sleep 12"},
	} {
		spec := Spec{ID: fmt.Sprintf("cache%d", i), VCPUs: 2, MemoryMiB: 2048}
		if _, err := f.Create(t.Context(), spec); err != nil {
			t.Fatal(err)
		}
		g := realFCGuest(t, f, spec.ID)
		realShell(t, g, "dd if=/dev/urandom of=/root/project bs=1M count=600 2>/dev/null; sync; "+work+"; "+work)
		from := time.Now()
		if c.before != "" {
			realShell(t, g, c.before)
		}
		dropped, held := time.Since(from), residentMiB(t, f, spec.ID)
		from = time.Now()
		m, err := f.Hibernate(t.Context(), spec.ID, store, spec.ID+"/")
		if err != nil {
			t.Fatal(err)
		}
		slept := time.Since(from)
		if err := f.Destroy(t.Context(), spec.ID); err != nil {
			t.Fatal(err)
		}
		blob, err := store.LocalPath(m.Part("mem"))
		if err != nil {
			t.Fatal(err)
		}
		mem := onHostMiB(t, blob)
		from = time.Now()
		if _, err := f.Wake(t.Context(), spec, store, m); err != nil {
			t.Fatal(err)
		}
		woke := time.Since(from)
		g = realFCGuest(t, f, spec.ID)
		took := func(script string) time.Duration {
			from := time.Now()
			realShell(t, g, script)
			return time.Since(from).Round(time.Millisecond)
		}
		t.Logf("MEASURE %s (%s): resident %d MiB, memory file %d MiB, hibernate %s, wake %s, first git --version %s, first read of all files %s, second %s",
			c.name, dropped.Round(time.Millisecond), held, mem, slept.Round(time.Millisecond), woke.Round(time.Millisecond),
			took("git --version"), took(work), took(work))
		if err := f.Destroy(context.Background(), spec.ID); err != nil {
			t.Fatal(err)
		}
	}
}

// Using freed memory again where the VMM maps the memory file.
func TestRealFirecrackerMeasureReuseAfterMappedWake(t *testing.T) {
	for _, off := range []bool{false, true} {
		f := realFirecracker(t, Options{NoTemplateSnapshots: true, NoFreePageReporting: off})
		store, err := snapshot.NewDisk(f.DataDir + "/store")
		if err != nil {
			t.Fatal(err)
		}
		spec := Spec{ID: fmt.Sprintf("mapped%t", off), VCPUs: 2, MemoryMiB: 8192}
		if _, err := f.Create(t.Context(), spec); err != nil {
			t.Fatal(err)
		}
		reuse := func(when string) {
			u := memoryUser{t, realFCGuest(t, f, spec.ID), spec.ID}
			var took []time.Duration
			for range 3 {
				u.free()
				time.Sleep(12 * time.Second)
				from := time.Now()
				u.fill(3072)
				took = append(took, time.Since(from).Round(time.Millisecond))
			}
			t.Logf("MEASURE no reporting %t, %s: 3 GiB written again after 12 s: %v", off, when, took)
		}
		memoryUser{t, realFCGuest(t, f, spec.ID), spec.ID}.fill(3072)
		reuse("booted")
		m, err := f.Hibernate(t.Context(), spec.ID, store, "h/")
		if err != nil {
			t.Fatal(err)
		}
		if err := f.Destroy(t.Context(), spec.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := f.Wake(t.Context(), spec, store, m); err != nil {
			t.Fatal(err)
		}
		memoryUser{t, realFCGuest(t, f, spec.ID), spec.ID}.check(3072)
		reuse("woken, memory mapped")
		if err := f.Destroy(t.Context(), spec.ID); err != nil {
			t.Fatal(err)
		}
		if blob, err := store.LocalPath(m.Part("mem")); err == nil {
			_ = os.Remove(blob)
		}
	}
}
