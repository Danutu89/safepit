package snapshot

import (
	"bytes"
	"compress/flate"
	"context"
	"io"
	"io/fs"
	"math/rand"
	"net/http"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

// TestMeasureBlocks prints what a Firecracker-like snapshot costs on S3 with
// whole blobs (the earlier format) and with blocks. It runs only with
// SBX_MEASURE_S3=1, against the in-process fake or, with
// SBX_TEST_S3_ENDPOINT, SBX_TEST_S3_BUCKET and AWS_ACCESS_KEY_ID /
// AWS_SECRET_ACCESS_KEY, a real endpoint (MinIO). Sizes: SBX_MEASURE_DISK_MIB
// (default 4096), SBX_MEASURE_MEM_MIB (1024), SBX_MEASURE_BLOCK_KIB (the
// store's default), SBX_MEASURE_DIR for the files (default a test temp dir).
//
// The disk is a sparse file holding files of the Go installation at 4 KiB
// boundaries (the template's image), a sandbox's new files, and a few
// changed pages; the memory is a quarter in use. It is not an ext4 image or
// a guest's memory: the bytes depend on how much is data and how it changes,
// which these choose.
func TestMeasureBlocks(t *testing.T) {
	if os.Getenv("SBX_MEASURE_S3") != "1" {
		t.Skip("set SBX_MEASURE_S3=1")
	}
	diskMiB, memMiB := envInt("SBX_MEASURE_DISK_MIB", 4096), envInt("SBX_MEASURE_MEM_MIB", 1024)
	dir := os.Getenv("SBX_MEASURE_DIR")
	if dir == "" {
		dir = t.TempDir()
	} else {
		var err error
		if dir, err = os.MkdirTemp(dir, "measure-"); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.RemoveAll(dir) })
	}
	ctx := context.Background()
	newStore, counter, received := measureStore(t, filepath.Join(dir, "cache"), false)
	real := os.Getenv("SBX_TEST_S3_ENDPOINT") != ""

	// The template's image: Go's files, packed.
	image := filepath.Join(dir, "template.ext4")
	used := packFiles(t, image, int64(diskMiB)<<20/2, 512<<20)
	rng := rand.New(rand.NewSource(1))
	disk := filepath.Join(dir, "rootfs.ext4")
	cloneFile(t, image, disk)
	if err := os.Truncate(disk, int64(diskMiB)<<20); err != nil {
		t.Fatal(err)
	}
	scribble(t, disk, rng, used, 64<<20, 200) // npm install, logs
	mem := filepath.Join(dir, "snap.mem")
	fillMemory(t, mem, rng, int64(memMiB)<<20, 4)

	var since int64 // requests at the start of the step
	report := func(name string, sent int64, took time.Duration) {
		t.Logf("%-52s %10.1f MiB %7d requests %8.2fs", name, float64(sent)/(1<<20), measureRequests.Load()-since, took.Seconds())
	}
	t.Logf("disk %d MiB (image data %.0f MiB), memory %d MiB", diskMiB, float64(used)/(1<<20), memMiB)

	// Earlier format: whole blobs. The fake keeps them only on a real
	// endpoint: it holds objects in memory.
	{
		newOld, oldCounter := newStore, counter
		if !real {
			newOld, oldCounter, _ = measureStore(t, filepath.Join(dir, "cache-old"), true)
		}
		s := newOld()
		counter := oldCounter
		before, start := counter.Load(), time.Now()
		since = measureRequests.Load()
		for _, p := range []string{mem, disk} {
			fh, _ := os.Open(p)
			if _, err := s.Put(ctx, "sandboxes/old/hibernate/"+filepath.Base(p), fh); err != nil {
				t.Fatal(err)
			}
			fh.Close()
		}
		report("whole blobs: snapshot (every time)", counter.Load()-before, time.Since(start))
		if !real {
			since = measureRequests.Load()
			report("whole blobs: restore (the same bytes; not timed)", sizeOf(t, mem)+sizeOf(t, disk), 0)
			goto blocks
		}
		r := newOld()
		got := received.Load()
		start = time.Now()
		since = measureRequests.Load()
		for _, p := range []string{mem, disk} {
			if _, err := r.LocalPath("sandboxes/old/hibernate/" + filepath.Base(p)); err != nil {
				t.Fatal(err)
			}
		}
		report("whole blobs: restore on another node (received)", received.Load()-got, time.Since(start))
		deletePrefix(t, s, "sandboxes/old/")
	}
blocks:
	s := newStore()
	snap := func(name, id string) {
		m := newManifest()
		before, start := counter.Load(), time.Now()
		since = measureRequests.Load()
		var st [2]BlockStats
		st[0] = putFile(t, s, m, "sandboxes/"+id+"/hibernate/", "mem", mem, BlockOptions{})
		st[1] = putFile(t, s, m, "sandboxes/"+id+"/hibernate/", "rootfs", disk, BlockOptions{Base: image})
		if err := PutManifest(ctx, s, "sandboxes/"+id+"/hibernate/", m); err != nil {
			t.Fatal(err)
		}
		report(name, counter.Load()-before, time.Since(start))
		t.Logf("    mem %+v", st[0])
		t.Logf("    rootfs %+v", st[1])
	}
	snap("blocks: first snapshot, empty bucket (+image)", "a")
	snap("blocks: first snapshot, image already stored", "b")
	scribble(t, disk, rng, used, 1<<20, 20) // a small change
	touchMemory(t, mem, rng, 5)
	snap("blocks: second snapshot after a small change", "a")

	restore := func(name string, hint bool) {
		r := newStore()
		if hint {
			r.HintBase(image)
		}
		before, start := received.Load(), time.Now()
		since = measureRequests.Load()
		for _, part := range []string{"mem", "rootfs"} {
			p, err := r.LocalPath("sandboxes/a/hibernate/" + part + BlocksSuffix)
			if err != nil {
				t.Fatal(err)
			}
			want := mem
			if part == "rootfs" {
				want = disk
			}
			if !sameContent(t, p, want) {
				t.Fatalf("restored %s differs", part)
			}
		}
		report(name+" (received)", received.Load()-before, time.Since(start))
	}
	restore("blocks: restore, node without the image", false)
	restore("blocks: restore, node with the image", true)

	// Would flate pay? Level 1 over the blocks the first snapshot sent.
	var in, out int64
	start := time.Now()
	for _, p := range []string{mem, disk} {
		fh, _ := os.Open(p)
		buf := make([]byte, DefaultBlockSize)
		for off := int64(0); ; off += DefaultBlockSize {
			n, _ := fh.ReadAt(buf, off)
			if n == 0 {
				break
			}
			if allZero(buf[:n]) {
				continue
			}
			var c bytes.Buffer
			w, _ := flate.NewWriter(&c, flate.BestSpeed)
			w.Write(buf[:n])
			w.Close()
			in, out = in+int64(n), out+int64(c.Len())
		}
		fh.Close()
	}
	took := time.Since(start)
	t.Logf("flate level 1 on the non-zero blocks: %.1f → %.1f MiB (%.0f%%), %.0f MiB/s on one core",
		float64(in)/(1<<20), float64(out)/(1<<20), 100*float64(out)/float64(max(in, 1)), float64(in)/(1<<20)/took.Seconds())
}

// measureStore returns stores on the fake or a real endpoint, and a counter
// of the request body bytes they send.
func measureStore(t *testing.T, cacheRoot string, discard bool) (func() *S3, *atomic.Int64, *atomic.Int64) {
	var sent, received atomic.Int64
	cfg := S3Config{Prefix: "measure-" + strconv.FormatInt(time.Now().UnixNano(), 36)}
	if ep := os.Getenv("SBX_TEST_S3_ENDPOINT"); ep != "" {
		cfg.Endpoint, cfg.Bucket, cfg.Region = ep, os.Getenv("SBX_TEST_S3_BUCKET"), "us-east-1"
		cfg.AccessKey, cfg.SecretKey = os.Getenv("AWS_ACCESS_KEY_ID"), os.Getenv("AWS_SECRET_ACCESS_KEY")
		cfg.PathStyle = true
	} else {
		f := newFakeS3(t)
		f.discard = discard
		cfg = testS3Config(f, "")
		cfg.PartSize = 0 // the default, as on a node
	}
	n := 0
	var stores []*S3
	t.Cleanup(func() {
		if len(stores) > 0 {
			deletePrefix(t, stores[0], "sandboxes/")
			deletePrefix(t, stores[0], "bases/")
		}
	})
	return func() *S3 {
		n++
		c := cfg
		c.CacheDir = filepath.Join(cacheRoot, strconv.Itoa(n))
		c.BlockSize = int64(envInt("SBX_MEASURE_BLOCK_KIB", 0)) << 10
		s := NewS3(c)
		base := s.client.Transport
		s.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			measureRequests.Add(1)
			if r.ContentLength > 0 {
				sent.Add(r.ContentLength)
			}
			resp, err := base.RoundTrip(r)
			if err == nil && r.Method == http.MethodGet {
				resp.Body = &countingBody{ReadCloser: resp.Body, n: &received}
			}
			return resp, err
		})
		stores = append(stores, s)
		return s
	}, &sent, &received
}

type countingBody struct {
	io.ReadCloser
	n *atomic.Int64
}

func (c *countingBody) Read(p []byte) (int, error) {
	n, err := c.ReadCloser.Read(p)
	c.n.Add(int64(n))
	return n, err
}

// measureRequests counts the requests of every measuring store.
var measureRequests atomic.Int64

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// packFiles writes files of GOROOT into a sparse file of size at 4 KiB
// boundaries, up to limit bytes, and returns where they end.
func packFiles(t *testing.T, path string, size, limit int64) int64 {
	t.Helper()
	out, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	if err := out.Truncate(size); err != nil {
		t.Fatal(err)
	}
	off := int64(1 << 20) // the superblock and tables
	filepath.WalkDir(goruntime.GOROOT(), func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() || off >= limit {
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil || len(b) == 0 {
			return nil
		}
		b = b[:min(int64(len(b)), limit-off)]
		if _, err := out.WriteAt(b, off); err != nil {
			t.Fatal(err)
		}
		off += (int64(len(b)) + 4095) &^ 4095
		return nil
	})
	return off
}

// scribble writes n bytes of new files past used and changes pages pages of
// what is below it.
func scribble(t *testing.T, path string, rng *rand.Rand, used, n int64, pages int) {
	t.Helper()
	fh, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer fh.Close()
	fi, _ := fh.Stat()
	at := used + rng.Int63n((fi.Size()-used-n)/4096)*4096
	b := make([]byte, n)
	rng.Read(b)
	if _, err := fh.WriteAt(b, at); err != nil {
		t.Fatal(err)
	}
	page := make([]byte, 4096)
	for range pages {
		rng.Read(page)
		if _, err := fh.WriteAt(page, rng.Int63n(used/4096)*4096); err != nil {
			t.Fatal(err)
		}
	}
}

// fillMemory writes a memory file of size with one page in every of them
// in use.
func fillMemory(t *testing.T, path string, rng *rand.Rand, size int64, every int) {
	t.Helper()
	fh, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer fh.Close()
	buf := make([]byte, 1<<20)
	for off := int64(0); off < size; off += int64(len(buf)) {
		clear(buf)
		for p := 0; p < len(buf); p += 4096 {
			if rng.Intn(every) == 0 {
				rng.Read(buf[p : p+4096])
			}
		}
		if _, err := fh.WriteAt(buf, off); err != nil {
			t.Fatal(err)
		}
	}
}

// touchMemory rewrites percent of the memory's pages.
func touchMemory(t *testing.T, path string, rng *rand.Rand, percent int) {
	t.Helper()
	fh, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer fh.Close()
	fi, _ := fh.Stat()
	page := make([]byte, 4096)
	for range int(fi.Size() / 4096 * int64(percent) / 100) {
		rng.Read(page)
		if _, err := fh.WriteAt(page, rng.Int63n(fi.Size()/4096)*4096); err != nil {
			t.Fatal(err)
		}
	}
}

func sameContent(t *testing.T, a, b string) bool {
	t.Helper()
	fa, err := os.Open(a)
	if err != nil {
		t.Fatal(err)
	}
	defer fa.Close()
	fb, err := os.Open(b)
	if err != nil {
		t.Fatal(err)
	}
	defer fb.Close()
	ba, bb := make([]byte, 1<<20), make([]byte, 1<<20)
	for {
		na, ea := io.ReadFull(fa, ba)
		nb, eb := io.ReadFull(fb, bb)
		if na != nb || !bytes.Equal(ba[:na], bb[:nb]) {
			return false
		}
		if ea != nil || eb != nil {
			return (ea == nil) == (eb == nil)
		}
	}
}

func sizeOf(t *testing.T, p string) int64 {
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	return fi.Size()
}

func envInt(name string, def int) int {
	if v, err := strconv.Atoi(os.Getenv(name)); err == nil && v > 0 {
		return v
	}
	return def
}
