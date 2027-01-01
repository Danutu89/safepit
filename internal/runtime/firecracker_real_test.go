//go:build linux

package runtime

import (
	"bufio"
	"context"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/guest"
	"github.com/Danutu89/safepit/internal/snapshot"
	"github.com/Danutu89/safepit/internal/transport"
)

// realFirecracker returns the runtime a node would open on this machine. It
// needs KVM, firecracker in PATH, a guest kernel and a template with the
// guest-agent of this tree, so it only runs on request:
//
//	SAFEPIT_TEST_FIRECRACKER_DATA=/var/lib/safepit go test -run RealFirecracker ./internal/runtime
//
// (the directory holds vmlinux and templates/base/rootfs.ext4).
func realFirecracker(t *testing.T, opts Options) *Firecracker {
	t.Helper()
	if _, err := exec.LookPath("jailer"); !opts.NoJailer && (err != nil || os.Geteuid() != 0) {
		t.Skip("needs root and the jailer in PATH")
	}
	src := os.Getenv("SAFEPIT_TEST_FIRECRACKER_DATA")
	if src == "" {
		t.Skip("SAFEPIT_TEST_FIRECRACKER_DATA is not set")
	}
	data := shortTempDir(t, "fcreal")
	for _, name := range []string{"vmlinux", "templates"} {
		if err := os.Symlink(filepath.Join(src, name), filepath.Join(data, name)); err != nil {
			t.Fatal(err)
		}
	}
	rt, err := Open("firecracker", data, opts)
	if err != nil {
		t.Fatal(err)
	}
	f := rt.(*Firecracker)
	t.Cleanup(func() { f.Close() })
	return f
}

func realFCGuest(t *testing.T, f *Firecracker, id string) *guest.Client {
	t.Helper()
	return &guest.Client{Base: "http://guest", HTTP: &http.Client{Transport: transport.RoundTripper(func(ctx context.Context) (net.Conn, error) {
		return f.Dial(ctx, id, 10000)
	})}}
}

// step reports how long each part took: under emulation that is most of what
// one wants to know when the test times out.
func step(t *testing.T, name string, fn func() error) {
	t.Helper()
	start := time.Now()
	if err := fn(); err != nil {
		t.Fatalf("%s (%s): %v", name, time.Since(start).Round(time.Millisecond), err)
	}
	t.Logf("%s: %s", name, time.Since(start).Round(time.Millisecond))
}

// vmmProcess finds the VMM of a sandbox and returns its uid and cgroup.
func vmmProcess(t *testing.T, id string) (uid, cgroup string) {
	t.Helper()
	pids, err := filepath.Glob("/proc/[0-9]*")
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range pids {
		cmdline, err := os.ReadFile(filepath.Join(p, "cmdline"))
		if err != nil || !strings.Contains(string(cmdline), "\x00--id="+id+"\x00") && !strings.Contains(string(cmdline), "\x00--id\x00"+id+"\x00") {
			continue
		}
		status, err := os.ReadFile(filepath.Join(p, "status"))
		if err != nil {
			t.Fatal(err)
		}
		_, rest, _ := strings.Cut(string(status), "\nUid:\t")
		cg, err := os.ReadFile(filepath.Join(p, "cgroup"))
		if err != nil {
			t.Fatal(err)
		}
		return strings.Fields(rest)[0], strings.TrimSpace(strings.TrimPrefix(string(cg), "0::"))
	}
	t.Fatalf("no VMM process has the id %s", id)
	return "", ""
}

// TestRealFirecrackerLifecycle drives a real microVM through everything the
// node does with one, as a node running as root does it (with the jailer) and
// without the jailer.
func TestRealFirecrackerLifecycle(t *testing.T) {
	t.Run("jailer", func(t *testing.T) {
		f := realFirecracker(t, Options{})
		if f.Jailer == "" {
			t.Fatal("the node runs as root and the jailer is installed, but the VMM would run without it")
		}
		testRealFirecracker(t, f)
	})
	t.Run("plain", func(t *testing.T) {
		testRealFirecracker(t, realFirecracker(t, Options{NoJailer: true}))
	})
	// The same for a sandbox made from a ready VM.
	for name, opts := range map[string]Options{"jailer, ready VM": {ReadyVMs: 2}, "plain, ready VM": {ReadyVMs: 2, NoJailer: true}} {
		t.Run(name, func(t *testing.T) {
			f := realFirecracker(t, opts)
			realReady(t, f, Spec{MemoryMiB: 128, DiskMiB: 100}, 1)
			testRealFirecracker(t, f)
			if st, _ := f.ReadyVMs(); st.Served == 0 {
				t.Errorf("no sandbox was made from a ready VM: %+v", st)
			}
		})
	}
}

func testRealFirecracker(t *testing.T, f *Firecracker) {
	store, err := snapshot.NewDisk(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	spec := Spec{ID: "fcsrc", MemoryMiB: 128, DiskMiB: 100}
	if ln, err := f.EgressListen(spec.ID); err != nil {
		t.Fatal(err)
	} else {
		defer ln.Close()
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				// Closed before the request is here, the connection breaks, and
				// the answer may be lost with it.
				if _, err := http.ReadRequest(bufio.NewReader(c)); err == nil {
					c.Write([]byte("HTTP/1.1 418 teapot\r\nContent-Length: 0\r\nConnection: close\r\n\r\n"))
				}
				c.Close()
			}
		}()
	}
	step(t, "create", func() error { _, err := f.Create(t.Context(), spec); return err })
	src := realFCGuest(t, f, "fcsrc")
	if r := realShell(t, src, "echo kept > /etc/mine; ls /sys/class/net; df -m / | tail -1 | awk '{print ($2>80)}'"); r.Stdout != "lo\n1\n" {
		t.Fatalf("guest: %+v", r)
	}
	// A kernel without a driver for the clock starts in 1970.
	if r := realShell(t, src, "date +%Y"); r.Stdout < "2025" {
		t.Fatalf("the clock of the guest is not set: %+v", r)
	}
	// What Docker needs, when the guest kernel has cgroups.
	if r := realShell(t, src, "grep -q cgroup2 /proc/filesystems || exit 0; grep -qw memory /sys/fs/cgroup/cgroup.controllers"); r.ExitCode != 0 {
		t.Fatalf("cgroup v2 is not mounted: %+v", r)
	}
	// The guest reaches the node's egress proxy through the vsock listener.
	if r := realShell(t, src, "export http_proxy=http://127.0.0.1:3128; { wget -O- http://example.com/ || curl -si http://example.com/; } 2>&1; true"); !strings.Contains(r.Stdout, "418") {
		t.Fatalf("egress over vsock: %+v", r)
	}
	step(t, "pause", func() error { return f.Pause(t.Context(), "fcsrc") })
	step(t, "resume", func() error { return f.Resume(t.Context(), "fcsrc") })
	var m *snapshot.Manifest
	step(t, "snapshot", func() (err error) { m, err = f.Snapshot(t.Context(), "fcsrc", store, "s/"); return err })
	// Creating a snapshot resets the guest's vsock connections, so the node
	// drops its pooled ones; new connections must work at once.
	src = realFCGuest(t, f, "fcsrc")
	if r := realShell(t, src, "cat /etc/mine"); r.Stdout != "kept\n" {
		t.Fatalf("source after the snapshot: %+v", r)
	}
	step(t, "restore", func() error {
		_, err := f.Restore(t.Context(), Spec{ID: "fcdst", MemoryMiB: 128, DiskMiB: 100}, store, m)
		return err
	})
	dst := realFCGuest(t, f, "fcdst")
	if r := realShell(t, dst, "cat /etc/mine; echo changed > /etc/mine; sync"); r.Stdout != "kept\n" {
		t.Fatalf("restored: %+v", r)
	}
	if r := realShell(t, src, "cat /etc/mine"); r.Stdout != "kept\n" {
		t.Fatalf("the restored sandbox wrote in the source: %+v", r)
	}
	var cgroups []string
	if f.Jailer != "" {
		srcUID, srcCgroup := vmmProcess(t, f.vmName("fcsrc"))
		dstUID, dstCgroup := vmmProcess(t, f.vmName("fcdst"))
		if srcUID == "0" || dstUID == "0" || srcUID == dstUID {
			t.Fatalf("VMM uids %s and %s, want two different unprivileged users", srcUID, dstUID)
		}
		for _, cg := range []string{srcCgroup, dstCgroup} {
			dir := filepath.Join("/sys/fs/cgroup", cg)
			if b, err := os.ReadFile(filepath.Join(dir, "memory.max")); err != nil || strings.TrimSpace(string(b)) != "268435456" {
				t.Fatalf("memory.max in %s: %q %v, want 256 MiB", dir, b, err)
			}
			cgroups = append(cgroups, dir)
		}
	}
	// A fork has what the source had in memory and on its disk, synced or not.
	if r := realShell(t, src, "echo here > /dev/shm/m; echo unsynced > /etc/u; (while :; do sleep 1; done) >/dev/null 2>&1 & echo ok"); r.Stdout != "ok\n" {
		t.Fatalf("source: %+v", r)
	}
	for _, id := range []string{"fcfork1", "fcfork2"} {
		released := false
		step(t, "fork "+id, func() error {
			_, err := f.Fork(t.Context(), "fcsrc", Spec{ID: id, MemoryMiB: 128, DiskMiB: 100}, func() { released = true })
			return err
		})
		if !released {
			t.Error("the source was not released")
		}
		fork := realFCGuest(t, f, id)
		if r := realShell(t, fork, "cat /dev/shm/m /etc/u; pgrep -f 'while :' >/dev/null || ps | grep -c '[w]hile'; echo mine > /etc/u; echo mine > /dev/shm/m; sync; dmesg | grep -ci 'ext4.*error'"); !strings.HasPrefix(r.Stdout, "here\nunsynced\n") || !strings.HasSuffix(r.Stdout, "0\n") {
			t.Fatalf("fork: %+v", r)
		}
		src = realFCGuest(t, f, "fcsrc")
		if r := realShell(t, src, "cat /dev/shm/m /etc/u"); r.Stdout != "here\nunsynced\n" {
			t.Fatalf("the fork wrote in the source: %+v", r)
		}
		if left, _ := filepath.Glob(filepath.Join(f.layout("fcsrc").dir, "snap.*")); len(left) != 0 {
			t.Errorf("left with the source: %v", left)
		}
		if left, _ := filepath.Glob(filepath.Join(f.layout(id).dir, "snap.mem")); len(left) != 0 && canLoadMemory() {
			t.Errorf("the fork keeps the memory file it was made from: %v", left)
		}
	}
	for _, id := range []string{"fcsrc", "fcdst", "fcfork1"} {
		testNothingLeftOut(t, f, id)
	}
	if f.Jailer != "" {
		_, cg := vmmProcess(t, f.vmName("fcsrc"))
		if b, err := os.ReadFile(filepath.Join("/sys/fs/cgroup", cg, "memory.max")); err != nil || strings.TrimSpace(string(b)) != "268435456" {
			t.Errorf("memory.max of the source after its forks: %q %v", b, err)
		}
	}
	dirs := []string{f.layout("fcsrc").sandboxDir, f.layout("fcdst").sandboxDir}
	for _, id := range []string{"fcsrc", "fcdst", "fcfork1", "fcfork2"} {
		step(t, "destroy "+id, func() error { return f.Destroy(t.Context(), id) })
	}
	for _, d := range append(dirs, cgroups...) {
		if _, err := os.Lstat(d); err == nil {
			t.Fatalf("%s is left after destroy", d)
		}
	}
}

// testNothingLeftOut compares the memory file of a VM with a Full one of the
// same moment: what the first leaves out must be zero in the second.
func testNothingLeftOut(t *testing.T, f *Firecracker, id string) {
	t.Helper()
	in, api, err := f.apiFor(id)
	if err != nil {
		t.Fatal(err)
	}
	defer api.close()
	if !in.ownsMemory() {
		t.Logf("%s: its memory is mapped from a file", id)
		return
	}
	if err := f.Pause(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	defer f.Resume(t.Context(), id)
	defer f.roomForMemoryFile(in)()
	defer removeSnapshot(in.layout)
	take := func(own bool) []byte {
		removeSnapshot(in.layout)
		was, paging := in.ownMemory, in.paging
		in.ownMemory, in.paging = own, nil
		defer func() { in.ownMemory, in.paging = was, paging }()
		if err := f.writeSnapshot(t.Context(), in, api, false); err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(in.layout.hostPath("snap.mem"))
		if err != nil {
			t.Fatal(err)
		}
		var st syscall.Stat_t
		if err := syscall.Stat(in.layout.hostPath("snap.mem"), &st); err != nil {
			t.Fatal(err)
		}
		if t.Logf("%s: %d of %d MiB written", id, st.Blocks>>11, len(b)>>20); own && st.Blocks*512 >= int64(len(b)) {
			t.Errorf("%s: all of the memory was written", id)
		}
		return b
	}
	some, all := take(true), take(false)
	if len(some) != len(all) {
		t.Fatalf("%s: %d and %d bytes", id, len(some), len(all))
	}
	for off := 0; off < len(all); off += 4096 {
		if a, b := some[off:off+4096], all[off:off+4096]; allZero(a) && !allZero(b) {
			t.Fatalf("%s: the page at %#x was left out", id, off)
		}
	}
}

// A node that is killed leaves its VMs running. The next one on the same data
// directory ends them.
func TestRealFirecrackerRestartedNode(t *testing.T) {
	for _, mode := range []string{"jailer", "plain"} {
		t.Run(mode, func(t *testing.T) {
			opts := Options{NoJailer: mode == "plain"}
			old := realFirecracker(t, opts)
			if _, err := old.Create(t.Context(), Spec{ID: "fcold", MemoryMiB: 128, DiskMiB: 100}); err != nil {
				t.Fatal(err)
			}
			inst, err := old.get("fcold")
			if err != nil {
				t.Fatal(err)
			}
			dir, cgroup := old.layout("fcold").sandboxDir, old.cgroup("fcold")
			if _, err := Open("firecracker", filepath.Dir(old.DataDir), opts); err == nil {
				t.Fatal("two nodes opened the same data directory")
			}
			old.lock.Close() // what the kernel does when the node dies

			var next Runtime
			step(t, "open", func() (err error) { next, err = Open("firecracker", filepath.Dir(old.DataDir), opts); return err })
			defer next.Close()
			done := make(chan struct{})
			go func() { inst.proc.Wait(); close(done) }()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("the VM of the previous node still runs")
			}
			for _, d := range []string{dir, cgroup} {
				if _, err := os.Lstat(d); err == nil {
					t.Errorf("%s is left", d)
				}
			}
		})
	}
}

// The guest kernel boots with quiet; why one died must still be in the error.
func TestRealFirecrackerKernelPanicIsReported(t *testing.T) {
	f := realFirecracker(t, Options{})
	f.TemplatesDir = t.TempDir()
	if err := os.Mkdir(filepath.Join(f.TemplatesDir, "base"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.TemplatesDir, "base", "rootfs.ext4"), make([]byte, 1<<20), 0o644); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_, err := f.Create(t.Context(), Spec{ID: "nopanic", MemoryMiB: 256, DiskMiB: 8})
	if err == nil || !strings.Contains(err.Error(), "Kernel panic") {
		t.Fatalf("booted from an empty disk: %v", err)
	}
	if took := time.Since(start); took > DefaultBootTimeout/2 {
		t.Errorf("it took %s to notice", took)
	}
}
