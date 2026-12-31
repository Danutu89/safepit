package snapshot

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/rand"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// newPackS3 writes packs of 1 MiB with blocks of testBlock.
func newPackS3(t *testing.T, f *fakeS3) *S3 {
	t.Helper()
	cfg := testS3Config(f, t.TempDir())
	cfg.BlockSize, cfg.PackSize, cfg.Parallel, cfg.Workers = testBlock, minPackSize, 4, 8
	s := NewS3(cfg)
	s.retryWait = time.Millisecond
	return s
}

// packMem writes a file like a guest's memory: one page in every has data.
func packMem(t *testing.T, seed int64, size int64, every int) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "mem")
	fillMemory(t, p, rand.New(rand.NewSource(seed)), size, every)
	return p
}

func TestFrames(t *testing.T) {
	rng := rand.New(rand.NewSource(3))
	for _, n := range []int{1, 100, copyPage, copyPage + 1, 9*copyPage - 5, testBlock, testBlock - 1, 1 << 20} {
		for _, every := range []int{1, 2, 7, 1 << 30} {
			p := make([]byte, n)
			for off := 0; off < n; off += copyPage {
				if rng.Intn(every) == 0 {
					rng.Read(p[off:min(n, off+copyPage)])
				}
			}
			frame := appendFrame([]byte("before"), p)[6:]
			if int64(len(frame)) > maxFrame(int64(n)) {
				t.Fatalf("%d bytes: a frame of %d, over %d", n, len(frame), maxFrame(int64(n)))
			}
			got := bytes.Repeat([]byte{0xff}, n) // what the buffer had before
			r := bytes.NewReader(frame)
			if err := readFrame(r, got); err != nil || r.Len() != 0 || !bytes.Equal(got, p) {
				t.Fatalf("%d bytes, a page in %d: %v, %d bytes left", n, every, err, r.Len())
			}
			if len(frame) > 0 {
				if err := readFrame(bytes.NewReader(frame[:len(frame)-1]), got); err == nil {
					t.Fatalf("%d bytes: a cut frame was read", n)
				}
			}
		}
	}
	if err := readFrame(bytes.NewReader([]byte{0b10, 1, 2, 3}), make([]byte, 3)); !errors.Is(err, errCorrupt) {
		t.Fatalf("a page past the end: %v", err)
	}
}

// A snapshot in packs takes a few objects, comes back the same through every
// way of reading, and its manifest is one that older nodes refuse.
func TestPacksRoundTrip(t *testing.T) {
	f := newFakeS3(t)
	mem := packMem(t, 1, 16<<20, 4)
	m := newManifest()
	st := putFile(t, newPackS3(t, f), m, "sandboxes/sb/hibernate/", "mem", mem, BlockOptions{})
	packs := f.keys("sandboxes/sb/packs/")
	if m.Format != FormatPacks || st.SentBlocks+st.ZeroBlocks != 256 || len(packs) < 4 || len(packs) > 6 || len(f.keys("sandboxes/sb/blocks/")) != 0 {
		t.Fatalf("format %d, stats %+v, packs %v", m.Format, st, packs)
	}
	// A quarter of the pages, and little else.
	if st.Sent > 9<<19 {
		t.Fatalf("sent %d", st.Sent)
	}
	key := m.Part("mem")

	other := newPackS3(t, f)
	p, err := other.LocalPath(key)
	if err != nil {
		t.Fatal(err)
	}
	sameBytes(t, p, mem)
	if fi, _ := os.Stat(p); runtime.GOOS == "darwin" {
		// APFS gives out 16 KiB at a time, so a hole of one page between two with data
		// takes disk whoever writes the file. Nodes run on Linux.
		t.Logf("not checked on macOS: whether the zero pages take disk (%d of %d)", diskUsage(fi), fi.Size())
	} else if diskUsage(fi) > fi.Size()/2 {
		t.Errorf("the zero pages take disk: %d of %d", diskUsage(fi), fi.Size())
	}
	gets := 0
	f.mu.Lock()
	for k, n := range f.gets {
		if strings.Contains(k, "/packs/") {
			gets += n
		}
	}
	f.mu.Unlock()
	if gets != len(packs) {
		t.Errorf("%d requests for %d packs", gets, len(packs))
	}
	want, _ := os.ReadFile(mem)
	if got, err := readAllGet(t, newPackS3(t, f), key); err != nil || !bytes.Equal(got, want) {
		t.Fatalf("Get: %v", err)
	}
	out, err := os.Create(filepath.Join(t.TempDir(), "out"))
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	paged, err := other.OpenPaged(t.Context(), key)
	if err != nil {
		t.Fatal(err)
	}
	defer paged.Close()
	if err := paged.CopyTo(t.Context(), out); err != nil {
		t.Fatal(err)
	}
	sameBytes(t, out.Name(), mem)
	// An endpoint without ranges only costs bytes.
	f.mu.Lock()
	f.noRanges = true
	f.mu.Unlock()
	if p, err = newPackS3(t, f).LocalPath(key); err != nil {
		t.Fatal(err)
	}
	sameBytes(t, p, mem)
}

// A node reads what one from before packs wrote, sends only what is new after
// it, and one told to write no packs still writes format 2, which that node reads.
func TestPacksAndFormat2(t *testing.T) {
	f := newFakeS3(t)
	ctx := context.Background()
	dir := t.TempDir()
	disk := sparseFile(t, dir, "rootfs", 2<<20, map[int64]int64{0: 1, 3: 2, 9: 3})
	const prefix = "sandboxes/sb/hibernate/"
	old := newBlockS3(t, f)
	m := newManifest()
	putFile(t, old, m, prefix, "rootfs", disk, BlockOptions{})
	if err := PutManifest(ctx, old, prefix, m); err != nil {
		t.Fatal(err)
	}
	cur := newPackS3(t, f)
	got, err := GetManifest(ctx, cur, prefix)
	if err != nil || got.Format != FormatBlocks {
		t.Fatalf("manifest %+v, %v", got, err)
	}
	p, err := cur.LocalPath(got.Part("rootfs"))
	if err != nil {
		t.Fatal(err)
	}
	sameBytes(t, p, disk)
	paged, err := cur.OpenPaged(ctx, got.Part("rootfs"))
	if err != nil {
		t.Fatal(err)
	}
	defer paged.Close()
	if err := paged.Read(ctx, 3, func(p []byte) error {
		if !bytes.Equal(p, blockData(2, testBlock)) {
			t.Error("block 3 differs")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// The next snapshot, in the current format, with one block changed.
	writeBlock(t, disk, 3, 77)
	m = newManifest()
	st := putFile(t, cur, m, prefix, "rootfs", disk, BlockOptions{})
	if m.Format != FormatPacks || st.KeptBlocks != 2 || st.SentBlocks != 1 {
		t.Fatalf("format %d, stats %+v", m.Format, st)
	}
	if err := PutManifest(ctx, cur, prefix, m); err != nil {
		t.Fatal(err)
	}
	if n, k := len(f.keys("sandboxes/sb/blocks/")), len(f.keys("sandboxes/sb/packs/")); n != 2 || k != 1 {
		t.Fatalf("%d blocks and %d packs are left", n, k)
	}
	if p, err = newPackS3(t, f).LocalPath(m.Part("rootfs")); err != nil {
		t.Fatal(err)
	}
	sameBytes(t, p, disk)

	// Back to format 2: nothing in the new list needs a pack.
	m = newManifest()
	if st := putFile(t, old, m, prefix, "rootfs", disk, BlockOptions{}); m.Format != FormatBlocks || st.SentBlocks != 1 || st.Packed {
		t.Fatalf("format %d, stats %+v", m.Format, st)
	}
	if err := PutManifest(ctx, old, prefix, m); err != nil {
		t.Fatal(err)
	}
	if k := f.keys("sandboxes/sb/packs/"); len(k) != 0 {
		t.Fatalf("packs %v", k)
	}
	idx, _, err := old.readIndex(ctx, m.Part("rootfs"), nil)
	if err != nil || idx.Format != blockIndexFormat {
		t.Fatalf("list %+v, %v", idx, err)
	}
}

// Snapshots that follow each other send what changed, and a pack goes once
// most of it is out of use, without any snapshot losing a block.
func TestPacksKeptAndDropped(t *testing.T) {
	f := newFakeS3(t)
	ctx := context.Background()
	const prefix, blocks = "sandboxes/sb/hibernate/", 64
	all := map[int64]int64{}
	for i := range int64(blocks) {
		all[i] = i + 1
	}
	disk := sparseFile(t, t.TempDir(), "rootfs", blocks*testBlock, all)
	s := newPackS3(t, f)
	snap := func() BlockStats {
		t.Helper()
		m := newManifest()
		st := putFile(t, s, m, prefix, "rootfs", disk, BlockOptions{})
		if err := PutManifest(ctx, s, prefix, m); err != nil {
			t.Fatal(err)
		}
		p, err := newPackS3(t, f).LocalPath(m.Part("rootfs"))
		if err != nil {
			t.Fatal(err)
		}
		sameBytes(t, p, disk)
		return st
	}
	if st := snap(); st.SentBlocks != blocks {
		t.Fatalf("first: %+v", st)
	}
	writeBlock(t, disk, 5, 500)
	if st := snap(); st.SentBlocks != 1 || st.KeptBlocks != blocks-1 {
		t.Fatalf("second: %+v", st)
	}
	// A round over the disk, a little at a time.
	stored := func() (n int64) {
		f.mu.Lock()
		defer f.mu.Unlock()
		for k, o := range f.objects {
			if strings.Contains(k, "/packs/") {
				n += int64(len(o.data))
			}
		}
		return n
	}
	for i := range int64(blocks) {
		writeBlock(t, disk, (i*7)%blocks, 1000+i)
		if i%4 == 3 {
			snap()
		}
		if n := stored(); n > 5*blocks*testBlock/2 {
			t.Fatalf("after %d changes the packs have %d bytes for %d", i, n, blocks*testBlock)
		}
	}
}

func TestPacksIntegrity(t *testing.T) {
	mem := packMem(t, 4, 4<<20, 2)
	text := bytes.Repeat([]byte("compressible "), 1<<20/13)
	fh, _ := os.OpenFile(mem, os.O_WRONLY, 0)
	fh.WriteAt(text, 1<<20)
	fh.Close()
	key := "sandboxes/sb/hibernate/mem.blocks"
	for name, spoil := range map[string]func(b []byte) []byte{
		"changed": func(b []byte) []byte { b[len(b)/2] ^= 1; return b },
		"cut":     func(b []byte) []byte { return b[:len(b)-1] },
		"empty":   func(b []byte) []byte { return nil },
		"missing": nil,
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeS3(t)
			putFile(t, newPackS3(t, f), newManifest(), "sandboxes/sb/hibernate/", "mem", mem, BlockOptions{})
			f.mu.Lock()
			for k, o := range f.objects {
				if !strings.Contains(k, "/packs/") {
					continue
				}
				if spoil == nil {
					delete(f.objects, k)
				} else {
					o.data = spoil(bytes.Clone(o.data))
					f.objects[k] = o
				}
			}
			f.mu.Unlock()
			s := newPackS3(t, f)
			if p, err := s.LocalPath(key); err == nil {
				t.Fatalf("LocalPath returned %s", p)
			}
			if n := countFiles(t, s.Config.CacheDir); n > 0 {
				t.Fatalf("%d files left in the cache", n)
			}
			if _, err := readAllGet(t, s, key); err == nil {
				t.Fatal("Get read it all")
			}
		})
	}
}

// The free places go round: a file alone has them all, two have half each, and
// an urgent download does not wait for either.
func TestFetchPoolIsFair(t *testing.T) {
	p := newFetchPool(8)
	ctx := t.Context()
	a, b := p.user(), p.user()
	var held []func()
	for range 8 {
		leave, err := a.enter(ctx, false)
		if err != nil {
			t.Fatal(err)
		}
		held = append(held, leave)
	}
	soon, cancel := context.WithTimeout(ctx, 5*time.Millisecond)
	defer cancel()
	if _, err := b.enter(soon, false); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a ninth place: %v", err)
	}
	urgent, err := b.enter(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	urgent()

	got := make(chan *fetchUser, 64)
	var wg sync.WaitGroup
	release := make(chan struct{})
	for _, u := range []*fetchUser{a, a, a, a, a, a, a, a, b, b, b, b, b, b, b, b} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			leave, err := u.enter(ctx, false)
			if err != nil {
				t.Error(err)
				return
			}
			got <- u
			<-release
			leave()
		}()
	}
	waitFor(t, func() bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		return len(a.turns) == 8 && len(b.turns) == 8
	})
	// a held all eight: the first four that go must all be b's.
	for i, leave := range held {
		leave()
		leave() // again is nothing
		u := <-got
		if i < 4 && u != b {
			t.Fatalf("place %d went to the file that had the most", i)
		}
	}
	p.mu.Lock()
	if a.active != 4 || b.active != 4 || p.active != 8 {
		t.Errorf("%d and %d of %d", a.active, b.active, p.active)
	}
	p.mu.Unlock()
	close(release)
	wg.Wait()
	if p.active != 0 || len(p.waiting) != 0 || len(p.urgent) != 0 {
		t.Errorf("left: %d active, %d waiting, %d urgent", p.active, len(p.waiting), len(p.urgent))
	}
}

// Whoever stops waiting loses no place for the others.
func TestFetchPoolCancelled(t *testing.T) {
	p := newFetchPool(2)
	var wg sync.WaitGroup
	for i := range 200 {
		u := p.user()
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(t.Context(), time.Duration(i%7)*50*time.Microsecond)
			defer cancel()
			if leave, err := u.enter(ctx, i%5 == 0); err == nil {
				time.Sleep(20 * time.Microsecond)
				leave()
			}
		}()
	}
	wg.Wait()
	if p.active != 0 || len(p.waiting) != 0 || len(p.urgent) != 0 {
		t.Errorf("left: %d active, %d waiting, %d urgent", p.active, len(p.waiting), len(p.urgent))
	}
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); !ok(); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("it did not happen")
		}
	}
}

func TestPagedReads(t *testing.T) {
	f := newFakeS3(t)
	ctx := t.Context()
	mem := packMem(t, 6, 8<<20, 3)
	want, _ := os.ReadFile(mem)
	clear(want[5*testBlock : 6*testBlock])
	os.WriteFile(mem, want, 0o600)
	s := newPackS3(t, f)
	putFile(t, s, newManifest(), "sandboxes/sb/hibernate/", "mem", mem, BlockOptions{})
	const key = "sandboxes/sb/hibernate/mem.blocks"
	p, err := s.OpenPaged(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	if n := len(p.Blocks()); p.Size() != 8<<20 || p.BlockSize() != testBlock || n != 127 || slices.Contains(p.Blocks(), 5) {
		t.Fatalf("size %d, blocks of %d, %d of them", p.Size(), p.BlockSize(), n)
	}
	if err := p.Read(ctx, 5, func([]byte) error { return nil }); err == nil {
		t.Fatal("read a block that is not there")
	}
	stop := errors.New("stop")
	if err := p.Read(ctx, 1, func([]byte) error { return stop }); err != stop {
		t.Fatalf("the error of put became %v", err)
	}
	// One download at a time shows the order.
	s.pool.size = 1
	var mu sync.Mutex
	got, order := make([]byte, len(want)), []int64{}
	first := []int64{100, 7, 5000, 7, 5}
	if err := p.ReadAll(ctx, first, func(i int64) bool { return i == 0 }, func(i int64, b []byte) error {
		mu.Lock()
		defer mu.Unlock()
		order = append(order, i)
		copy(got[i*testBlock:], b)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// Block 0 may lie between two others of its pack.
	if len(order) < 126 || !slices.Contains(order[:2], 100) || !slices.Contains(order[:2], 7) {
		t.Fatalf("%d blocks, starting with %v", len(order), order[:min(5, len(order))])
	}
	copy(got[:testBlock], want[:testBlock]) // have
	if !bytes.Equal(got, want) {
		t.Fatal("the memory differs")
	}
	s.Config.NoLazyMemory = true
	if s.LazyMemory() {
		t.Fatal("lazy memory is on")
	}
	if _, err := s.OpenPaged(ctx, "sandboxes/sb/hibernate/vmstate"); !errors.Is(err, ErrNotPaged) {
		t.Fatalf("a whole blob: %v", err)
	}
}

// The connections of a restore are there for the next one.
func TestDownloadsKeepTheirConnections(t *testing.T) {
	f := newFakeS3(t)
	mem := packMem(t, 8, 16<<20, 1)
	w := newPackS3(t, f)
	putFile(t, w, newManifest(), "sandboxes/sb/hibernate/", "mem", mem, BlockOptions{})
	s := newPackS3(t, f)
	f.mu.Lock()
	f.getDelay = 2 * time.Millisecond
	f.mu.Unlock()
	var dials atomic.Int64
	tr := s.client.Transport.(*http.Transport)
	dial := tr.DialContext
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		dials.Add(1)
		return dial(ctx, network, addr)
	}
	for range 4 {
		if _, err := s.LocalPath("sandboxes/sb/hibernate/mem.blocks"); err != nil {
			t.Fatal(err)
		}
		s.dropCached("sandboxes/sb/hibernate/mem.blocks")
	}
	if n := dials.Load(); n > int64(s.pool.size)+2 {
		t.Errorf("%d connections for %d downloads at once", n, s.pool.size)
	}
}

// A connection that breaks in the middle of a pack costs the rest of the pack.
func TestPacksBrokenConnection(t *testing.T) {
	far := &farS3{rate: 1e12, objects: map[string][]byte{}}
	s := far.node(t, t.TempDir())
	s.Config.BlockSize, s.retryWait = testBlock, time.Millisecond
	mem := packMem(t, 9, 8<<20, 2)
	m := newManifest()
	putFile(t, s, m, "sandboxes/sb/hibernate/", "mem", mem, BlockOptions{})
	far.breakAfter = 1 << 20
	p, err := s.LocalPath(m.Part("mem"))
	if err != nil {
		t.Fatal(err)
	}
	sameBytes(t, p, mem)
	if n := far.broken.Load(); n < 1 {
		t.Fatalf("%d connections broke", n)
	}
}

func TestHotBlocks(t *testing.T) {
	d, err := NewDisk(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	const key = "sandboxes/sb/hibernate/mem.blocks"
	if got, _ := HotBlocks(ctx, d, key); got != nil {
		t.Fatalf("got %v", got)
	}
	put := func(needed, earlier []int64, limit int) {
		t.Helper()
		if err := PutHotBlocks(ctx, d, key, 1<<20, needed, earlier, limit); err != nil {
			t.Fatal(err)
		}
	}
	put([]int64{9, 2, 9}, []int64{2, 4, 6}, 3)
	if got, size := HotBlocks(ctx, d, key); fmt.Sprint(got) != "[9 2 4]" || size != 1<<20 {
		t.Fatalf("got %v", got)
	}
	put(nil, []int64{9, 2, 4}, 10)
	if got, size := HotBlocks(ctx, d, key); fmt.Sprint(got) != "[9 2 4]" || size != 1<<20 {
		t.Fatalf("got %v", got)
	}
	for _, bad := range []string{"x", `{"format":2,"block_size":1048576,"blocks":[1]}`, strings.Repeat(" ", maxHotLen) + `{}`} {
		if _, err := d.Put(ctx, "sandboxes/sb/"+hotName, strings.NewReader(bad)); err != nil {
			t.Fatal(err)
		}
		if got, _ := HotBlocks(ctx, d, key); got != nil {
			t.Fatalf("got %v", got)
		}
	}
}

// FuzzReadFrame: no frame makes the reader panic or read past its bytes, and
// what it accepts is written again as the same block.
func FuzzReadFrame(f *testing.F) {
	f.Add(appendFrame(nil, blockData(1, 3*copyPage+5)), 3*copyPage+5)
	f.Add([]byte{1}, 10)
	f.Fuzz(func(t *testing.T, b []byte, n int) {
		if n <= 0 || n > 1<<18 {
			return
		}
		p := make([]byte, n)
		if readFrame(bytes.NewReader(b), p) != nil {
			return
		}
		again := make([]byte, n)
		if err := readFrame(bytes.NewReader(appendFrame(nil, p)), again); err != nil || !bytes.Equal(p, again) {
			t.Fatalf("%v", err)
		}
	})
}
