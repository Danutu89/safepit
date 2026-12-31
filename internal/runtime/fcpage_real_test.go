//go:build linux

package runtime

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"os"
	"runtime"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/snapshot"
)

// A sandbox that wakes on a node which has nothing of it, from a bucket that is
// 30 ms away and gives each request 90 MB/s: with all of its memory first, as it
// comes, and once more when it is known what comes first. The guest finds what it
// left, gives memory back to the host, and is stored again without a hole.
func TestRealFirecrackerMemoryComesLater(t *testing.T) {
	f := realFirecracker(t, Options{})
	waitWarm(t, f)
	if !f.pagesMemory() {
		t.Fatalf("this machine can't bring memory later (%s, %s)", f.FirecrackerVersion, runtime.GOARCH)
	}
	bucket, open := newFakeS3(t)
	bucket.mu.Lock()
	bucket.delay, bucket.rate = 30*time.Millisecond, 90e6
	bucket.mu.Unlock()
	const some = 512
	spec := Spec{ID: "later", VCPUs: 2, MemoryMiB: 2048}
	// A connection to a guest does not survive a snapshot of it, so each use
	// makes its own, as the node does.
	user := func() memoryUser { return memoryUser{t, realFCGuest(t, f, spec.ID), spec.ID} }
	step(t, "create", func() error { _, err := f.Create(t.Context(), spec); return err })
	defer f.Destroy(context.Background(), spec.ID)
	user().fill(some)
	user().sh("write a file", "head -c 32M /dev/urandom > /root/data; sha256sum /root/data > /root/sum; sync")

	var m *snapshot.Manifest
	sleep := func() {
		t.Helper()
		step(t, "hibernate", func() (err error) {
			m, err = f.Hibernate(t.Context(), spec.ID, open(), "sandboxes/"+spec.ID+"/hibernate/")
			return err
		})
		if err := f.Destroy(t.Context(), spec.ID); err != nil {
			t.Fatal(err)
		}
	}
	// wake says how long it took until a first command answered.
	wake := func(how string, store *snapshot.S3, later bool) {
		t.Helper()
		bucket.mu.Lock()
		gets, sent := bucket.gets, bucket.sent
		bucket.mu.Unlock()
		spec := spec
		spec.OwnSnapshot = true
		from := time.Now()
		if _, err := f.Wake(t.Context(), spec, store, m); err != nil {
			t.Fatalf("%s: %v", how, err)
		}
		woke := time.Since(from)
		if r := realShell(t, user().c, "true"); r.ExitCode != 0 {
			t.Fatalf("%s: %+v", how, r)
		}
		first := time.Since(from)
		in, err := f.get(spec.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got := in.paging != nil; got != later {
			t.Fatalf("%s: its memory comes later: %t, want %t", how, got, later)
		}
		user().check(64)
		if err := f.WaitMemory(t.Context(), spec.ID); err != nil {
			t.Fatalf("%s: %v", how, err)
		}
		whole := time.Since(from)
		bucket.mu.Lock()
		gets, sent = bucket.gets-gets, bucket.sent-sent
		bucket.mu.Unlock()
		t.Logf("%s: awake after %d ms, first command after %d ms, all of the memory after %d ms; %d requests, %d MiB",
			how, woke.Milliseconds(), first.Milliseconds(), whole.Milliseconds(), gets, sent>>20)
		user().check(some)
		user().sh("check the file", "sha256sum -c /root/sum")
	}

	sleep()
	wake("all of the memory first", open(func(c *snapshot.S3Config) { c.NoLazyMemory = true }), false)
	sleep()
	wake("memory later", open(), true)
	for end := time.Now().Add(30 * time.Second); !bucket.has("mem.hot"); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("what it needed first was not kept")
		}
	}
	testNothingLeftOut(t, f, spec.ID)
	user().again(f, some)
	sleep()
	wake("memory later, known order", open(), true)
	limitStays(t, f, spec)

	// Frees memory while the rest of it is still on its way, and forks.
	sleep()
	own := spec
	own.OwnSnapshot = true
	step(t, "wake", func() error { _, err := f.Wake(t.Context(), own, open(), m); return err })
	user().free()
	user().fill(some)
	fork := Spec{ID: "laterfork", VCPUs: spec.VCPUs, MemoryMiB: spec.MemoryMiB}
	step(t, "fork", func() error { _, err := f.Fork(t.Context(), spec.ID, fork, func() {}); return err })
	defer f.Destroy(context.Background(), fork.ID)
	if f.MemoryPending(spec.ID) {
		t.Error("forked before all of the memory was there")
	}
	user().check(some)
	memoryUser{t, realFCGuest(t, f, fork.ID), fork.ID}.check(some)
	if err := f.Destroy(t.Context(), fork.ID); err != nil {
		t.Fatal(err)
	}

	// One that goes away on the way leaves nothing behind.
	sleep()
	bucket.mu.Lock()
	bucket.delay = 300 * time.Millisecond
	bucket.mu.Unlock()
	step(t, "wake", func() error { _, err := f.Wake(t.Context(), own, open(), m); return err })
	pending := f.MemoryPending(spec.ID)
	step(t, fmt.Sprintf("destroy, memory pending: %t", pending), func() error { return f.Destroy(t.Context(), spec.ID) })
	if n := len(f.restores.loads); n != 0 {
		t.Errorf("%d loads never ended", n)
	}
}

// The first VMM of each restore has a page that the node did not bring. The next
// one starts in the same jail, with memory that comes later and with all of it first.
func TestRealFirecrackerRestoresAgain(t *testing.T) {
	for _, mode := range []string{"jailer", "plain"} {
		t.Run(mode, func(t *testing.T) {
			f := realFirecracker(t, Options{NoJailer: mode == "plain"})
			waitWarm(t, f)
			if !f.pagesMemory() {
				t.Fatalf("this machine can't bring memory later (%s, %s)", f.FirecrackerVersion, runtime.GOARCH)
			}
			pagers, fills := 0, 0
			f.pageMemory = func(ctx context.Context, ln *net.UnixListener, mem pagedMemory, pid int) (guestPager, error) {
				p, err := startPager(ctx, ln, mem, pid)
				if pagers++; pagers == 1 && err == nil {
					return nil, errForeignPage
				}
				return p, err
			}
			_, open := newFakeS3(t)
			spec := Spec{ID: "again", MemoryMiB: 256, DiskMiB: 1024}
			step(t, "create", func() error { _, err := f.Create(t.Context(), spec); return err })
			defer f.Destroy(context.Background(), spec.ID)
			sh := func(cmd string) {
				t.Helper()
				if r := realShell(t, realFCGuest(t, f, spec.ID), cmd); r.ExitCode != 0 {
					t.Fatalf("%s: %+v", cmd, r)
				}
			}
			sh("head -c 32M /dev/urandom > /dev/shm/data; sha256sum /dev/shm/data > /root/sum")
			var m *snapshot.Manifest
			for _, how := range []string{"paged", "filled"} {
				step(t, "hibernate", func() (err error) {
					m, err = f.Hibernate(t.Context(), spec.ID, open(), "sandboxes/again/hibernate/")
					return err
				})
				if err := f.Destroy(t.Context(), spec.ID); err != nil {
					t.Fatal(err)
				}
				spec.OwnSnapshot = how == "paged"
				if how == "filled" {
					f.fillMemory = func(ctx context.Context, ln *net.UnixListener, mem *os.File, pid int) error {
						if fills++; fills == 1 {
							return errForeignPage
						}
						return loadMemory(ctx, ln, mem, pid)
					}
				}
				step(t, "wake, "+how, func() error { _, err := f.Wake(t.Context(), spec, open(), m); return err })
				sh("sha256sum -c /root/sum")
				if err := f.WaitMemory(t.Context(), spec.ID); err != nil {
					t.Fatal(err)
				}
			}
			if pagers != 2 || fills != 2 {
				t.Errorf("%d pagers and %d fills, want 2 of each", pagers, fills)
			}
		})
	}
}

// A sealed snapshot goes the same way as a plain one: the VM sleeps into a
// bucket that sees nothing of it, and wakes before all of its memory is there.
func TestRealFirecrackerSealed(t *testing.T) {
	f := realFirecracker(t, Options{})
	waitWarm(t, f)
	if !f.pagesMemory() {
		t.Fatalf("this machine can't bring memory later (%s, %s)", f.FirecrackerVersion, runtime.GOARCH)
	}
	bucket, open := newFakeS3(t)
	bucket.mu.Lock()
	bucket.delay, bucket.rate = 30*time.Millisecond, 90e6
	bucket.mu.Unlock()
	spec := Spec{ID: "sealed", MemoryMiB: 512, DiskMiB: 1024}
	const space = "sandboxes/sealed/"
	view := func() *snapshot.Sealed {
		t.Helper()
		v, err := open().Seal(bytes.Repeat([]byte{7}, snapshot.KeySize), space)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	step(t, "create", func() error { _, err := f.Create(t.Context(), spec); return err })
	defer f.Destroy(context.Background(), spec.ID)
	sh := func(cmd string) {
		t.Helper()
		if r := realShell(t, realFCGuest(t, f, spec.ID), cmd); r.ExitCode != 0 {
			t.Fatalf("%s: %+v", cmd, r)
		}
	}
	// Text that neither deflate nor the template hides, in memory and on disk.
	const mark = "SAFEPIT-SEALED-MARK-7f3c91"
	sh("printf %s " + mark + " > /dev/shm/mark; printf %s " + mark + " > /root/mark; head -c 64M /dev/urandom > /dev/shm/data; sha256sum /dev/shm/data > /root/sum; sync")
	for _, how := range []string{"first", "again"} {
		var m *snapshot.Manifest
		step(t, "hibernate", func() (err error) {
			m, err = f.Hibernate(t.Context(), spec.ID, view().New(), space+"hibernate/")
			return err
		})
		if err := f.Destroy(t.Context(), spec.ID); err != nil {
			t.Fatal(err)
		}
		if m.Format != snapshot.FormatSealed || m.Run == "" {
			t.Fatalf("%s: format %d, run %q", how, m.Format, m.Run)
		}
		bucket.mu.Lock()
		for key, b := range bucket.objects {
			if bytes.Contains(b, []byte(mark)) {
				t.Errorf("%s: %s shows what the sandbox holds", how, key)
			}
		}
		bucket.mu.Unlock()
		own := spec
		own.OwnSnapshot = true
		if _, err := f.Wake(t.Context(), own, open(), m); err == nil {
			t.Fatalf("%s: woke without the key", how)
		}
		store, err := view().Of(m)
		if err != nil {
			t.Fatal(err)
		}
		step(t, "wake", func() error { _, err := f.Wake(t.Context(), own, store, m); return err })
		if in, err := f.get(spec.ID); err != nil || in.paging == nil {
			t.Fatalf("%s: its memory does not come later: %v", how, err)
		}
		sh("sha256sum -c /root/sum && grep -q " + mark + " /dev/shm/mark /root/mark")
		if err := f.WaitMemory(t.Context(), spec.ID); err != nil {
			t.Fatal(err)
		}
	}
}
