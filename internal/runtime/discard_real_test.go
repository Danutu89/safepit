//go:build linux

package runtime

import (
	"context"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/guest"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/snapshot"
)

func onHostMiB(t *testing.T, path string) int64 {
	t.Helper()
	var st syscall.Stat_t
	if err := syscall.Stat(path, &st); err != nil {
		t.Fatal(err)
	}
	return st.Blocks >> 11
}

// everything is a hash of what the template and the test put on the disk, read
// from the disk and not from memory.
const everything = `sync; echo 3 > /proc/sys/vm/drop_caches
	find /usr /etc /root /var/lib -xdev -type f -print0 | sort -z | xargs -0 sha256sum | sha256sum`

func realTrim(t *testing.T, name string, c *guest.Client) proto.TrimResponse {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	from := time.Now()
	res, err := c.Trim(ctx, proto.TrimRequest{})
	if err != nil || !res.Supported || !res.Done {
		t.Fatalf("%s: %+v %v", name, res, err)
	}
	t.Logf("%s: %s for %d MiB of free blocks", name, time.Since(from).Round(100*time.Microsecond), res.Bytes>>20)
	return res
}

// What a guest deletes goes back to the host once it is trimmed, in a sandbox
// that booted, in one from the template's snapshot and in one from a ready VM,
// and nothing else does: all files are the same after it, and after a hibernation, a wake and a fork.
func TestRealFirecrackerTrimGivesTheDiskBack(t *testing.T) {
	t.Parallel() // small guests, next to those of besideOthers
	f := realFirecracker(t, Options{})
	waitWarm(t, f)
	for name, c := range map[string]struct {
		spec     Spec
		restored bool
		ready    bool
	}{
		"booted":   {Spec{ID: "trimboot", MemoryMiB: 768, DiskMiB: 40960}, false, false},
		"restored": {Spec{ID: "trimwarm"}, true, false},
		"ready":    {Spec{ID: "trimready"}, true, true},
	} {
		t.Run(name, func(t *testing.T) {
			f, spec := f, c.spec
			if c.ready {
				f = realFirecracker(t, Options{ReadyVMs: 1})
				realReady(t, f, spec, 1)
				stopFilling(f)
			}
			id := spec.ID
			inst, err := f.Create(t.Context(), spec)
			if err != nil {
				t.Fatal(err)
			}
			if vm := f.vmName(id); strings.HasPrefix(vm, readyPrefix) != c.ready {
				t.Fatalf("the sandbox is the VM %s", vm)
			}
			disk := f.layout(id).hostPath("rootfs.ext4")
			destroyed := false
			defer func() {
				if !destroyed {
					f.Destroy(context.Background(), id)
				}
			}()
			if inst.GuestTold != c.restored {
				t.Fatalf("restored %t, want %t", inst.GuestTold, c.restored)
			}
			src := realFCGuest(t, f, id)
			shell := func(c *guest.Client, script string) string {
				t.Helper()
				r := realShell(t, c, script)
				if r.ExitCode != 0 {
					t.Fatalf("%+v", r)
				}
				return r.Stdout
			}
			// After a boot the kernel goes on to fill the inode tables of the
			// filesystem that grew, with zeros that take space on the host. The
			// template's snapshot has that behind it. Now, and not in between.
			booted := onHostMiB(t, disk)
			step(t, "inode tables", func() error {
				shell(src, `mount -o remount,init_itable=0 /
					n=0; while grep -qx ext4lazyinit /proc/[0-9]*/comm 2>/dev/null; do
						n=$((n+1)); [ $n -lt 900 ] || { echo "ext4lazyinit still runs" >&2; exit 1; }; sleep 0.1
					done; sync`)
				return nil
			})
			fresh := onHostMiB(t, disk)
			realTrim(t, "trim of a new disk", src)
			// Files of the template go too: holes where its image has data.
			shell(src, `dd if=/dev/urandom of=/root/kept bs=1M count=20 2>/dev/null
				dd if=/dev/urandom of=/root/large bs=1M count=400 2>/dev/null; sync; rm -rf /usr/share/doc /usr/share/locale`)
			written := onHostMiB(t, disk)
			shell(src, "rm /root/large; sync")
			deleted := onHostMiB(t, disk)
			want := shell(src, everything)
			// To compare with the fork after the trim: the same memory, more disk.
			untrimmed := Spec{ID: id + "full", MemoryMiB: spec.MemoryMiB, DiskMiB: spec.DiskMiB}
			step(t, "fork before the trim", func() error { _, err := f.Fork(t.Context(), id, untrimmed, func() {}); return err })
			t.Logf("that fork has %d MiB on the host", onHostMiB(t, f.layout(untrimmed.ID).hostPath("rootfs.ext4")))
			if err := f.Destroy(t.Context(), untrimmed.ID); err != nil {
				t.Fatal(err)
			}
			src = realFCGuest(t, f, id) // a snapshot ends the connections
			res := realTrim(t, "trim after 400 MiB were deleted", src)
			trimmed := onHostMiB(t, disk)
			t.Logf("on the host: new %d MiB, with its inode tables %d MiB, written %d MiB, deleted %d MiB, trimmed %d MiB", booted, fresh, written, deleted, trimmed)
			if written < fresh+400 || deleted < written-20 {
				t.Errorf("the files were not on the host's disk")
			}
			if trimmed > deleted-380 || res.Bytes < 380<<20 {
				t.Errorf("%d MiB came back, want about 400", deleted-trimmed)
			}
			if again := realTrim(t, "trim with nothing to do", src); again.Bytes > 64<<20 {
				t.Errorf("%d MiB were trimmed again", again.Bytes>>20)
			}
			if got := shell(src, everything); got != want {
				t.Fatal("files changed with the trim")
			}

			// The copy of the disk leaves the holes out.
			fork := Spec{ID: id + "fork", MemoryMiB: spec.MemoryMiB, DiskMiB: spec.DiskMiB}
			step(t, "fork after the trim", func() error { _, err := f.Fork(t.Context(), id, fork, func() {}); return err })
			defer f.Destroy(context.Background(), fork.ID)
			forked := realFCGuest(t, f, fork.ID)
			if got := shell(forked, everything); got != want {
				t.Error("files are different in the fork")
			}
			t.Logf("that fork has %d MiB on the host", onHostMiB(t, f.layout(fork.ID).hostPath("rootfs.ext4")))
			realTrim(t, "trim of the fork", forked)

			store, err := snapshot.NewDisk(f.DataDir + "/store-" + id)
			if err != nil {
				t.Fatal(err)
			}
			step(t, "pause", func() error { return f.Pause(t.Context(), id) })
			var m *snapshot.Manifest
			step(t, "hibernate", func() (err error) { m, err = f.Hibernate(t.Context(), id, store, "h/"); return err })
			if err := f.Destroy(t.Context(), id); err != nil {
				t.Fatal(err)
			}
			destroyed = true
			blob, err := store.LocalPath(m.Part("rootfs"))
			if err != nil {
				t.Fatal(err)
			}
			if n := onHostMiB(t, blob); n > trimmed+20 {
				t.Errorf("the hibernated disk has %d MiB, it had %d after the trim", n, trimmed)
			}
			if mem, err := store.LocalPath(m.Part("mem")); err == nil {
				t.Logf("the hibernated memory has %d MiB", onHostMiB(t, mem))
			}
			step(t, "wake", func() error { _, err := f.Wake(t.Context(), spec, store, m); return err })
			destroyed = false
			disk = f.layout(id).hostPath("rootfs.ext4") // no longer that of the ready VM
			src = realFCGuest(t, f, id)
			if got := shell(src, everything); got != want {
				t.Error("files are different after the wake")
			}
			// The woken VM still has a disk that takes discards.
			shell(src, "dd if=/dev/urandom of=/root/large bs=1M count=100 2>/dev/null; sync; rm /root/large")
			before := onHostMiB(t, disk)
			realTrim(t, "trim after the wake", src)
			if after := onHostMiB(t, disk); after > before-90 {
				t.Errorf("%d MiB on the host after the wake, %d after a trim", before, after)
			}
			for _, c := range []*guest.Client{src, forked} {
				if out := shell(c, "dmesg | grep -iE 'ext4.*error|i/o error|discard' || true"); strings.TrimSpace(out) != "" {
					t.Errorf("the guest kernel says: %s", out)
				}
			}
		})
	}
}
