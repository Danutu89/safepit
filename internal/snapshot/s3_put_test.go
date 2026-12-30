package snapshot

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"runtime"
	"testing"
	"testing/iotest"
)

// transportFunc answers requests without a network.
type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// onlyReader hides everything but Read, as a pipe does.
type onlyReader struct{ io.Reader }

// A blob costs the memory it takes, not that of the largest part: nodes store
// many small ones (manifests, lists), and several at once. These are ceilings:
// lower them when Put allocates less, and raise one only with the reason why.
func TestPutMemoryBudget(t *testing.T) {
	s := NewS3(S3Config{Endpoint: "http://bucket.test", Bucket: "b", CacheDir: t.TempDir()}) // parts of 64 MiB, as on a node
	copyBuf := make([]byte, 32<<10)
	s.client.Transport = transportFunc(func(r *http.Request) (*http.Response, error) {
		if r.Body != nil {
			for err := error(nil); err == nil; {
				_, err = r.Body.Read(copyBuf)
			}
		}
		xml := ""
		if r.Method == http.MethodPost && r.URL.Query().Has("uploads") {
			xml = "<InitiateMultipartUploadResult><UploadId>u</UploadId></InitiateMultipartUploadResult>"
		} else if r.Method == http.MethodPost {
			xml = "<CompleteMultipartUploadResult></CompleteMultipartUploadResult>"
		}
		resp := answer(r, http.StatusOK, xml)
		resp.Header.Set("ETag", `"e"`)
		return resp, nil
	})
	const part = 64 << 20
	for _, c := range []struct {
		size  int
		known int // KiB allocated when the reader tells its size
		pipe  int // and when it doesn't
	}{
		{600, 32, 96},
		{400 << 10, 432, 544},
		{10 << 20, 10<<10 + 32, 16<<10 + 32},
		{part, part>>10 + 32, part>>10 + 32},
		{part + 1, part>>10 + 128, part>>10 + 128},
	} {
		body := make([]byte, c.size)
		for name, limit := range map[string]int{"known": c.known, "pipe": c.pipe} {
			var r io.Reader = bytes.NewReader(body)
			if name == "pipe" {
				r = onlyReader{r}
			}
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			n, err := s.Put(t.Context(), "sandboxes/x/manifest.json", r)
			runtime.ReadMemStats(&after)
			if err != nil || n != int64(c.size) {
				t.Fatalf("%d bytes, %s: stored %d: %v", c.size, name, n, err)
			}
			got := int(after.TotalAlloc-before.TotalAlloc) >> 10
			t.Logf("%d bytes, %s: %d KiB allocated", c.size, name, got)
			if got > limit {
				t.Errorf("%d bytes, %s: %d KiB allocated, at most %d expected", c.size, name, got, limit)
			}
		}
	}
}

// wrongLen is a reader whose Len is not what it has.
type wrongLen struct {
	io.Reader
	n int
}

func (w wrongLen) Len() int { return w.n }

// What is stored is what the reader gives, in full parts, however it gives it.
func TestPutBodies(t *testing.T) {
	const part = 3*firstChunk + 5
	random := make([]byte, 2*part+1)
	rand.New(rand.NewSource(1)).Read(random)
	readers := map[string]func(io.Reader) io.Reader{
		"whole":          func(r io.Reader) io.Reader { return r },
		"pipe":           func(r io.Reader) io.Reader { return onlyReader{r} },
		"a byte a time":  iotest.OneByteReader,
		"half":           iotest.HalfReader,
		"end with data":  iotest.DataErrReader,
		"length 0":       func(r io.Reader) io.Reader { return wrongLen{r, 0} },
		"length below 0": func(r io.Reader) io.Reader { return wrongLen{r, -1} },
		"length small":   func(r io.Reader) io.Reader { return wrongLen{r, 7} },
		"length large":   func(r io.Reader) io.Reader { return wrongLen{r, 1 << 40} },
	}
	for name, wrap := range readers {
		for _, size := range []int{0, 1, firstChunk - 1, firstChunk, firstChunk + 1, part - 1, part, part + 1, 2 * part, 2*part + 1} {
			t.Run(fmt.Sprintf("%s/%d", name, size), func(t *testing.T) {
				f := newFakeS3(t)
				cfg := testS3Config(f, t.TempDir())
				cfg.PartSize = part
				key := cfg.Prefix + "/k"
				s := NewS3(cfg)
				s.retryWait = 0
				f.busy = 1 // the body is sent again
				n, err := s.Put(t.Context(), "k", wrap(bytes.NewReader(random[:size])))
				if err != nil || n != int64(size) {
					t.Fatalf("stored %d: %v", n, err)
				}
				if got := f.objects[key].data; !bytes.Equal(got, random[:size]) {
					t.Fatalf("the object differs: %d bytes", len(got))
				}
				want := 0
				if size > part {
					want = (size + part - 1) / part
				}
				if f.partCount[key] != want {
					t.Errorf("in %d parts, want %d", f.partCount[key], want)
				}
			})
		}
	}
}

// A source that was cut is not a whole one, whatever it says of it.
func TestPutFromACutReader(t *testing.T) {
	f := newFakeS3(t)
	cfg := testS3Config(f, t.TempDir())
	cfg.PartSize = 3 * firstChunk
	s := NewS3(cfg)
	for _, n := range []int{0, 1, firstChunk, firstChunk + 1, 3 * firstChunk, 3*firstChunk + 1, 7 * firstChunk} {
		_, err := s.Put(t.Context(), "k", io.MultiReader(bytes.NewReader(make([]byte, n)), iotest.ErrReader(io.ErrUnexpectedEOF)))
		if !errors.Is(err, io.ErrUnexpectedEOF) || len(f.keys("")) != 0 || f.openUploads() != 0 {
			t.Errorf("%d bytes, then cut: %v, stored %v, %d uploads open", n, err, f.keys(""), f.openUploads())
		}
	}
}
