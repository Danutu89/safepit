package snapshot

import (
	"context"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// age makes the objects under prefix (without the store's own) d older.
func (f *fakeS3) age(prefix string, d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for k, o := range f.objects {
		if strings.HasPrefix(k, "snap/"+prefix) {
			o.mod = o.mod.Add(-d)
			f.objects[k] = o
		}
	}
}

// ageMarks makes the store forget that it marked its images a moment ago.
func ageMarks(s *S3, d time.Duration) {
	s.baseMu.Lock()
	defer s.baseMu.Unlock()
	for _, b := range s.baseImages {
		b.mu.Lock()
		b.used = b.used.Add(-d)
		b.mu.Unlock()
	}
}

// imageFixture is a bucket with an image that the disk of sandbox a uses.
type imageFixture struct {
	f          *fakeS3
	s          *S3
	image, own string // the template's image, a sandbox's disk
	id         string
}

func newImageFixture(t *testing.T) *imageFixture {
	t.Helper()
	x := &imageFixture{f: newFakeS3(t)}
	x.s = newBlockS3(t, x.f)
	dir := t.TempDir()
	x.image = sparseFile(t, dir, "template.ext4", 1<<20, map[int64]int64{0: 10, 1: 11, 2: 12})
	x.own = filepath.Join(dir, "rootfs.ext4")
	cloneFile(t, x.image, x.own)
	writeBlock(t, x.own, 2, 50)
	x.snapshot(t, x.s, "a")
	for _, k := range x.f.keys("bases/") {
		if id, ok := strings.CutSuffix(strings.TrimPrefix(k, "bases/"), "/index.blocks"); ok {
			x.id = id
		}
	}
	if x.id == "" {
		t.Fatalf("no image in %v", x.f.keys(""))
	}
	return x
}

func (x *imageFixture) snapshot(t *testing.T, s *S3, sandbox string) BlockStats {
	t.Helper()
	return putFile(t, s, newManifest(), "sandboxes/"+sandbox+"/hibernate/", "rootfs", x.own, BlockOptions{Base: x.image})
}

// restores checks the snapshot of a sandbox on a node that has no image.
func (x *imageFixture) restores(t *testing.T, sandbox string) {
	t.Helper()
	p, err := newBlockS3(t, x.f).LocalPath("sandboxes/" + sandbox + "/hibernate/rootfs.blocks")
	if err != nil {
		t.Fatalf("the snapshot of %s is lost: %v", sandbox, err)
	}
	sameBytes(t, p, x.own)
}

func (x *imageFixture) prune(t *testing.T, del bool) string {
	t.Helper()
	r, err := newBlockS3(t, x.f).PruneBases(context.Background(), PruneOptions{OlderThan: 48 * time.Hour, Delete: del})
	if err != nil {
		t.Fatal(err)
	}
	if len(r) != 1 || r[0].ID != x.id {
		t.Fatalf("report %+v, want the image %s", r, x.id)
	}
	return r[0].State
}

func TestPruneBases(t *testing.T) {
	x := newImageFixture(t)
	const week = 7 * 24 * time.Hour

	// Named by a list, however old.
	x.f.age("", week)
	if got := x.prune(t, true); got != BaseInUse {
		t.Fatalf("a named image is %q", got)
	}
	x.restores(t, "a")

	// Named by nobody, but used a moment ago.
	x.snapshot(t, x.s, "b")
	ageMarks(x.s, week)
	x.snapshot(t, x.s, "b")
	deletePrefix(t, x.s, "sandboxes/")
	if got := x.prune(t, true); got != BaseRecent {
		t.Fatalf("an image used just now is %q", got)
	}

	// Only reported unless asked to delete.
	x.f.age("", week)
	before := len(x.f.keys(""))
	if got := x.prune(t, false); got != BaseUnused || len(x.f.keys("")) != before {
		t.Fatalf("the report says %q and left %d objects of %d", got, len(x.f.keys("")), before)
	}
	if got := x.prune(t, true); got != BaseDeleted {
		t.Fatalf("an unused image is %q", got)
	}
	if left := x.f.keys(""); len(left) != 0 {
		t.Fatalf("left %v", left)
	}

	// A node that still has the image in memory stores it again.
	ageMarks(x.s, week)
	if st := x.snapshot(t, x.s, "c"); st.BaseSent == 0 || st.BaseBlocks != 2 {
		t.Fatalf("after the prune %+v", st)
	}
	x.restores(t, "c")
}

// A list the prune can't read may name any image.
func TestPruneBasesStopsAtAnUnreadableList(t *testing.T) {
	x := newImageFixture(t)
	ctx := context.Background()
	deletePrefix(t, x.s, "sandboxes/")
	if _, err := x.s.Put(ctx, "sandboxes/z/hibernate/rootfs.blocks", strings.NewReader(`{"format":2}`)); err != nil {
		t.Fatal(err)
	}
	x.f.age("", 7*24*time.Hour)
	before := len(x.f.keys(""))
	if _, err := x.s.PruneBases(ctx, PruneOptions{OlderThan: 48 * time.Hour, Delete: true}); err == nil {
		t.Fatal("it went on")
	}
	if got := len(x.f.keys("")); got != before {
		t.Fatalf("%d objects of %d left", got, before)
	}
}

func TestPruneBasesRefusesAShortAge(t *testing.T) {
	s := newBlockS3(t, newFakeS3(t))
	if _, err := s.PruneBases(context.Background(), PruneOptions{OlderThan: 23 * time.Hour, Delete: true}); err == nil {
		t.Fatal("23 h was accepted")
	}
}

// before sets what runs before each request reaches the bucket.
func (f *fakeS3) before(hook func(method, key string)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hook = hook
}

// atStep runs do before request number step reaches the bucket, once, and says
// whether it came to that. Requests come in parallel.
func (f *fakeS3) atStep(step int, do func()) (ran *atomic.Bool) {
	var n atomic.Int64
	ran = new(atomic.Bool)
	f.before(func(string, string) {
		if n.Add(1)-1 != int64(step) {
			return
		}
		ran.Store(true)
		f.before(nil)
		do()
	})
	return ran
}

// A node starts to use the image at every point of a prune: whoever comes
// second gives way, and the node's snapshot restores.
func TestPruneBasesAgainstANodeAtEveryStep(t *testing.T) {
	for step := 0; ; step++ {
		x := newImageFixture(t)
		deletePrefix(t, x.s, "sandboxes/")
		x.f.age("", 7*24*time.Hour)
		ageMarks(x.s, 7*24*time.Hour)

		ran := x.f.atStep(step, func() { x.snapshot(t, x.s, "late") })
		if _, err := newBlockS3(t, x.f).PruneBases(context.Background(), PruneOptions{OlderThan: 48 * time.Hour, Delete: true}); err != nil {
			t.Fatalf("step %d: %v", step, err)
		}
		x.f.before(nil)
		if !ran.Load() {
			if step < 8 {
				t.Fatalf("a prune took only %d requests", step)
			}
			return
		}
		x.restores(t, "late")
		// Nothing that keeps nodes from the image stays behind.
		for _, k := range x.f.keys("bases/") {
			if strings.Contains(k, "/retired/") {
				t.Fatalf("step %d: left %s", step, k)
			}
		}
	}
}

// A whole prune runs at every point of a node's snapshot.
func TestANodeAgainstAPruneAtEveryStep(t *testing.T) {
	for step := 0; ; step++ {
		x := newImageFixture(t)
		deletePrefix(t, x.s, "sandboxes/")
		x.f.age("", 7*24*time.Hour)
		ageMarks(x.s, 7*24*time.Hour)
		x.s.Config.Parallel = 1

		ran := x.f.atStep(step, func() {
			if _, err := newBlockS3(t, x.f).PruneBases(context.Background(), PruneOptions{OlderThan: 48 * time.Hour, Delete: true}); err != nil {
				t.Errorf("step %d: %v", step, err)
			}
		})
		x.snapshot(t, x.s, "late")
		x.f.before(nil)
		if !ran.Load() {
			if step < 5 {
				t.Fatalf("a snapshot took only %d requests", step)
			}
			return
		}
		x.restores(t, "late")
	}
}

// An image that went while the blocks of a snapshot were on their way.
func TestSnapshotOutlivesItsImage(t *testing.T) {
	x := newImageFixture(t)
	var gone atomic.Bool
	x.f.before(func(method, key string) {
		if method != "PUT" || !strings.HasPrefix(key, "snap/sandboxes/b/blocks/") || !gone.CompareAndSwap(false, true) {
			return
		}
		x.f.mu.Lock()
		for k := range x.f.objects {
			if strings.HasPrefix(k, "snap/bases/") {
				delete(x.f.objects, k)
			}
		}
		x.f.mu.Unlock()
		// The upload took longer than a mark is good for.
		ageMarks(x.s, 2*time.Hour)
	})
	st := x.snapshot(t, x.s, "b")
	x.f.before(nil)
	if !gone.Load() || st.BaseBlocks != 0 {
		t.Fatalf("gone=%v, stats %+v", gone.Load(), st)
	}
	x.restores(t, "b")
}

// A prune that died leaves a mark: nodes send whole disks meanwhile, and the
// next prune removes it once it is old.
func TestPruneBasesCleansUpAfterADeadOne(t *testing.T) {
	x := newImageFixture(t)
	if err := x.s.putSmall(context.Background(), retiredKey(x.id, "dead")); err != nil {
		t.Fatal(err)
	}
	ageMarks(x.s, 2*time.Hour)
	if st := x.snapshot(t, x.s, "b"); st.BaseBlocks != 0 {
		t.Fatalf("it used an image that is being deleted: %+v", st)
	}
	x.restores(t, "b")
	x.f.age("bases/"+x.id+"/retired/", 25*time.Hour)
	if got := x.prune(t, true); got != BaseInUse {
		t.Fatal(got)
	}
	if st := x.snapshot(t, x.s, "c"); st.BaseBlocks != 2 || st.BaseSent != 0 {
		t.Fatalf("the image is not used again: %+v", st)
	}
}
