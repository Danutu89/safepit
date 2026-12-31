package runtime

import (
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/snapshot"
)

// fakeS3 is a bucket in memory that believes every signature. The protocol is
// tested in internal/snapshot.
type fakeS3 struct {
	mu      sync.Mutex
	objects map[string][]byte
	gets    int
	sent    int64
	// Each answer to a GET takes delay, and its size at rate bytes a second.
	delay time.Duration
	rate  int64
	// hold, when set, keeps the answers to GETs of keys that it picks.
	hold func(key string)
	// holdBig, when set, is called before each answer to a GET, with its size.
	holdBig func(n int)
	// refuse, when set, picks the requests that get a 403, which nobody tries
	// again.
	refuse func(method, key string) bool
}

// newFakeS3 returns a bucket and a function that opens it as another node would.
func newFakeS3(t *testing.T) (*fakeS3, func(edit ...func(*snapshot.S3Config)) *snapshot.S3) {
	f := &fakeS3{objects: map[string][]byte{}}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return f, func(edit ...func(*snapshot.S3Config)) *snapshot.S3 {
		cfg := snapshot.S3Config{Endpoint: srv.URL, Bucket: "b", AccessKey: "a", SecretKey: "s", CacheDir: t.TempDir()}
		for _, e := range edit {
			e(&cfg)
		}
		return snapshot.NewS3(cfg)
	}
}

func (f *fakeS3) has(part string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for k := range f.objects {
		if strings.Contains(k, part) {
			return true
		}
	}
	return false
}

func (f *fakeS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	key := strings.TrimPrefix(r.URL.Path, "/b/")
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	if f.refuse != nil && f.refuse(r.Method, key) {
		f.mu.Unlock()
		w.WriteHeader(http.StatusForbidden)
		return
	}
	b, ok := f.objects[key]
	hold, holdBig, delay, rate := f.hold, f.holdBig, f.delay, f.rate
	switch {
	case r.Method == http.MethodPut:
		f.objects[key] = body
	case r.Method == http.MethodDelete:
		delete(f.objects, key)
	case r.Method == http.MethodGet && r.URL.Query().Get("list-type") == "2":
		type object struct {
			Key  string `xml:"Key"`
			Size int    `xml:"Size"`
		}
		out := struct {
			XMLName  xml.Name `xml:"ListBucketResult"`
			Contents []object `xml:"Contents"`
		}{}
		for k, b := range f.objects {
			if strings.HasPrefix(k, r.URL.Query().Get("prefix")) {
				out.Contents = append(out.Contents, object{k, len(b)})
			}
		}
		sort.Slice(out.Contents, func(i, j int) bool { return out.Contents[i].Key < out.Contents[j].Key })
		b, _ = xml.Marshal(out)
		ok = true
	}
	f.mu.Unlock()
	if r.Method == http.MethodPut || r.Method == http.MethodDelete {
		return
	}
	time.Sleep(delay)
	if r.Method == http.MethodGet && hold != nil {
		hold(key)
	}
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	w.Header().Set("ETag", fmt.Sprintf(`"%d"`, len(b)))
	code := http.StatusOK
	if from, to, ok := strings.Cut(strings.TrimPrefix(r.Header.Get("Range"), "bytes="), "-"); ok {
		a, _ := strconv.Atoi(from)
		z, _ := strconv.Atoi(to)
		b, code = b[a:min(z+1, len(b))], http.StatusPartialContent
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(b)))
	w.WriteHeader(code)
	if r.Method == http.MethodGet {
		f.mu.Lock()
		f.gets++
		f.sent += int64(len(b))
		f.mu.Unlock()
		if holdBig != nil {
			holdBig(len(b))
		}
		if rate > 0 {
			time.Sleep(time.Duration(int64(len(b)) * int64(time.Second) / rate))
		}
		w.Write(b)
	}
}
