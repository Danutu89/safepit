package snapshot

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// deleteFixture is a bucket with a snapshot of n parts, and what it was asked.
type deleteFixture struct {
	*fakeS3
	s    *S3
	keys []string

	askedMu sync.Mutex
	asked   []string // "METHOD key", the key empty for the bucket
}

func newDeleteFixture(t *testing.T, n int) *deleteFixture {
	x := &deleteFixture{fakeS3: newFakeS3(t)}
	x.s = newBlockS3(t, x.fakeS3)
	x.s.retryWait = time.Microsecond
	x.keys = append(x.keys, "sandboxes/a/hibernate/manifest.json")
	for i := range n {
		x.keys = append(x.keys, fmt.Sprintf("sandboxes/a/packs/%04d", i))
	}
	slices.Sort(x.keys)
	for _, k := range append(x.keys, "sandboxes/b/hibernate/manifest.json") {
		full, err := x.s.fullKey(k)
		if err != nil {
			t.Fatal(err)
		}
		x.objects[full] = fakeObject{data: []byte("x")}
	}
	x.hook = func(method, key string) {
		x.askedMu.Lock()
		defer x.askedMu.Unlock()
		x.asked = append(x.asked, method+" "+key)
	}
	return x
}

func (x *deleteFixture) onlyOthersLeft(t *testing.T) {
	t.Helper()
	if got := x.fakeS3.keys(""); !slices.Equal(got, []string{"sandboxes/b/hibernate/manifest.json"}) {
		t.Errorf("left in the bucket: %d objects, %.200v", len(got), got)
	}
}

// Many objects are one request for each 1,000, after the manifests.
func TestDeleteAllAsksOnceForManyKeys(t *testing.T) {
	for n, want := range map[int]int{0: 1, 1: 2, 2: 2, 100: 2, 1000: 2, 2500: 4} {
		x := newDeleteFixture(t, n)
		if failed := x.s.DeleteAll(t.Context(), x.keys); len(failed) != 0 {
			t.Fatalf("%d parts: %v", n, failed)
		}
		x.onlyOthersLeft(t)
		if len(x.asked) != want {
			t.Errorf("%d parts: %d requests, want %d", n, len(x.asked), want)
		}
		if manifest, _ := x.s.fullKey(x.keys[0]); x.asked[0] != "DELETE "+manifest {
			t.Errorf("the first request is %q, want the manifest's", x.asked[0])
		}
	}
	x := newDeleteFixture(t, 1)
	if failed := x.s.DeleteAll(t.Context(), nil); len(failed) != 0 || len(x.asked) != 0 {
		t.Errorf("no keys: %v, asked %v", failed, x.asked)
	}
}

// A sweep deletes the blocks that no list names with one request too.
func TestSweepAsksOnceForManyBlocks(t *testing.T) {
	x := newDeleteFixture(t, 0)
	for i := range 300 {
		full, _ := x.s.fullKey(blockKey("sandboxes/a/", fmt.Sprintf("%064x", i), false))
		x.objects[full] = fakeObject{data: []byte("x")}
	}
	if err := x.s.Sweep(t.Context(), "sandboxes/a/"); err != nil {
		t.Fatal(err)
	}
	if got := x.fakeS3.keys(""); len(got) != 2 {
		t.Errorf("%d objects left, want the 2 manifests", len(got))
	}
	if len(x.asked) != 2 {
		t.Errorf("%d requests, want a listing and a delete", len(x.asked))
	}
}

// A bucket without DeleteObjects, or that answers it in a way that says
// nothing, gets a request for each key.
func TestDeleteAllWithoutDeleteObjects(t *testing.T) {
	status := func(code int, body string) func(*deleteFixture, http.ResponseWriter, *http.Request, []string) {
		return func(_ *deleteFixture, w http.ResponseWriter, _ *http.Request, _ []string) {
			w.WriteHeader(code)
			io.WriteString(w, body)
		}
	}
	for name, answer := range map[string]func(x *deleteFixture, w http.ResponseWriter, r *http.Request, keys []string){
		"not implemented": status(501, `<Error><Code>NotImplemented</Code></Error>`),
		"bad request":     status(400, `<Error><Code>InvalidArgument</Code></Error>`),
		"no such method":  status(405, ""),
		"not found":       status(404, ""),
		"forbidden":       status(403, `<Error><Code>AccessDenied</Code></Error>`),
		"broken":          status(500, `<Error><Code>InternalError</Code></Error>`),
		"busy":            status(503, `<Error><Code>SlowDown</Code></Error>`),
		"redirect":        status(307, ""),
		"empty":           status(200, ""),
		"a page":          status(200, "<html><body>ok</body></html>"),
		"an error in 200": status(200, `<Error><Code>InternalError</Code></Error>`),
		"names nothing":   status(200, `<DeleteResult></DeleteResult>`),
		"names others":    status(200, `<DeleteResult><Deleted><Key>sandboxes/b/x</Key></Deleted></DeleteResult>`),
		"cut before": func(*deleteFixture, http.ResponseWriter, *http.Request, []string) {
			panic(http.ErrAbortHandler)
		},
		"cut in the answer": func(x *deleteFixture, w http.ResponseWriter, _ *http.Request, keys []string) {
			var b strings.Builder
			x.answerDelete(&b, keys)
			io.WriteString(w, b.String()[:b.Len()/2])
			w.(http.Flusher).Flush()
			panic(http.ErrAbortHandler)
		},
		"half": func(x *deleteFixture, w http.ResponseWriter, _ *http.Request, keys []string) {
			x.answerDelete(w, keys[:len(keys)/2])
		},
	} {
		t.Run(name, func(t *testing.T) {
			x := newDeleteFixture(t, 40)
			x.bulk = func(w http.ResponseWriter, r *http.Request, keys []string) { answer(x, w, r, keys) }
			if failed := x.s.DeleteAll(t.Context(), x.keys); len(failed) != 0 {
				t.Errorf("%v", failed)
			}
			x.onlyOthersLeft(t)
			if len(x.asked) > len(x.keys)+1 {
				t.Errorf("%d requests for %d keys", len(x.asked), len(x.keys))
			}
		})
	}
}

// A bucket that never answers a DeleteObjects leaves time to do without.
func TestDeleteAllWhenDeleteObjectsHangs(t *testing.T) {
	x := newDeleteFixture(t, 20)
	x.bulk = func(_ http.ResponseWriter, r *http.Request, _ []string) { <-r.Context().Done() }
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	if failed := x.s.DeleteAll(ctx, x.keys); len(failed) != 0 {
		t.Error(failed)
	}
	x.onlyOthersLeft(t)
}

// Keys that can't be deleted are named, each with its error, and the others go.
func TestDeleteAllNamesWhatIsLeft(t *testing.T) {
	for _, bulk := range []bool{true, false} {
		x := newDeleteFixture(t, 30)
		if !bulk {
			x.bulk = func(w http.ResponseWriter, _ *http.Request, _ []string) { w.WriteHeader(http.StatusNotImplemented) }
		}
		stuck := []string{x.keys[0], x.keys[7], x.keys[30]}
		x.keep = map[string]bool{}
		for _, k := range stuck {
			full, _ := x.s.fullKey(k)
			x.keep[full] = true
		}
		failed := x.s.DeleteAll(t.Context(), x.keys)
		for _, k := range stuck {
			if err := failed[k]; err == nil || !strings.Contains(err.Error(), k+": http 403: AccessDenied") {
				t.Errorf("bulk=%t: %s: %v", bulk, k, err)
			}
		}
		if len(failed) != len(stuck) || len(x.fakeS3.keys("")) != len(stuck)+1 {
			t.Errorf("bulk=%t: %d failed and %d objects left: %v", bulk, len(failed), len(x.fakeS3.keys("")), failed)
		}
	}
}

// A caller that goes away, before or in the middle, hears of each key that may
// still be there.
func TestDeleteAllCancelled(t *testing.T) {
	for at := range 4 {
		x := newDeleteFixture(t, 50)
		x.bulk = func(w http.ResponseWriter, _ *http.Request, _ []string) { w.WriteHeader(http.StatusNotImplemented) }
		ctx, cancel := context.WithCancel(t.Context())
		if at == 0 {
			cancel()
		}
		record, asked := x.hook, 0
		var mu sync.Mutex
		x.hook = func(method, key string) {
			record(method, key)
			mu.Lock()
			defer mu.Unlock()
			if asked++; asked == at {
				cancel()
			}
		}
		failed := x.s.DeleteAll(ctx, x.keys)
		if len(failed) == 0 {
			t.Fatalf("cancelled at request %d: nothing failed", at)
		}
		for _, k := range x.keys {
			full, _ := x.s.fullKey(k)
			x.mu.Lock()
			_, there := x.objects[full]
			x.mu.Unlock()
			if err := failed[k]; there && !errors.Is(err, context.Canceled) {
				t.Errorf("cancelled at request %d: %s is there, and its error is %v", at, k, err)
			}
		}
		cancel()
	}
}

// Keys come to the bucket as they are, whatever is in them.
func TestDeleteAllOddKeys(t *testing.T) {
	x := newDeleteFixture(t, 0)
	odd := []string{`a/<b>&"c'`, "a/ü ß", "a/x+y%20z", "a/]]>"}
	for _, k := range odd {
		full, _ := x.s.fullKey(k)
		x.objects[full] = fakeObject{}
	}
	if failed := x.s.DeleteAll(t.Context(), append(odd, x.keys...)); len(failed) != 0 {
		t.Error(failed)
	}
	x.onlyOthersLeft(t)
	if len(x.asked) != 2 {
		t.Errorf("%d requests: the bucket did not know its keys again", len(x.asked))
	}
}
