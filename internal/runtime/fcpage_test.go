package runtime

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/rand"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/snapshot"
)

// testPager reads all of the memory into a buffer, once it may.
type testPager struct {
	mem   pagedMemory
	may   chan struct{}
	fail  error
	odd   error // of untouched
	first chan []int64

	mu  sync.Mutex
	got []byte
}

func (p *testPager) untouched() error { return p.odd }

func (p *testPager) run(ctx context.Context, first []int64) ([]int64, error) {
	p.first <- first
	select {
	case <-p.may:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if p.fail != nil {
		return nil, p.fail
	}
	p.got = make([]byte, p.mem.Size())
	err := p.mem.ReadAll(ctx, first, func(int64) bool { return false }, func(i int64, b []byte) error {
		p.mu.Lock()
		defer p.mu.Unlock()
		copy(p.got[i*p.mem.BlockSize():], b)
		return nil
	})
	return []int64{3, 1}, err
}

// storedVM writes a snapshot of a VM with 8 MiB of memory and of disk to a
// bucket, as another node would.
func storedVM(t *testing.T, f *Firecracker, s *snapshot.S3, id string) (m *snapshot.Manifest, mem, disk []byte) {
	t.Helper()
	dir := t.TempDir()
	prefix := "sandboxes/" + id + "/hibernate/"
	m = &snapshot.Manifest{SandboxID: id, Runtime: "firecracker", Template: "base", CPUTemplate: f.CPUTemplateName(), CreatedAt: time.Now()}
	rng := rand.New(rand.NewSource(1))
	file := func() []byte {
		b := make([]byte, 8<<20)
		for off := 0; off < len(b); off += 4096 {
			if rng.Intn(3) == 0 {
				rng.Read(b[off : off+4096])
			}
		}
		return b
	}
	mem, disk = file(), file()
	for name, b := range map[string][]byte{"mem": mem, "vmstate": []byte(fakeVMState), "rootfs": disk} {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, b, 0o600); err != nil {
			t.Fatal(err)
		}
		fh, err := os.Open(p)
		if err != nil {
			t.Fatal(err)
		}
		_, err = snapshot.PutFile(t.Context(), s, m, prefix, name, fh, snapshot.BlockOptions{})
		fh.Close()
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := snapshot.PutManifest(t.Context(), s, prefix, m); err != nil {
		t.Fatal(err)
	}
	return m, mem, disk
}

func pagedFirecracker(t *testing.T) (*Firecracker, *fakeVMMCtl, chan *testPager) {
	f, ctl := warmFirecracker(t, nil)
	pagers := make(chan *testPager, 8)
	f.pageMemory = func(ctx context.Context, ln *net.UnixListener, mem pagedMemory, pid int) (guestPager, error) {
		p := &testPager{mem: mem, may: make(chan struct{}), first: make(chan []int64, 1)}
		pagers <- p
		return p, nil
	}
	return f, ctl, pagers
}

func checkDisk(t *testing.T, f *Firecracker, id string, want []byte) {
	t.Helper()
	got, err := os.ReadFile(f.layout(id).hostPath("rootfs.ext4"))
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("the disk of %s differs: %d bytes, %v", id, len(got), err)
	}
}

// A sandbox that wakes from a bucket runs before its memory is there. Until
// then nobody may write that out or leave the VM to another process; after it
// everything is as if it had been there from the start, and the next wake
// starts with what this one needed.
func TestWakeRunsBeforeItsMemory(t *testing.T) {
	f, ctl, pagers := pagedFirecracker(t)
	bucket, open := newFakeS3(t)
	m, mem, disk := storedVM(t, f, open(), "sb")
	store := open()
	spec := Spec{ID: "sb", DiskMiB: 8, OwnSnapshot: true}
	if _, err := f.Wake(t.Context(), spec, store, m); err != nil {
		t.Fatal(err)
	}
	p := <-pagers
	if first := <-p.first; len(first) != 0 {
		t.Errorf("the first wake starts with %v", first)
	}
	if !f.MemoryPending("sb") {
		t.Fatal("the memory is there already")
	}
	checkDisk(t, f, "sb", disk)
	var load, resume int
	for i, c := range ctl.takeCalls() {
		switch {
		case c.Path == "/snapshot/load":
			load = i + 1
			if !strings.Contains(c.Body, `"backend_type":"Uffd"`) || !strings.Contains(c.Body, `"resume_vm":false`) {
				t.Errorf("load: %s", c.Body)
			}
		case c.Path == "/vm":
			resume = i + 1
		}
	}
	if load == 0 || resume < load {
		t.Errorf("loaded at %d, resumed at %d", load, resume)
	}
	if n := len(f.restores.loads); n != 0 {
		t.Errorf("%d loads never ended", n)
	}
	if _, err := os.Stat(f.layout("sb").hostPath("snap.mem")); err == nil {
		t.Error("the memory was also written to a file")
	}
	if _, err := os.Stat(filepath.Join(store.Config.CacheDir, "sandboxes")); err == nil {
		t.Error("the snapshot is also in the cache")
	}

	short, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer cancel()
	if _, err := f.Snapshot(short, "sb", store, "sandboxes/other/x/"); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("a snapshot of half a memory: %v", err)
	}
	if in, _ := f.get("sb"); in.ownsMemory() {
		t.Error("the VMM has all of the memory")
	}
	for _, c := range ctl.takeCalls() {
		t.Errorf("called %s %s", c.Method, c.Path)
	}

	close(p.may)
	if err := f.WaitMemory(t.Context(), "sb"); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(p.got, mem) {
		t.Error("the memory differs")
	}
	if in, _ := f.get("sb"); !in.ownsMemory() || f.MemoryPending("sb") {
		t.Error("the memory is still on its way")
	}
	if _, err := f.Snapshot(t.Context(), "sb", store, "sandboxes/other/x/"); err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(5 * time.Second); !bucket.has("sandboxes/sb/mem.hot"); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("what it needed was not kept")
		}
	}
	if err := f.Destroy(t.Context(), "sb"); err != nil {
		t.Fatal(err)
	}

	if _, err := f.Wake(t.Context(), spec, open(), m); err != nil {
		t.Fatal(err)
	}
	p = <-pagers
	if first := <-p.first; fmt.Sprint(first) != "[3 1]" {
		t.Errorf("the second wake starts with %v", first)
	}
	// Destroyed on the way: nothing is left behind.
	if err := f.Destroy(t.Context(), "sb"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(f.layout("sb").sandboxDir); err == nil {
		t.Error("its directory is left")
	}
}

// Whoever does not say that the snapshot stays, or turned it off, gets a sandbox
// with all of its memory.
func TestRestoreWithAllOfItsMemory(t *testing.T) {
	for name, tc := range map[string]struct {
		own  bool
		edit func(*snapshot.S3Config)
	}{
		"not its own":  {false, func(*snapshot.S3Config) {}},
		"turned off":   {true, func(c *snapshot.S3Config) { c.NoLazyMemory = true }},
		"format 2":     {false, func(c *snapshot.S3Config) { c.PackSize = -1 }},
		"format 2 own": {true, func(c *snapshot.S3Config) { c.PackSize, c.NoLazyMemory = -1, true }},
	} {
		t.Run(name, func(t *testing.T) {
			f, _, pagers := pagedFirecracker(t)
			_, open := newFakeS3(t)
			m, mem, disk := storedVM(t, f, open(tc.edit), "sb")
			if _, err := f.Restore(t.Context(), Spec{ID: "sb", DiskMiB: 8, OwnSnapshot: tc.own}, open(tc.edit), m); err != nil {
				t.Fatal(err)
			}
			if len(pagers) != 0 || f.MemoryPending("sb") {
				t.Error("the memory comes later")
			}
			checkDisk(t, f, "sb", disk)
			if got, err := os.ReadFile(f.layout("sb").hostPath("snap.mem")); err != nil || !bytes.Equal(got, mem) {
				t.Errorf("memory file: %d bytes, %v", len(got), err)
			}
		})
	}
}

// Where userfaultfd does not do what it says, one restore fails, before its
// guest runs, and the next ones wait for all of the memory.
func TestPagingThatDoesNotWork(t *testing.T) {
	f, _, _ := pagedFirecracker(t)
	f.pageMemory = func(context.Context, *net.UnixListener, pagedMemory, int) (guestPager, error) {
		return nil, fmt.Errorf("%w: not here", errPager)
	}
	_, open := newFakeS3(t)
	m, _, disk := storedVM(t, f, open(), "sb")
	spec := Spec{ID: "sb", DiskMiB: 8, OwnSnapshot: true}
	if _, err := f.Wake(t.Context(), spec, open(), m); !errors.Is(err, errPager) || errors.Is(err, ErrSnapshotUsed) {
		t.Fatalf("got %v", err)
	}
	if n := len(f.restores.loads); n != 0 {
		t.Errorf("%d loads never ended", n)
	}
	if _, err := f.Wake(t.Context(), spec, open(), m); err != nil {
		t.Fatal(err)
	}
	checkDisk(t, f, "sb", disk)
}

// Memory with a page that the node did not bring fails the wake before the guest
// runs, so the snapshot is still good and the next wake works.
func TestWakeWithAForeignPage(t *testing.T) {
	f, ctl, _ := pagedFirecracker(t)
	good := f.pageMemory
	f.pageMemory = func(_ context.Context, _ *net.UnixListener, mem pagedMemory, _ int) (guestPager, error) {
		return &testPager{mem: mem, may: make(chan struct{}), first: make(chan []int64, 1), odd: errForeignPage}, nil
	}
	_, open := newFakeS3(t)
	m, _, disk := storedVM(t, f, open(), "sb")
	spec := Spec{ID: "sb", DiskMiB: 8, OwnSnapshot: true}
	if _, err := f.Wake(t.Context(), spec, open(), m); !errors.Is(err, errForeignPage) || errors.Is(err, ErrSnapshotUsed) {
		t.Fatalf("got %v", err)
	}
	for _, c := range ctl.takeCalls() {
		if c.Path == "/vm" {
			t.Errorf("the guest ran: %s", c.Body)
		}
	}
	if n := len(f.restores.loads); n != 0 {
		t.Errorf("%d loads never ended", n)
	}
	f.pageMemory = good
	if _, err := f.Wake(t.Context(), spec, open(), m); err != nil {
		t.Fatal(err)
	}
	checkDisk(t, f, "sb", disk)
	if err := f.Destroy(t.Context(), "sb"); err != nil {
		t.Fatal(err)
	}
}

// A guest whose memory can't be had never sees something else instead.
func TestMemoryThatNeverComes(t *testing.T) {
	f, ctl, pagers := pagedFirecracker(t)
	_, open := newFakeS3(t)
	m, _, _ := storedVM(t, f, open(), "sb")
	if _, err := f.Wake(t.Context(), Spec{ID: "sb", DiskMiB: 8, OwnSnapshot: true}, open(), m); err != nil {
		t.Fatal(err)
	}
	p := <-pagers
	p.fail = errors.New("the bucket is gone")
	close(p.may)
	if err := f.WaitMemory(t.Context(), "sb"); !errors.Is(err, p.fail) {
		t.Fatalf("got %v", err)
	}
	if why, ended := f.Exited("sb"); !ended || !strings.Contains(why, "snapshot store") {
		t.Errorf("ended %t: %q", ended, why)
	}
	if v := ctl.vmmsCopy(); !v[len(v)-1].isDead() {
		t.Error("the VMM still runs")
	}
	if _, err := f.Snapshot(t.Context(), "sb", open(), "sandboxes/other/x/"); !errors.Is(err, p.fail) {
		t.Errorf("a snapshot of it: %v", err)
	}
	if err := f.Destroy(t.Context(), "sb"); err != nil {
		t.Fatal(err)
	}
}

// A part of the snapshot that is gone fails the wake, and leaves nothing.
func TestWakeWithoutItsDisk(t *testing.T) {
	f, _, pagers := pagedFirecracker(t)
	bucket, open := newFakeS3(t)
	m, _, _ := storedVM(t, f, open(), "sb")
	bucket.mu.Lock()
	for k := range bucket.objects {
		if strings.Contains(k, "/packs/") {
			delete(bucket.objects, k)
		}
	}
	bucket.mu.Unlock()
	if _, err := f.Wake(t.Context(), Spec{ID: "sb", DiskMiB: 8, OwnSnapshot: true}, open(), m); !errors.Is(err, snapshot.ErrNotFound) {
		t.Fatalf("got %v", err)
	}
	<-pagers
	if _, err := os.Stat(f.layout("sb").sandboxDir); err == nil {
		t.Error("its directory is left")
	}
	if _, err := f.get("sb"); err == nil {
		t.Error("the sandbox is left")
	}
}

// Something else that reads the memory of a new VMM leaves pages in it. The node
// ends that VMM and restores with another, with no trace of the first.
func TestRestoreAgainAfterAForeignPage(t *testing.T) {
	for _, how := range []string{"paged", "filled"} {
		for bad := 1; bad <= maxRestores; bad++ {
			t.Run(fmt.Sprintf("%s, %d bad", how, bad), func(t *testing.T) {
				f, ctl := warmFirecracker(t, nil)
				f.restores.open(1, 1) // a turn that is kept would block the next VMM
				_, open := newFakeS3(t)
				m, _, disk := storedVM(t, f, open(), "sb")
				dir := f.layout("sb").dir
				tries := 0
				try := func() error {
					tries++
					if _, err := os.Lstat(filepath.Join(dir, "left")); err == nil {
						t.Error("a file of the VMM before is still there")
					}
					if err := os.WriteFile(filepath.Join(dir, "left"), nil, 0o600); err != nil {
						t.Error(err)
					}
					if tries <= bad {
						return errForeignPage
					}
					return nil
				}
				spec := Spec{ID: "sb", DiskMiB: 8}
				if how == "paged" {
					spec.OwnSnapshot = true
					f.pageMemory = func(_ context.Context, _ *net.UnixListener, mem pagedMemory, _ int) (guestPager, error) {
						if err := try(); err != nil {
							return nil, err
						}
						p := &testPager{mem: mem, may: make(chan struct{}), first: make(chan []int64, 1)}
						close(p.may)
						return p, nil
					}
				} else {
					f.fillMemory = func(context.Context, *net.UnixListener, *os.File, int) error { return try() }
				}
				_, err := f.Wake(t.Context(), spec, open(), m)
				ctl.mu.Lock()
				vmms := len(ctl.vmms)
				ctl.mu.Unlock()
				if want := min(bad+1, maxRestores); tries != want || vmms != want {
					t.Errorf("%d tries with %d VMMs, want %d", tries, vmms, want)
				}
				if n := len(f.restores.loads); err != nil && n != 0 {
					t.Errorf("%d loads never ended", n)
				}
				if bad == maxRestores {
					if !errors.Is(err, errForeignPage) || errors.Is(err, ErrSnapshotUsed) {
						t.Fatalf("got %v", err)
					}
					if _, err := os.Lstat(dir); err == nil {
						t.Error("the failed wake left its files")
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				if f.noPaging.Load() {
					t.Error("later wakes wait for all of their memory")
				}
				checkDisk(t, f, "sb", disk)
				if err := f.Destroy(t.Context(), "sb"); err != nil {
					t.Fatal(err)
				}
			})
		}
	}
}
