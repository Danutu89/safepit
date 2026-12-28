package snapshot

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// farS3 is a bucket at a distance, as a RoundTripper: every request waits
// ttfb for its first byte, and its body comes and goes at rate bytes per
// second, whatever the others do. Connections cost nothing here.
type farS3 struct {
	ttfb time.Duration
	rate float64

	mu      sync.Mutex
	objects map[string][]byte

	requests, received, sent atomic.Int64

	// breakAfter, when it is set, cuts one body in two after so many bytes.
	breakAfter int
	broken     atomic.Int64
}

func (f *farS3) wait(from time.Time, n int) {
	time.Sleep(time.Until(from.Add(f.ttfb + time.Duration(float64(n)/f.rate*float64(time.Second)))))
}

func (f *farS3) RoundTrip(r *http.Request) (*http.Response, error) {
	start := time.Now()
	f.requests.Add(1)
	resp := func(code int, b []byte) (*http.Response, error) {
		h := http.Header{"Etag": {fmt.Sprintf(`"%d"`, len(b))}}
		return &http.Response{StatusCode: code, Header: h, ContentLength: int64(len(b)),
			Body: &farBody{f: f, b: b, start: start}, Request: r}, nil
	}
	key := strings.TrimPrefix(r.URL.Path, "/bucket/")
	switch {
	case r.Method == http.MethodPut:
		b, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		f.wait(start, len(b))
		f.sent.Add(int64(len(b)))
		f.mu.Lock()
		f.objects[key] = b
		f.mu.Unlock()
		return resp(200, nil)
	case r.Method == http.MethodGet && r.URL.Query().Get("list-type") == "2":
		f.wait(start, 0)
		type object struct {
			Key  string `xml:"Key"`
			Size int    `xml:"Size"`
		}
		var out struct {
			XMLName  xml.Name `xml:"ListBucketResult"`
			Contents []object `xml:"Contents"`
		}
		f.mu.Lock()
		for k, b := range f.objects {
			if strings.HasPrefix(k, r.URL.Query().Get("prefix")) {
				out.Contents = append(out.Contents, object{k, len(b)})
			}
		}
		f.mu.Unlock()
		sort.Slice(out.Contents, func(i, j int) bool { return out.Contents[i].Key < out.Contents[j].Key })
		b, err := xml.Marshal(out)
		if err != nil {
			return nil, err
		}
		return resp(200, b)
	case r.Method == http.MethodDelete:
		f.mu.Lock()
		delete(f.objects, key)
		f.mu.Unlock()
		return resp(204, nil)
	}
	f.wait(start, 0)
	f.mu.Lock()
	b, ok := f.objects[key]
	f.mu.Unlock()
	if !ok {
		return resp(404, nil)
	}
	if r.Method == http.MethodHead {
		res, err := resp(200, nil)
		res.ContentLength = int64(len(b))
		res.Header.Set("Etag", fmt.Sprintf(`"%d"`, len(b)))
		return res, err
	}
	if from, to, ok := strings.Cut(strings.TrimPrefix(r.Header.Get("Range"), "bytes="), "-"); ok {
		a, _ := strconv.Atoi(from)
		z, _ := strconv.Atoi(to)
		return resp(206, b[a:min(z+1, len(b))])
	}
	return resp(200, b)
}

type farBody struct {
	f     *farS3
	b     []byte
	n     int
	start time.Time
}

func (b *farBody) Read(p []byte) (int, error) {
	if b.n == len(b.b) {
		return 0, io.EOF
	}
	if cut := b.f.breakAfter; cut > 0 && b.n >= cut && b.f.requests.Load()%2 == 0 {
		b.f.broken.Add(1)
		return 0, io.ErrUnexpectedEOF
	}
	n := copy(p, b.b[b.n:min(len(b.b), b.n+256<<10)])
	b.n += n
	b.f.wait(b.start, b.n)
	b.f.received.Add(int64(n))
	return n, nil
}

func (b *farBody) Close() error { return nil }

func newFarS3() *farS3 {
	return &farS3{ttfb: time.Duration(envInt("SBX_MEASURE_TTFB_MS", 30)) * time.Millisecond,
		rate: float64(envInt("SBX_MEASURE_MBPS", 90)) * 1e6, objects: map[string][]byte{}}
}

func (f *farS3) node(t *testing.T, dir string) *S3 {
	s := NewS3(S3Config{Endpoint: "http://far.invalid", Bucket: "bucket", AccessKey: "a", SecretKey: "s", CacheDir: dir})
	s.client.Transport = f
	return s
}

// TestMeasureRestore prints how long another node takes to have the memory of
// one VM, and of two at the same time, from a bucket 30 ms away that gives
// each request 90 MB/s (SBX_MEASURE_TTFB_MS, SBX_MEASURE_MBPS). A quarter of
// the pages is in use, scattered, with random bytes. SBX_MEASURE_S3=1 runs it.
func TestMeasureRestore(t *testing.T) {
	if os.Getenv("SBX_MEASURE_S3") != "1" {
		t.Skip("set SBX_MEASURE_S3=1")
	}
	dir, err := os.MkdirTemp(os.Getenv("SBX_MEASURE_DIR"), "restore-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	far := newFarS3()
	memMiB := envInt("SBX_MEASURE_MEM_MIB", 512)
	src := far.node(t, "")
	var mems, keys []string
	for i := range 2 {
		mem := filepath.Join(dir, fmt.Sprintf("mem%d", i))
		fillMemory(t, mem, rand.New(rand.NewSource(int64(i))), int64(memMiB)<<20, 4)
		m := newManifest()
		from, reqs, sent := time.Now(), far.requests.Load(), far.sent.Load()
		putFile(t, src, m, fmt.Sprintf("sandboxes/sb%d/hibernate/", i), "mem", mem, BlockOptions{})
		t.Logf("snapshot of %d MiB: %7.0f ms, %5d requests, %6.1f MiB sent", memMiB,
			ms(time.Since(from)), far.requests.Load()-reqs, float64(far.sent.Load()-sent)/(1<<20))
		mems, keys = append(mems, mem), append(keys, m.Part("mem"))
	}
	for round := range envInt("SBX_MEASURE_ROUNDS", 3) {
		for _, vms := range []int{1, 2} {
			node := far.node(t, filepath.Join(dir, fmt.Sprintf("cache-%d-%d", round, vms)))
			reqs, got := far.requests.Load(), far.received.Load()
			took := make([]time.Duration, vms)
			from := time.Now()
			var wg sync.WaitGroup
			for i := range vms {
				wg.Add(1)
				go func() {
					defer wg.Done()
					if _, err := node.LocalPath(keys[i]); err != nil {
						t.Error(err)
					}
					took[i] = time.Since(from)
				}()
			}
			wg.Wait()
			line := new(bytes.Buffer)
			for _, d := range took {
				fmt.Fprintf(line, " %7.0f ms", ms(d))
			}
			t.Logf("eager restore, %d VM at once:%s, %5d requests, %6.1f MiB received", vms, line,
				far.requests.Load()-reqs, float64(far.received.Load()-got)/(1<<20))
			for i := range vms {
				if round == 0 && !sameContent(t, mems[i], node.cachePath(keys[i])) {
					t.Fatal("the restored memory differs")
				}
			}
			os.RemoveAll(node.Config.CacheDir)
		}
	}
}

func ms(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }
