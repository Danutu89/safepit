//go:build linux

package runtime

import (
	"context"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

// What a sandbox tells about itself, one thing per line. The values under
// "random" must be of one sandbox alone.
const whoAmI = `
echo "random urandom $(head -c 32 /dev/urandom | od -An -tx1 | tr -d ' \n')"
echo "random uuid $(cat /proc/sys/kernel/random/uuid)"
echo "random boot_id $(cat /proc/sys/kernel/random/boot_id)"
echo "random temp $(mktemp -u)"
if command -v python3 >/dev/null; then
  echo "random getrandom $(python3 -c 'import os; print(os.getrandom(32).hex())')"
  echo "random python $(python3 -c 'import random; print(random.random())')"
fi
echo "hostname $(hostname)"
echo "id $SAFEPIT_SANDBOX_ID"
echo "mine $MINE"
echo "clock $(date +%s)"
echo "marks $(ls /root/mark-* 2>/dev/null | wc -l)"
touch "/root/mark-$SAFEPIT_SANDBOX_ID"
`

// Sandboxes restored from one template snapshot, at once and one after
// another, share no random number, id, name, environment or file.
func TestRealFirecrackerTemplateIsolation(t *testing.T) {
	f := realFirecracker(t, Options{})
	waitWarm(t, f)
	f.warm.mu.Lock()
	ready := 0
	for _, tpl := range f.warm.templates {
		if tpl.ready {
			ready++
		}
	}
	f.warm.mu.Unlock()
	if ready != 1 {
		t.Fatalf("%d template snapshots are ready, want 1", ready)
	}

	var mu sync.Mutex
	seen := map[string]string{} // random value -> where it was
	one := func(id string) {
		inst, err := f.Create(t.Context(), Spec{ID: id, Env: map[string]string{"MINE": "secret of " + id}})
		if err != nil {
			t.Errorf("%s: %v", id, err)
			return
		}
		defer f.Destroy(t.Context(), id)
		if !inst.GuestTold {
			t.Errorf("%s booted, it was not restored", id)
		}
		r, err := realFCGuest(t, f, id).Exec(t.Context(), proto.ExecRequest{Shell: whoAmI, Cwd: "/"})
		if err != nil || r.ExitCode != 0 {
			t.Errorf("%s: %v %+v", id, err, r)
			return
		}
		got := map[string]string{}
		mu.Lock()
		defer mu.Unlock()
		for line := range strings.Lines(r.Stdout) {
			name, value, _ := strings.Cut(strings.TrimSpace(line), " ")
			if name != "random" {
				got[name] = value
				continue
			}
			kind, value, _ := strings.Cut(value, " ")
			if len(value) < 8 {
				t.Errorf("%s: no value for %s", id, kind)
			}
			if where, ok := seen[value]; ok {
				t.Errorf("%s: %s %s was already in %s", id, kind, value, where)
			}
			seen[value] = id + " " + kind
		}
		for name, want := range map[string]string{"hostname": id, "id": id, "mine": "secret of " + id, "marks": "0"} {
			if got[name] != want {
				t.Errorf("%s: %s is %q, want %q", id, name, got[name], want)
			}
		}
		if clock, err := strconv.ParseFloat(got["clock"], 64); err != nil || math.Abs(clock-float64(time.Now().Unix())) > 5 {
			t.Errorf("%s: its clock is %q", id, got["clock"])
		}
	}
	for round := range 2 {
		var wg sync.WaitGroup
		for i := range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				one(fmt.Sprintf("iso-%d-%d", round, i))
			}()
		}
		wg.Wait()
	}
	if want := 8 * 4; len(seen) < want {
		t.Errorf("only %d random values were compared, want at least %d", len(seen), want)
	}
}

// More memory than 4 GiB makes a VM neither boot every time nor share anything:
// what it has in use after the boot is what its snapshot holds.
func TestRealFirecrackerLargeVMIsRestored(t *testing.T) {
	f := realFirecracker(t, Options{})
	waitWarm(t, f)
	spec := Spec{VCPUs: 4, MemoryMiB: 8192, DiskMiB: 20480}
	for _, id := range []string{"large-boot", "large-one", "large-two"} {
		spec.ID, spec.Env = id, map[string]string{"MINE": id}
		var inst *Instance
		step(t, id, func() (err error) { inst, err = f.Create(t.Context(), spec); return err })
		if want := id != "large-boot"; inst.GuestTold != want {
			t.Fatalf("%s: restored %t, want %t", id, inst.GuestTold, want)
		}
		guest := realFCGuest(t, f, id)
		// Files larger than what lies below the devices would end above 4 GiB.
		r := realShell(t, guest, `
			awk '/^MemTotal/ {print ($2 > 7500000)}' /proc/meminfo
			df -m / | tail -1 | awk '{print ($2 > 18000)}'
			nproc; echo "$MINE"
			mount -o remount,size=6g /dev/shm 2>/dev/null || mount -t tmpfs -o size=6g tmpfs /dev/shm
			dd if=/dev/urandom of=/dev/shm/a bs=1M count=700 2>/dev/null; cp /dev/shm/a /dev/shm/b; cmp /dev/shm/a /dev/shm/b && echo same`)
		if want := "1\n1\n4\n" + id + "\nsame\n"; id == "large-boot" {
			// The node sends the environment to a sandbox that booted.
			if !strings.HasSuffix(r.Stdout, "same\n") {
				t.Fatalf("%s: %+v", id, r)
			}
		} else if r.Stdout != want {
			t.Fatalf("%s: %+v, want %q", id, r, want)
		}
		if err := f.Destroy(t.Context(), id); err != nil {
			t.Fatal(err)
		}
		step(t, "its snapshot", func() error { waitWarm(t, f); return nil })
	}
	key, err := f.warmKey(spec)
	if err != nil {
		t.Fatal(err)
	}
	var mem syscall.Stat_t
	if err := syscall.Stat(filepath.Join(f.warmDir(), key, "snap.mem"), &mem); err != nil {
		t.Fatal(err)
	}
	t.Logf("%d of %d MiB are in the snapshot, %d were expected", mem.Blocks>>11, mem.Size>>20, warmMemory(spec)>>20)
	if mem.Blocks*512 > warmMemory(spec) {
		t.Error("the snapshot has more memory than the node makes sure is free")
	}
}

// reboot=k goes through the keyboard controller, whose driver has nothing to do
// on amd64 (see bootArgs). A guest that restarts still ends its VMM.
func TestRealFirecrackerRebootEndsTheVMM(t *testing.T) {
	f := realFirecracker(t, Options{})
	if _, err := f.Create(t.Context(), Spec{ID: "reboot", MemoryMiB: 256}); err != nil {
		t.Fatal(err)
	}
	in, err := f.get("reboot")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { in.proc.Wait(); close(done) }()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	// No answer comes from a machine that is gone.
	r, err := realFCGuest(t, f, "reboot").Exec(ctx, proto.ExecRequest{Shell: "reboot -f || echo b > /proc/sysrq-trigger", Cwd: "/"})
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatalf("the VMM still runs: %+v %v", r, err)
	}
}

// TEMPORARY: what each argument costs, and how much memory which size needs.
func TestRealFirecrackerProbe(t *testing.T) {
	f := realFirecracker(t, Options{})
	waitWarm(t, f)
	rss := func(id string) int {
		in, err := f.get(id)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := os.ReadFile(fmt.Sprintf("/proc/%d/smaps_rollup", in.proc.(*execProcess).cmd.Process.Pid))
		_, rest, _ := strings.Cut(string(b), "\nRss:")
		var kib int
		fmt.Sscanf(rest, "%d kB", &kib)
		return kib >> 10
	}
	for round := range 4 {
		for i, v := range []struct{ name, args string }{
			{"now", ""},
			{"before", "i8042.noaux=0 i8042.nomux=0 i8042.dumbkbd=0"},
			{"swiotlb", "swiotlb=noforce"},
			{"uarts", "8250.nr_uarts=1"},
			{"all", "swiotlb=noforce 8250.nr_uarts=1"},
		} {
			for _, mem := range []int{512, 8192} {
				id := fmt.Sprintf("p%d-%d-%d", round, i, mem)
				start := time.Now()
				if _, err := f.boot(t.Context(), Spec{ID: id, Name: strings.TrimSpace("x " + v.args), VCPUs: 2, MemoryMiB: mem}, false); err != nil {
					t.Fatal(err)
				}
				took := time.Since(start)
				r := realShell(t, realFCGuest(t, f, id), `dmesg | sed -n 's/^\[ *\([0-9.]*\)\] Run .sbin.guest-agent.*/init \1/p'; dmesg | grep -iE 'software IO TLB|ttyS|AT Raw|i8042' | cut -c1-110; grep MemTotal /proc/meminfo`)
				t.Logf("PROBE %s mem=%d boot=%dms rss=%dMiB %s", v.name, mem, took.Milliseconds(), rss(id), strings.ReplaceAll(r.Stdout, "\n", " | "))
				if err := f.Destroy(t.Context(), id); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	for _, mem := range []int{2048, 8192, 16384, 32768, 49152} {
		spec := Spec{VCPUs: 4, MemoryMiB: mem}
		for i := range 5 {
			spec.ID = fmt.Sprintf("s%d-%d", mem, i)
			start := time.Now()
			inst, err := f.Create(t.Context(), spec)
			if err != nil {
				t.Fatal(err)
			}
			took := time.Since(start)
			t.Logf("PROBE size=%d restored=%t create=%dms rss=%dMiB", mem, inst.GuestTold, took.Milliseconds(), rss(spec.ID))
			if err := f.Destroy(t.Context(), spec.ID); err != nil {
				t.Fatal(err)
			}
			start = time.Now()
			waitWarm(t, f)
			if i == 0 {
				key, _ := f.warmKey(spec)
				var mem syscall.Stat_t
				_ = syscall.Stat(filepath.Join(f.warmDir(), key, "snap.mem"), &mem)
				t.Logf("PROBE size=%d snapshot took %dms, holds %d MiB, estimate %d", spec.MemoryMiB, time.Since(start).Milliseconds(), mem.Blocks>>11, warmMemory(spec)>>20)
			}
		}
	}
}
