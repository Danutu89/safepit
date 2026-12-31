//go:build linux

package runtime

import (
	"context"
	"testing"
	"time"
)

// A guest that writes files much bigger than its memory, faster than the disk
// takes them, waits for the disk. Without memory.high the kernel killed its VMM,
// also when the guest used hardly any memory. A fast disk hides that.
func TestRealFirecrackerWritesMoreThanItsMemory(t *testing.T) {
	f := realFirecracker(t, Options{})
	waitWarm(t, f)
	for _, spec := range []Spec{{ID: "wrsmall", DiskMiB: 8192}, {ID: "wrlarge", MemoryMiB: 1024, VCPUs: 2, DiskMiB: 8192}} {
		if _, err := f.Create(t.Context(), spec); err != nil {
			t.Fatal(err)
		}
		c := realFCGuest(t, f, spec.ID)
		// Its own memory is nearly full too.
		if r := realShell(t, c, `mount -o remount,size=90% /dev/shm 2>/dev/null || mount -t tmpfs -o size=90% tmpfs /dev/shm
			head -c $(($(awk '/MemAvailable/ {print $2}' /proc/meminfo) * 700)) /dev/zero | tr '\0' x > /dev/shm/full`); r.ExitCode != 0 {
			t.Fatalf("%s: %+v", spec.ID, r)
		}
		from := time.Now()
		if r := realShell(t, c, "head -c 1500M /dev/zero > /root/large && sync && stat -c %s /root/large"); r.ExitCode != 0 || r.Stdout != "1572864000\n" {
			t.Fatalf("%s: %+v", spec.ID, r)
		}
		t.Logf("%s: 1500 MiB in %s", spec.ID, time.Since(from).Round(time.Millisecond))
		if err := f.Destroy(context.Background(), spec.ID); err != nil {
			t.Fatal(err)
		}
	}
}
