package runtime

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/guest"
	"github.com/Danutu89/safepit/internal/snapshot"
)

func shareKey(seed byte) (ed25519.PrivateKey, ed25519.PublicKey) {
	k := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{seed}, ed25519.SeedSize))
	return k, k.Public().(ed25519.PublicKey)
}

// takers and publishers of the tests use this key.
var sharePrivate, sharePublic = shareKey(1)

func publisher(store *snapshot.S3) *TemplateShare {
	return &TemplateShare{Store: store, Sign: sharePrivate}
}

func taker(store *snapshot.S3) *TemplateShare {
	return &TemplateShare{Store: store, Trust: []ed25519.PublicKey{sharePublic}}
}

// sharingNode is a node of its own on a machine like that of the others. It is
// not open yet.
func sharingNode(t *testing.T, share *TemplateShare) (*Firecracker, *fakeVMMCtl) {
	t.Helper()
	f, ctl := warmFirecracker(t, nil)
	f.FirecrackerVersion, f.HostCPU, f.Share = "Firecracker v1.15.0", "model-1", share
	f.warm.hostCPU, f.warm.hostBuild, f.warm.offerPause = "features", "Linux version 6", time.Millisecond
	return f, ctl
}

// noBoot keeps the VMs of a node from booting until the function it returns is
// called, or the test ends.
func noBoot(t *testing.T, ctl *fakeVMMCtl) (release func()) {
	gate := make(chan struct{})
	var once sync.Once
	release = func() { once.Do(func() { close(gate) }) }
	t.Cleanup(release)
	was := ctl.refuse
	ctl.refuse = func(path string) bool {
		if path == "/boot-source" {
			<-gate
		}
		return was != nil && was(path)
	}
	return release
}

func isTaken(f *Firecracker, key string) bool {
	_, err := os.Stat(filepath.Join(f.warmDir(), key, takenMark))
	return err == nil
}

// oneSnapshot waits for the snapshot of a node and says whether it came from the
// store.
func oneSnapshot(t *testing.T, f *Firecracker) (taken bool) {
	t.Helper()
	got := waitWarm(t, f)
	if len(got) != 1 || strings.Contains(got[0], ".tmp") {
		t.Fatalf("snapshots: %v, want one", got)
	}
	return isTaken(f, got[0])
}

// publishOne has a node make and publish the default snapshot, and ends it.
func publishOne(t *testing.T, store *snapshot.S3) {
	t.Helper()
	f, _ := sharingNode(t, publisher(store))
	openWarm(t, f)
	if oneSnapshot(t, f) {
		t.Fatal("the first node took a snapshot")
	}
	f.warm.offers.Wait()
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

// restoredHere creates a sandbox and wants it restored.
func restoredHere(t *testing.T, f *Firecracker, id string) {
	t.Helper()
	inst, err := f.Create(t.Context(), Spec{ID: id, Env: map[string]string{"MINE": id}})
	if err != nil {
		t.Fatal(err)
	}
	if !inst.GuestTold {
		t.Errorf("%s booted", id)
	}
	if got := warmExec(t, f, id, "echo $MINE $SAFEPIT_SANDBOX_ID"); got != id+" "+id {
		t.Errorf("%s has the environment %q", id, got)
	}
}

func TestSharedSnapshotIsTaken(t *testing.T) {
	bucket, open := newFakeS3(t)
	publishOne(t, open())
	if !bucket.has("templates/") {
		t.Fatal("nothing was published")
	}
	f, ctl := sharingNode(t, taker(open()))
	noBoot(t, ctl)
	openWarm(t, f)
	if !oneSnapshot(t, f) {
		t.Fatal("the node made its own snapshot")
	}
	if f.isKnown("template-") || len(f.insts) != 0 {
		t.Error("a VM of the template is still there")
	}
	if left, _ := os.ReadDir(f.DataDir); len(left) != 1 {
		t.Errorf("left in the data directory: %v", left)
	}
	if !bucket.has("/used") {
		t.Error("the snapshot was not marked as used")
	}
	ctl.takeCalls()
	for _, id := range []string{"sb-one", "sb-two"} {
		restoredHere(t, f, id)
	}
	if n := called(ctl.takeCalls(), "/boot-source"); n != 0 {
		t.Errorf("%d VMs booted", n)
	}

	// It is still there for the next process, which has nothing to ask the store.
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	bucket.mu.Lock()
	bucket.refuse = func(method, key string) bool { t.Errorf("%s %s", method, key); return true }
	bucket.mu.Unlock()
	next, _ := sharingNode(t, taker(open()))
	next.Binary, next.KernelPath, next.TemplatesDir, next.DataDir = f.Binary, f.KernelPath, f.TemplatesDir, f.DataDir
	openWarm(t, next)
	if !oneSnapshot(t, next) {
		t.Error("the next process made another one")
	}
}

// Whatever is wrong with the store, the node has its own snapshot as soon as
// without one, and its creates don't notice.
func TestSharedStoreNeverHoldsUpANode(t *testing.T) {
	t.Run("hangs", func(t *testing.T) {
		bucket, open := newFakeS3(t)
		publishOne(t, open())
		gate := make(chan struct{})
		defer close(gate)
		var held atomic.Int32
		bucket.mu.Lock()
		bucket.hold = func(string) { held.Add(1); <-gate }
		bucket.mu.Unlock()
		f, _ := sharingNode(t, taker(open()))
		openWarm(t, f)
		// Nobody answered, and the build is over.
		if oneSnapshot(t, f) {
			t.Error("taken from a store that doesn't answer")
		}
		restoredHere(t, f, "sb-one")
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
	})
	for name, refuse := range map[string]func(method, key string) bool{
		"refuses everything": func(string, string) bool { return true },
		"refuses the files":  func(_, key string) bool { return !strings.HasSuffix(key, "/manifest.json") },
		"refuses the blocks": func(_, key string) bool { return strings.Contains(key, "/packs/") || strings.Contains(key, "/blocks/") },
	} {
		t.Run(name, func(t *testing.T) {
			bucket, open := newFakeS3(t)
			publishOne(t, open())
			bucket.mu.Lock()
			bucket.refuse = refuse
			bucket.mu.Unlock()
			f, ctl := sharingNode(t, taker(open(func(c *snapshot.S3Config) { c.CacheDir = "" })))
			release := noBoot(t, ctl)
			openWarm(t, f)
			waitTakes(t, f)
			release()
			if oneSnapshot(t, f) {
				t.Error("taken all the same")
			}
			restoredHere(t, f, "sb-one")
		})
	}
	for name, spoil := range map[string]func(b []byte) []byte{
		"empty":   func([]byte) []byte { return nil },
		"cut":     func(b []byte) []byte { return b[:len(b)/2] },
		"changed": func(b []byte) []byte { b = bytes.Clone(b); b[len(b)/2] ^= 1; return b },
	} {
		t.Run("has "+name+" objects", func(t *testing.T) {
			bucket, open := newFakeS3(t)
			publishOne(t, open())
			bucket.mu.Lock()
			var keys []string
			good := map[string][]byte{}
			for k, b := range bucket.objects {
				if strings.HasPrefix(k, "templates/") && !strings.HasSuffix(k, "/used") {
					keys = append(keys, k)
				}
				good[k] = b
			}
			bucket.mu.Unlock()
			for _, key := range keys {
				bucket.mu.Lock()
				bucket.objects[key] = spoil(good[key])
				bucket.mu.Unlock()
				f, ctl := sharingNode(t, taker(open()))
				release := noBoot(t, ctl)
				openWarm(t, f)
				waitTakes(t, f)
				release()
				if oneSnapshot(t, f) {
					t.Errorf("taken with %s %s", name, key)
				}
				restoredHere(t, f, "sb-one")
				bucket.mu.Lock()
				bucket.objects[key] = good[key]
				bucket.mu.Unlock()
			}
		})
	}
}

// waitTakes waits until the node has given up on the store.
func waitTakes(t *testing.T, f *Firecracker) {
	t.Helper()
	for until := time.Now().Add(30 * time.Second); f.warm.looked.Load() == 0; time.Sleep(time.Millisecond) {
		if time.Now().After(until) {
			t.Fatal("the node still waits for the store")
		}
	}
}

// The node's own snapshot wins when it is ready first, and then the download
// stops.
func TestOwnSnapshotEndsTheDownload(t *testing.T) {
	bucket, open := newFakeS3(t)
	publishOne(t, open())
	asked := make(chan struct{})
	var once sync.Once
	gate := make(chan struct{})
	defer close(gate)
	bucket.mu.Lock()
	bucket.hold = func(string) { once.Do(func() { close(asked) }); <-gate }
	bucket.mu.Unlock()
	f, ctl := sharingNode(t, taker(open()))
	release := noBoot(t, ctl)
	openWarm(t, f)
	<-asked
	if f.warm.looked.Load() != 0 {
		t.Error("the node gave up on the store before its own snapshot was ready")
	}
	release()
	if oneSnapshot(t, f) {
		t.Error("taken from a store that doesn't answer")
	}
	if f.warm.looked.Load() != 1 {
		t.Error("the download goes on")
	}
}

// A snapshot that is good and signed but does not run on this machine is found
// out before a create gets it.
func TestSharedSnapshotThatDoesNotRunHere(t *testing.T) {
	for name, set := range map[string]func(ctl *fakeVMMCtl, broken *atomic.Bool){
		"does not load": func(ctl *fakeVMMCtl, broken *atomic.Bool) {
			ctl.refuse = func(path string) bool { return path == "/snapshot/load" && broken.Load() }
		},
		"is not locked": func(ctl *fakeVMMCtl, broken *atomic.Bool) {
			locked := ctl.newGuest
			ctl.newGuest = func(v *fakeVMM) http.Handler {
				if !broken.Load() {
					return locked(v)
				}
				s, err := guest.New(guest.Config{Root: t.TempDir(), StateDir: t.TempDir()})
				if err != nil {
					t.Error(err)
					return http.NotFoundHandler()
				}
				t.Cleanup(func() { s.Close() })
				return s.ControlHandler()
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, open := newFakeS3(t)
			publishOne(t, open())
			f, ctl := sharingNode(t, taker(open()))
			var broken atomic.Bool
			broken.Store(true)
			set(ctl, &broken)
			release := noBoot(t, ctl)
			openWarm(t, f)
			waitTakes(t, f)
			broken.Store(false)
			release()
			if oneSnapshot(t, f) {
				t.Error("the node keeps it")
			}
			if f.isKnown("template-") {
				t.Error("the VM that tried it is still there")
			}
			restoredHere(t, f, "sb-one")
		})
	}
}

// One that worked once and then fails a create is not taken again.
func TestSharedSnapshotThatFailsACreateIsReplaced(t *testing.T) {
	_, open := newFakeS3(t)
	publishOne(t, open())
	f, ctl := sharingNode(t, taker(open()))
	var broken atomic.Bool
	ctl.refuse = func(path string) bool { return path == "/snapshot/load" && broken.Load() }
	release := noBoot(t, ctl)
	openWarm(t, f)
	if !oneSnapshot(t, f) {
		t.Fatal("not taken")
	}
	release()
	broken.Store(true)
	if inst, err := f.Create(t.Context(), Spec{ID: "sb-one"}); err != nil || inst.GuestTold {
		t.Fatalf("%+v, %v", inst, err)
	}
	broken.Store(false)
	if inst, err := f.Create(t.Context(), Spec{ID: "sb-two"}); err != nil || inst.GuestTold {
		t.Fatalf("%+v, %v", inst, err)
	}
	if oneSnapshot(t, f) {
		t.Error("it was taken again")
	}
	restoredHere(t, f, "sb-three")
}

func TestSharedSnapshotOfAnotherKeyIsNotTaken(t *testing.T) {
	_, open := newFakeS3(t)
	publishOne(t, open())
	_, other := shareKey(2)
	f, ctl := sharingNode(t, &TemplateShare{Store: open(), Trust: []ed25519.PublicKey{other}})
	release := noBoot(t, ctl)
	openWarm(t, f)
	waitTakes(t, f)
	release()
	if oneSnapshot(t, f) {
		t.Error("taken from a key that nobody trusts")
	}
}

// A key that is trusted signs a snapshot whose files are not those of such a VM.
func TestSharedSnapshotThatDoesNotFit(t *testing.T) {
	const diskSize = int64(fcDefaultDisk) << 20
	for name, sizes := range map[string]map[string]int64{
		"no disk":       {"snap.state": 10, "snap.mem": 10},
		"another file":  {"snap.state": 10, "snap.mem": 10, "rootfs.ext4": diskSize, "more": 1},
		"a big memory":  {"snap.state": 10, "snap.mem": 1 << 40, "rootfs.ext4": diskSize},
		"a big state":   {"snap.state": maxVMState + 1, "snap.mem": 10, "rootfs.ext4": diskSize},
		"a big disk":    {"snap.state": 10, "snap.mem": 10, "rootfs.ext4": diskSize + 1<<20},
		"a small disk":  {"snap.state": 10, "snap.mem": 10, "rootfs.ext4": diskSize - 1<<20},
		"nothing wrong": {"snap.state": 10, "snap.mem": 10, "rootfs.ext4": diskSize},
	} {
		t.Run(name, func(t *testing.T) {
			bucket, open := newFakeS3(t)
			f, ctl := sharingNode(t, taker(open()))
			release := noBoot(t, ctl)
			made, err := f.sharedKey(t.Context(), Spec{})
			if err == nil {
				t.Fatal("the key of a Firecracker that is not there")
			}
			f.Binary = filepath.Join(filepath.Dir(f.KernelPath), "firecracker")
			if err := os.WriteFile(f.Binary, []byte("BINARY"), 0o755); err != nil {
				t.Fatal(err)
			}
			if made, err = f.sharedKey(t.Context(), Spec{}); err != nil {
				t.Fatal(err)
			}
			var files []snapshot.TemplateFile
			dir := t.TempDir()
			for file, size := range sizes {
				fh, err := os.Create(filepath.Join(dir, file))
				if err != nil {
					t.Fatal(err)
				}
				defer fh.Close()
				if err := fh.Truncate(size); err != nil {
					t.Fatal(err)
				}
				files = append(files, snapshot.TemplateFile{Name: file, File: fh})
			}
			if ok, _, err := open().PublishTemplate(t.Context(), sharePrivate, nil, made, files); !ok || err != nil {
				t.Fatal(ok, err)
			}
			bucket.mu.Lock()
			bucket.refuse = func(_, key string) bool {
				if strings.Contains(key, "/packs/") {
					t.Errorf("%s was downloaded", key)
				}
				return false
			}
			bucket.mu.Unlock()
			openWarm(t, f)
			if name == "nothing wrong" {
				if !oneSnapshot(t, f) {
					t.Error("not taken")
				}
				return
			}
			waitTakes(t, f)
			release()
			if oneSnapshot(t, f) {
				t.Error("taken")
			}
		})
	}
}

// Two nodes agree on a key only when all that a snapshot depends on is equal.
func TestSharedKey(t *testing.T) {
	node := func(t *testing.T) *Firecracker {
		f, _ := sharingNode(t, nil)
		f.Binary = filepath.Join(filepath.Dir(f.KernelPath), "firecracker")
		if err := os.WriteFile(f.Binary, []byte("BINARY"), 0o755); err != nil {
			t.Fatal(err)
		}
		return f
	}
	key := func(t *testing.T, f *Firecracker, spec Spec) string {
		t.Helper()
		k, err := f.sharedKey(t.Context(), spec)
		if err != nil {
			t.Fatal(err)
		}
		return k
	}
	want := key(t, node(t), Spec{})
	if got := key(t, node(t), Spec{ID: "sb-secret", Env: map[string]string{"TOKEN": "x"}, CACert: []byte("x")}); got != want {
		t.Errorf("two nodes alike:\n%s\n%s", got, want)
	}
	write := func(path string) func(t *testing.T, f *Firecracker, s *Spec) {
		return func(t *testing.T, f *Firecracker, s *Spec) {
			p := map[string]string{"kernel": f.KernelPath, "image": f.templateRootfs(Spec{}), "binary": f.Binary}[path]
			b, err := os.ReadFile(p)
			if err != nil {
				t.Fatal(err)
			}
			b[0] ^= 1 // as long as before
			if err := os.WriteFile(p, b, 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	for name, change := range map[string]func(t *testing.T, f *Firecracker, s *Spec){
		"kernel": write("kernel"), "image": write("image"), "Firecracker binary": write("binary"),
		"Firecracker version": func(_ *testing.T, f *Firecracker, _ *Spec) { f.FirecrackerVersion = "Firecracker v1.15.1" },
		"CPU template":        func(_ *testing.T, f *Firecracker, _ *Spec) { f.CPUTemplate = "T2" },
		"CPU model":           func(_ *testing.T, f *Firecracker, _ *Spec) { f.HostCPU = "model-2" },
		"CPU features":        func(_ *testing.T, f *Firecracker, _ *Spec) { f.warm.hostCPU = "fewer" },
		"host kernel":         func(_ *testing.T, f *Firecracker, _ *Spec) { f.warm.hostBuild = "Linux version 7" },
		"jailer":              func(_ *testing.T, f *Firecracker, _ *Spec) { f.Jailer = "/usr/bin/jailer" },
		"vCPUs":               func(_ *testing.T, _ *Firecracker, s *Spec) { s.VCPUs = 3 },
		"memory":              func(_ *testing.T, _ *Firecracker, s *Spec) { s.MemoryMiB = 1000 },
		"disk":                func(_ *testing.T, _ *Firecracker, s *Spec) { s.DiskMiB = 9000 },
	} {
		f, spec := node(t), Spec{}
		change(t, f, &spec)
		if got := key(t, f, spec); got == want {
			t.Errorf("another %s has the same key", name)
		}
	}
	// The balloon and the drive follow the version and an option.
	a, b := node(t), node(t)
	a.FirecrackerVersion, b.FirecrackerVersion, b.NoFreePageReporting = "Firecracker v1.19.0", "Firecracker v1.19.0", true
	if key(t, a, Spec{}) == key(t, b, Spec{}) {
		t.Error("another balloon has the same key")
	}
	for name, change := range map[string]func(f *Firecracker){
		"Firecracker version": func(f *Firecracker) { f.FirecrackerVersion = "" },
		"CPU model":           func(f *Firecracker) { f.HostCPU = "" },
		"CPU features":        func(f *Firecracker) { f.warm.hostCPU = "" },
		"host kernel":         func(f *Firecracker) { f.warm.hostBuild = "" },
	} {
		f := node(t)
		change(f)
		if k, err := f.sharedKey(t.Context(), Spec{}); err == nil {
			t.Errorf("a key without a known %s: %s", name, k)
		}
	}
}

func TestCPUDetails(t *testing.T) {
	const one = "processor\t: 0\nvendor_id\t: GenuineIntel\nmodel\t\t: 85\nmicrocode\t: 0x1\ncpu MHz\t\t: 2000.1\nflags\t\t: fpu vme\n\nprocessor\t: 1\nflags\t\t: other\n"
	want := cpuDetails(one)
	for name, info := range map[string]string{
		"another clock":            strings.Replace(one, "2000.1", "3100.7", 1),
		"another second processor": strings.Replace(one, "other", "x", 1),
	} {
		if cpuDetails(info) != want {
			t.Errorf("%s is another CPU", name)
		}
	}
	for name, info := range map[string]string{
		"features":  strings.Replace(one, "fpu vme", "fpu", 1),
		"microcode": strings.Replace(one, "0x1", "0x2", 1),
		"model":     strings.Replace(one, "85", "86", 1),
	} {
		if cpuDetails(info) == want {
			t.Errorf("other %s are the same CPU", name)
		}
	}
	if got := cpuDetails("processor : 0\ncpu MHz : 1\n"); got != "" {
		t.Errorf("nothing is known, and it is %q", got)
	}
}

func TestPublishWhatTheNodeMade(t *testing.T) {
	t.Run("not without the key", func(t *testing.T) {
		bucket, open := newFakeS3(t)
		f, _ := sharingNode(t, taker(open()))
		openWarm(t, f)
		waitWarm(t, f)
		restoredHere(t, f, "sb-one")
		f.warm.offers.Wait()
		if bucket.has("") {
			t.Error("a node without the key wrote to the store")
		}
	})
	t.Run("again after a failure, and after a restart", func(t *testing.T) {
		bucket, open := newFakeS3(t)
		refuse := func(on bool) {
			bucket.mu.Lock()
			defer bucket.mu.Unlock()
			bucket.refuse = func(method, _ string) bool { return on && method == "PUT" }
		}
		refuse(true)
		f, ctl := sharingNode(t, publisher(open()))
		openWarm(t, f)
		waitWarm(t, f)
		f.warm.offers.Wait()
		refuse(false)
		restoredHere(t, f, "sb-one")
		f.warm.offers.Wait()
		if bucket.has("manifest.json") {
			t.Error("it is tried again at once")
		}
		f.warm.mu.Lock()
		for _, tpl := range f.warm.templates {
			tpl.offered = tpl.offered.Add(-offerRetry)
		}
		f.warm.mu.Unlock()
		restoredHere(t, f, "sb-two")
		f.warm.offers.Wait()
		if !bucket.has("manifest.json") {
			t.Error("not published once the store works")
		}

		bucket.mu.Lock()
		clear(bucket.objects)
		bucket.mu.Unlock()
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
		next, _ := sharingNode(t, publisher(open()))
		next.Binary, next.KernelPath, next.TemplatesDir, next.DataDir, next.StartVMM = f.Binary, f.KernelPath, f.TemplatesDir, f.DataDir, ctl.start
		openWarm(t, next)
		waitWarm(t, next)
		next.warm.offers.Wait()
		if !bucket.has("manifest.json") {
			t.Error("the next process did not publish the snapshot that it found")
		}
	})
	t.Run("not what it took", func(t *testing.T) {
		bucket, open := newFakeS3(t)
		publishOne(t, open())
		f, ctl := sharingNode(t, publisher(open()))
		noBoot(t, ctl)
		openWarm(t, f)
		if !oneSnapshot(t, f) {
			t.Fatal("a node that publishes does not trust its own key")
		}
		bucket.mu.Lock()
		clear(bucket.objects)
		bucket.mu.Unlock()
		restoredHere(t, f, "sb-one")
		f.warm.offers.Wait()
		// Nor does the next process.
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
		next, _ := sharingNode(t, publisher(open()))
		next.Binary, next.KernelPath, next.TemplatesDir, next.DataDir = f.Binary, f.KernelPath, f.TemplatesDir, f.DataDir
		openWarm(t, next)
		waitWarm(t, next)
		next.warm.offers.Wait()
		if bucket.has("manifest.json") {
			t.Error("a node signed what another one made")
		}
	})
	t.Run("nothing of a sandbox", func(t *testing.T) {
		const secret = "SECRET-IN-THE-STORE"
		bucket, open := newFakeS3(t)
		f, _ := sharingNode(t, publisher(open()))
		openWarm(t, f)
		waitWarm(t, f)
		for _, id := range []string{"sb-first", "sb-second"} {
			if _, err := f.Create(t.Context(), Spec{ID: id, MemoryMiB: 1024, Env: map[string]string{"TOKEN": secret}}); err != nil {
				t.Fatal(err)
			}
			waitWarm(t, f)
		}
		f.warm.offers.Wait()
		bucket.mu.Lock()
		defer bucket.mu.Unlock()
		manifests := 0
		for k, b := range bucket.objects {
			if strings.HasSuffix(k, "/manifest.json") {
				manifests++
			}
			for _, s := range []string{secret, "sb-first", "sb-second"} {
				if strings.Contains(k, s) || bytes.Contains(b, []byte(s)) {
					t.Errorf("%s has %s", k, s)
				}
			}
		}
		if manifests != 2 {
			t.Errorf("%d snapshots were published, want those of both sizes", manifests)
		}
	})
}

// The template is replaced while its snapshot waits to be published, or while one
// is downloaded for it.
func TestSharedSnapshotOfATemplateThatChanged(t *testing.T) {
	bucket, open := newFakeS3(t)
	f, _ := sharingNode(t, publisher(open()))
	f.warm.offerPause = 200 * time.Millisecond
	openWarm(t, f)
	waitWarm(t, f)
	if err := os.WriteFile(f.templateRootfs(Spec{}), []byte("ANOTHER"), 0o644); err != nil {
		t.Fatal(err)
	}
	f.warm.offers.Wait()
	if bucket.has("manifest.json") {
		t.Error("published under the key of another image")
	}

	bucket, open = newFakeS3(t)
	publishOne(t, open())
	taking, ctl := sharingNode(t, taker(open()))
	release := noBoot(t, ctl)
	bucket.mu.Lock()
	bucket.hold = func(key string) {
		if strings.HasSuffix(key, "/manifest.json") {
			_ = os.WriteFile(taking.templateRootfs(Spec{}), []byte("ANOTHER"), 0o644)
		}
	}
	bucket.mu.Unlock()
	openWarm(t, taking)
	waitTakes(t, taking)
	release()
	if oneSnapshot(t, taking) {
		t.Error("taken for another image")
	}
}

// A node that ends does not wait for the store.
func TestCloseEndsTheSharing(t *testing.T) {
	for name, share := range map[string]func(*snapshot.S3) *TemplateShare{"take": taker, "publish": publisher} {
		t.Run(name, func(t *testing.T) {
			bucket, open := newFakeS3(t)
			if name == "take" {
				publishOne(t, open())
			}
			gate, asked := make(chan struct{}), make(chan struct{})
			defer close(gate)
			var once sync.Once
			bucket.mu.Lock()
			bucket.hold = func(string) { once.Do(func() { close(asked) }); <-gate }
			bucket.mu.Unlock()
			f, ctl := sharingNode(t, share(open()))
			if name == "take" {
				noBoot(t, ctl)
			}
			openWarm(t, f)
			<-asked
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			closed := make(chan error, 1)
			go func() { closed <- f.Close() }()
			select {
			case err := <-closed:
				if err != nil {
					t.Error(err)
				}
			case <-ctx.Done():
				t.Fatal("Close waits for the store")
			}
			entries, err := os.ReadDir(f.warmDir())
			if err != nil {
				t.Fatal(err)
			}
			if slices.ContainsFunc(entries, func(e os.DirEntry) bool { return strings.HasSuffix(e.Name(), ".tmp") }) {
				t.Errorf("left: %v", entries)
			}
		})
	}
}
