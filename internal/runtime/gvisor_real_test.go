//go:build linux

package runtime

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/Danutu89/safepit/internal/guest"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/snapshot"
	"github.com/Danutu89/safepit/internal/transport"
)

// realGVisor returns a runtime on the runsc in PATH. It needs a template
// rootfs with the guest-agent of this tree, so it only runs on request:
//
//	SAFEPIT_TEST_GVISOR_TEMPLATES=/var/lib/safepit/templates go test -run RealGVisor ./internal/runtime
func realGVisor(t *testing.T) *GVisor {
	t.Helper()
	templates := os.Getenv("SAFEPIT_TEST_GVISOR_TEMPLATES")
	if templates == "" {
		t.Skip("SAFEPIT_TEST_GVISOR_TEMPLATES is not set")
	}
	bin, err := exec.LookPath("runsc")
	if err != nil {
		t.Fatal(err)
	}
	g := &GVisor{Runsc: bin, DataDir: t.TempDir(), TemplatesDir: templates}
	t.Cleanup(func() { g.Close() })
	return g
}

func realGuest(t *testing.T, g *GVisor, id string) *guest.Client {
	t.Helper()
	c := &guest.Client{Base: "http://guest", HTTP: &http.Client{Transport: transport.RoundTripper(func(ctx context.Context) (net.Conn, error) {
		return g.Dial(ctx, id, 10000)
	})}}
	// No retry: Create and Restore return when the guest is ready.
	if _, err := c.Status(t.Context()); err != nil {
		t.Fatalf("guest-agent of %s did not answer: %v", id, err)
	}
	return c
}

func realShell(t *testing.T, c *guest.Client, script string) proto.ExecResult {
	t.Helper()
	r, err := c.Exec(t.Context(), proto.ExecRequest{Shell: script, Cwd: "/"})
	if err != nil {
		t.Fatalf("%s: %v", script, err)
	}
	return r
}

// TestRealGVisorDisk: the guest can write its rootfs up to DiskMiB, and what
// it writes stays its own.
func TestRealGVisorDisk(t *testing.T) {
	g := realGVisor(t)
	for _, id := range []string{"gvreal1", "gvreal2"} {
		if _, err := g.Create(t.Context(), Spec{ID: id, MemoryMiB: 256, DiskMiB: 100}); err != nil {
			t.Fatal(err)
		}
	}
	a, b := realGuest(t, g, "gvreal1"), realGuest(t, g, "gvreal2")
	if r := realShell(t, a, "echo tenant-one-secret > /etc/mine && cat /etc/mine"); r.Stdout != "tenant-one-secret\n" {
		t.Fatalf("write: %+v", r)
	}
	if r := realShell(t, b, "ls -A / | grep filestore; grep -rl tenant-one-secret /.gvisor* /etc 2>/dev/null; true"); r.Stdout != "" {
		t.Fatalf("the second sandbox sees the first one's data: %q", r.Stdout)
	}
	r := realShell(t, a, "dd if=/dev/zero of=/big bs=1M count=300 2>&1; stat -c %s /big")
	if !strings.Contains(r.Stdout, "No space left") {
		t.Fatalf("300 MiB fit in a 100 MiB disk: %+v", r)
	}
	for _, name := range []string{"big", "etc/mine"} {
		if _, err := os.Lstat(filepath.Join(g.TemplatesDir, "base", "rootfs", name)); err == nil {
			t.Fatalf("the guest wrote %s in the template", name)
		}
	}
}

// TestRealGVisorSharedMemory: programs that aren't root can use /dev/shm.
func TestRealGVisorSharedMemory(t *testing.T) {
	g := realGVisor(t)
	if _, err := g.Create(t.Context(), Spec{ID: "gvshm", MemoryMiB: 256, DiskMiB: 100}); err != nil {
		t.Fatal(err)
	}
	if r := realShell(t, realGuest(t, g, "gvshm"), "stat -c %a /dev/shm"); r.Stdout != "1777\n" {
		t.Fatalf("mode of /dev/shm: %+v", r)
	}
}

// TestRealGVisorSnapshot: a snapshot keeps files and processes, leaves the
// source running, and restores under another id next to it.
func TestRealGVisorSnapshot(t *testing.T) {
	g := realGVisor(t)
	store, err := snapshot.NewDisk(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := g.Create(t.Context(), Spec{ID: "gvsrc", MemoryMiB: 256, DiskMiB: 100}); err != nil {
		t.Fatal(err)
	}
	src := realGuest(t, g, "gvsrc")
	if r := realShell(t, src, "echo kept > /etc/mine; (sleep 1000 >/dev/null 2>&1 &) ; pgrep -c sleep"); r.Stdout != "1\n" {
		t.Fatalf("setup: %+v", r)
	}
	m, err := g.Snapshot(t.Context(), "gvsrc", store, "s/")
	if err != nil {
		t.Fatal(err)
	}
	if r := realShell(t, src, "cat /etc/mine"); r.Stdout != "kept\n" {
		t.Fatalf("source after the snapshot: %+v", r)
	}
	if _, err := g.Restore(t.Context(), Spec{ID: "gvdst", MemoryMiB: 256, DiskMiB: 100}, store, m); err != nil {
		t.Fatal(err)
	}
	dst := realGuest(t, g, "gvdst")
	if r := realShell(t, dst, "cat /etc/mine; pgrep -c sleep; echo changed > /etc/mine"); r.Stdout != "kept\n1\n" {
		t.Fatalf("restored: %+v", r)
	}
	if r := realShell(t, src, "cat /etc/mine"); r.Stdout != "kept\n" {
		t.Fatalf("the restored sandbox wrote in the source: %+v", r)
	}
	// Pause, snapshot while paused, resume.
	if err := g.Pause(t.Context(), "gvdst"); err != nil {
		t.Fatal(err)
	}
	if err := g.Resume(t.Context(), "gvdst"); err != nil {
		t.Fatal(err)
	}
	if r := realShell(t, dst, "cat /etc/mine"); r.Stdout != "changed\n" {
		t.Fatalf("after resume: %+v", r)
	}
	for _, id := range []string{"gvsrc", "gvdst"} {
		if err := g.Destroy(t.Context(), id); err != nil {
			t.Fatal(err)
		}
	}
}

// TestRealGVisorSocketDir: /run/safepit is shared with the host, so the guest must
// not be able to lead the host elsewhere through it, or fill the host's disk.
func TestRealGVisorSocketDir(t *testing.T) {
	g := realGVisor(t)
	outside := filepath.Join(t.TempDir(), "other.sock")
	ln, err := net.Listen("unix", outside)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if _, err := g.Create(t.Context(), Spec{ID: "gvsock", MemoryMiB: 256, DiskMiB: 100}); err != nil {
		t.Fatal(err)
	}
	c := realGuest(t, g, "gvsock")
	r := realShell(t, c, "dd if=/dev/zero of=/run/safepit/fill bs=1M count=64 2>&1; stat -c %s /run/safepit/fill; rm -f /run/safepit/fill")
	if !strings.Contains(r.Stdout, "No space left") {
		t.Error("the guest can fill the host's disk through /run/safepit")
	}
	r = realShell(t, c, "rm /run/safepit/preview.sock && ln -s "+outside+" /run/safepit/preview.sock")
	if r.ExitCode != 0 {
		t.Fatalf("symlink: %+v", r)
	}
	if conn, err := g.Dial(t.Context(), "gvsock", 10002); err == nil {
		conn.Close()
		t.Error("the host followed the guest's symlink to a socket outside the sandbox")
	}
}

// TestRealGVisorLeavesNothing: a destroyed sandbox, and one whose Create
// failed, leave no directory, mount or container.
func TestRealGVisorLeavesNothing(t *testing.T) {
	g := realGVisor(t)
	for _, spec := range []Spec{{ID: "gvgone1", MemoryMiB: 256}, {ID: "gvgone2", Template: "missing"}} {
		ln, err := g.EgressListen(spec.ID)
		if err != nil {
			t.Fatal(err)
		}
		_, err = g.Create(t.Context(), spec)
		if (err != nil) != (spec.Template == "missing") {
			t.Fatalf("create %s: %v", spec.ID, err)
		}
		if err == nil {
			if err := g.Destroy(t.Context(), spec.ID); err != nil {
				t.Fatal(err)
			}
		}
		ln.Close()
	}
	if left, err := os.ReadDir(g.DataDir); err != nil || len(left) != 0 {
		t.Fatalf("left in the data dir: %v %v", left, err)
	}
	mounts, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil || strings.Contains(string(mounts), g.DataDir) {
		t.Fatalf("left mounted (%v):\n%s", err, mounts)
	}
	if out, err := exec.Command(g.Runsc, "list", "-quiet").CombinedOutput(); err != nil || strings.Contains(string(out), "gvgone") {
		t.Fatalf("left in runsc: %v %s", err, out)
	}
}

// A node that is killed leaves its containers running. The next one on the
// same data directory ends them.
func TestRealGVisorRestartedNode(t *testing.T) {
	old := realGVisor(t)
	ln, err := old.EgressListen("gvold")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if _, err := old.Create(t.Context(), Spec{ID: "gvold", MemoryMiB: 256}); err != nil {
		t.Fatal(err)
	}
	next := &GVisor{Runsc: old.Runsc, TemplatesDir: old.TemplatesDir, DataDir: old.DataDir}
	if err := next.SweepLeftovers(); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(old.Runsc, "list", "-quiet").CombinedOutput(); err != nil || strings.Contains(string(out), "gvold") {
		t.Fatalf("still in runsc: %v %s", err, out)
	}
	wantNoEntries(t, old.DataDir)
	mounts, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil || strings.Contains(string(mounts), old.DataDir) {
		t.Fatalf("left mounted (%v):\n%s", err, mounts)
	}
}

// TestRealGVisorSnapshotOfAPausedSandbox: hibernation takes its snapshot
// while the sandbox is paused, and a fork may pause its source first.
func TestRealGVisorSnapshotOfAPausedSandbox(t *testing.T) {
	g := realGVisor(t)
	store, err := snapshot.NewDisk(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := g.Create(t.Context(), Spec{ID: "gvhib", MemoryMiB: 256, DiskMiB: 100}); err != nil {
		t.Fatal(err)
	}
	src := realGuest(t, g, "gvhib")
	realShell(t, src, "echo kept > /etc/mine")
	if err := g.Pause(t.Context(), "gvhib"); err != nil {
		t.Fatal(err)
	}
	m, err := g.Snapshot(t.Context(), "gvhib", store, "h/")
	if err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(g.Runsc, "state", "gvhib").CombinedOutput()
	if err != nil || !strings.Contains(string(out), `"paused"`) {
		t.Fatalf("state after the snapshot: %v\n%s", err, out)
	}
	if err := g.Destroy(t.Context(), "gvhib"); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Restore(t.Context(), Spec{ID: "gvhib", MemoryMiB: 256, DiskMiB: 100}, store, m); err != nil {
		t.Fatal(err)
	}
	if r := realShell(t, realGuest(t, g, "gvhib"), "cat /etc/mine"); r.Stdout != "kept\n" {
		t.Fatalf("restored: %+v", r)
	}
}

// TestRealGVisorReapsOrphans: a daemonized process that ended does not stay a
// zombie for the life of the sandbox.
func TestRealGVisorReapsOrphans(t *testing.T) {
	g := realGVisor(t)
	if _, err := g.Create(t.Context(), Spec{ID: "gvreap", MemoryMiB: 256, DiskMiB: 100}); err != nil {
		t.Fatal(err)
	}
	c := realGuest(t, g, "gvreap")
	realShell(t, c, "for i in 1 2 3 4 5; do (true &) ; done")
	const zombies = "cat /proc/[0-9]*/stat 2>/dev/null | grep -c ') Z '"
	deadline := time.Now().Add(3 * time.Second)
	for {
		r := realShell(t, c, zombies)
		if r.Stdout == "0\n" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("zombies left: %q\n%s", r.Stdout, realShell(t, c, "ps -ef 2>/dev/null || cat /proc/[0-9]*/stat").Stdout)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// gvCapMask is what /proc/<pid>/status shows for gvCapabilities.
const gvCapMask = "00000000000000fb"

// hostFiles lists every file under dir with what a guest could change of it.
func hostFiles(t *testing.T, dir string) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := filepath.WalkDir(dir, func(path string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		fi, err := os.Lstat(path)
		if err != nil {
			return err
		}
		st := fi.Sys().(*syscall.Stat_t)
		files[path] = fmt.Sprintf("%v uid=%d gid=%d size=%d mtime=%v", fi.Mode(), st.Uid, st.Gid, fi.Size(), fi.ModTime())
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// TestRealGVisorPackages: root in the sandbox can install and remove packages
// and use other users, with exactly the capabilities that takes. The package is
// built in the sandbox, so the test needs no network; the template needs apt.
func TestRealGVisorPackages(t *testing.T) {
	g := realGVisor(t)
	rootfs := filepath.Join(g.TemplatesDir, "base", "rootfs")
	before := hostFiles(t, rootfs)
	if _, err := g.Create(t.Context(), Spec{ID: "gvpkg", MemoryMiB: 512, DiskMiB: 500}); err != nil {
		t.Fatal(err)
	}
	c := realGuest(t, g, "gvpkg")
	const caps = "grep ^Cap /proc/self/status | tr -d '\\t'"
	wantCaps := "CapInh:0000000000000000\nCapPrm:" + gvCapMask + "\nCapEff:" + gvCapMask + "\nCapBnd:" + gvCapMask + "\n"
	if r := realShell(t, c, caps); !strings.HasPrefix(r.Stdout, wantCaps) {
		t.Fatalf("capabilities:\n%swant\n%s", r.Stdout, wantCaps)
	}

	r := realShell(t, c, `set -e; export DEBIAN_FRONTEND=noninteractive; umask 022
mkdir -p /p/DEBIAN /p/opt/x
printf 'Package: safepit-test\nVersion: 1\nArchitecture: all\nMaintainer: x <x@example.com>\nDescription: x\n' > /p/DEBIAN/control
printf '#!/bin/sh\nset -e\nuseradd -r -m -d /var/lib/xx xx\ninstall -d -o xx -g xx -m 700 /var/lib/xx/priv\n' > /p/DEBIAN/postinst
printf '#!/bin/sh\nset -e\nuserdel -r xx 2>/dev/null\n' > /p/DEBIAN/postrm
chmod 755 /p/DEBIAN/postinst /p/DEBIAN/postrm
cp /usr/bin/id /p/opt/x/sgid; chown 0:42 /p/opt/x/sgid; chmod 2755 /p/opt/x/sgid
cp /usr/bin/id /p/opt/x/suid; chown 33:33 /p/opt/x/suid; chmod 4755 /p/opt/x/suid
dpkg-deb -b /p /tmp/x.deb && rm -r /p
apt-get install -y /tmp/x.deb`)
	if r.ExitCode != 0 {
		t.Fatalf("install: %d\n%s%s", r.ExitCode, r.Stdout, r.Stderr)
	}
	r = realShell(t, c, `stat -c '%A %u:%g' /opt/x/sgid /opt/x/suid; stat -c '%A %U:%G' /var/lib/xx/priv; su -s /bin/sh xx -c 'id -un; touch ~/mine'; stat -c %U /var/lib/xx/mine`)
	if want := "-rwxr-sr-x 0:42\n-rwsr-xr-x 33:33\ndrwx------ xx:xx\nxx\nxx\n"; r.Stdout != want {
		t.Fatalf("installed files and su:\n%s%swant\n%s", r.Stdout, r.Stderr, want)
	}
	if r = realShell(t, c, "apt-get remove -y safepit-test && ! id xx && [ ! -e /opt/x ]"); r.ExitCode != 0 {
		t.Fatalf("remove: %+v", r)
	}
	for name, script := range map[string]string{
		"mount":    "mkdir -p /mnt/x && mount -t tmpfs none /mnt/x",
		"mknod":    "mknod /tmp/null c 1 3",
		"hostname": "hostname other",
	} {
		if r := realShell(t, c, script); r.ExitCode == 0 {
			t.Errorf("%s is allowed", name)
		}
	}
	if after := hostFiles(t, rootfs); !maps.Equal(before, after) {
		for path, was := range before {
			if after[path] != was {
				t.Errorf("the shared template changed: %s: %s, was %s", path, after[path], was)
			}
		}
		t.Errorf("the shared template has %d files, had %d", len(after), len(before))
	}

	// What the guest makes with other owners and a setuid bit reaches the host
	// only through /run/safepit, where it has no effect.
	if r := realShell(t, c, "cp /usr/bin/id /tmp/x && chown 33:33 /tmp/x && chmod 6755 /tmp/x; printf '#!/bin/sh\n' > /run/safepit/x && chown 33:33 /run/safepit/x && chmod 6755 /run/safepit/x && chmod 777 /run/safepit"); r.ExitCode != 0 {
		t.Fatalf("files in /run/safepit: %+v", r)
	}
	dir := filepath.Join(g.DataDir, "gvpkg")
	var fsys unix.Statfs_t
	if err := unix.Statfs(filepath.Join(dir, "sock"), &fsys); err != nil {
		t.Fatal(err)
	}
	const want = unix.ST_NOSUID | unix.ST_NODEV | unix.ST_NOEXEC
	if fsys.Flags&want != want {
		t.Errorf("the host's side of /run/safepit is mounted with flags %#x", fsys.Flags)
	}
	if fi, err := os.Stat(dir); err != nil || fi.Mode().Perm() != 0o700 {
		t.Errorf("the sandbox's directory on the host: %v, %v; want only its owner in it", fi.Mode(), err)
	}
	for path := range hostFiles(t, filepath.Join(dir, "overlay")) {
		fi, err := os.Lstat(path)
		if err != nil {
			t.Fatal(err)
		}
		if st := fi.Sys().(*syscall.Stat_t); int(st.Uid) != os.Geteuid() || fi.Mode()&(os.ModeSetuid|os.ModeSetgid) != 0 {
			t.Errorf("the overlay left %s on the host as %v of uid %d", path, fi.Mode(), st.Uid)
		}
	}

	store, err := snapshot.NewDisk(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	m, err := g.Snapshot(t.Context(), "gvpkg", store, "s/")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := g.Restore(t.Context(), Spec{ID: "gvpkg2", MemoryMiB: 512, DiskMiB: 500}, store, m); err != nil {
		t.Fatal(err)
	}
	c = realGuest(t, g, "gvpkg2")
	if r := realShell(t, c, caps+"; chown 33 /tmp/x && stat -c %u /tmp/x"); !strings.HasPrefix(r.Stdout, wantCaps) || !strings.HasSuffix(r.Stdout, "\n33\n") {
		t.Fatalf("restored: %+v", r)
	}
}

// A new process takes over containers that work: their processes go on, a pause
// and its end work, and what a container writes is still read.
func TestRealGVisorHandsOver(t *testing.T) {
	old := realGVisor(t)
	var err error
	if old.lock, err = lockDir(old.DataDir); err != nil {
		t.Fatal(err)
	}
	spec := Spec{ID: "gvmoves", MemoryMiB: 256, DiskMiB: 100}
	ln, err := old.EgressListen(spec.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if _, err := old.Create(t.Context(), spec); err != nil {
		t.Fatal(err)
	}
	c := realGuest(t, old, spec.ID)
	r := realShell(t, c, "nohup sleep 4343 >/dev/null 2>&1 & echo $!")
	pid := strings.TrimSpace(r.Stdout)

	old.Settle()
	k, err := old.Keep(spec.ID)
	if err != nil {
		t.Fatal(err)
	}
	if k.Output, err = old.Output(spec.ID); err != nil || k.Output == nil {
		t.Fatalf("no output: %v", err)
	}
	lock, err := old.LockFile()
	if err != nil {
		t.Fatal(err)
	}
	next := &GVisor{Runsc: old.Runsc, DataDir: old.DataDir, TemplatesDir: old.TemplatesDir, waits: true}
	if next.lock, err = takeLock(next.DataDir, lock); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { next.Close() })
	if paused, err := next.Adopt(t.Context(), spec, k); err != nil || paused {
		t.Fatalf("paused %v: %v", paused, err)
	}
	old.Retire()
	if err := errors.Join(next.Own(), next.SweepLeftovers()); err != nil {
		t.Fatal(err)
	}
	// One request of before goes on in the old process.
	if r := realShell(t, c, "kill -0 "+pid); r.ExitCode != 0 {
		t.Errorf("the process is gone: %+v", r)
	}
	if err := next.Pause(t.Context(), spec.ID); err != nil {
		t.Fatal(err)
	}
	if err := next.Resume(t.Context(), spec.ID); err != nil {
		t.Fatal(err)
	}
	c = realGuest(t, next, spec.ID)
	if r := realShell(t, c, "kill -0 "+pid); r.ExitCode != 0 {
		t.Errorf("the process is gone after a pause: %+v", r)
	}
	if reason, gone := next.Exited(spec.ID); gone {
		t.Errorf("it counts as ended: %s", reason)
	}
	// The new process hears when it ends.
	if out, err := exec.Command(next.Runsc, "kill", "--all", spec.ID, "SIGKILL").CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if _, gone := next.Exited(spec.ID); gone {
			break
		}
		if time.Now().After(end) {
			t.Fatal("nobody noticed that the container ended")
		}
	}
	if err := next.Destroy(t.Context(), spec.ID); err != nil {
		t.Fatal(err)
	}
}
