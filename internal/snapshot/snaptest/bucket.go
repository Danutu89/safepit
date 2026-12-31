// Package snaptest has a bucket for tests of what uses the store of snapshots. The
// protocol itself is tested in internal/snapshot.
package snaptest

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/Danutu89/safepit/internal/snapshot"
)

// Bucket is one in memory, which believes every signature. It counts versions, so
// that a replaced object has another ETag.
type Bucket struct {
	URL string

	mu      sync.Mutex
	objects map[string]object
	version int
	before  func(method, key string) bool
}

type object struct {
	b       []byte
	version int
}

func New(t testing.TB) *Bucket {
	b := &Bucket{objects: map[string]object{}}
	srv := httptest.NewServer(b)
	t.Cleanup(srv.Close)
	b.URL = srv.URL
	return b
}

// Open returns the bucket as one node sees it.
func (b *Bucket) Open(t testing.TB) *snapshot.S3 {
	return snapshot.NewS3(snapshot.S3Config{Endpoint: b.URL, Bucket: "b", AccessKey: "a", SecretKey: "s", CacheDir: t.TempDir()})
}

// Before has f called at each request, before it does anything. With false the
// request is refused, and nobody tries it again. f may use the bucket.
func (b *Bucket) Before(f func(method, key string) bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.before = f
}

// Keys returns the keys under prefix, in order.
func (b *Bucket) Keys(prefix string) []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []string
	for _, k := range slices.Sorted(maps.Keys(b.objects)) {
		if strings.HasPrefix(k, prefix) {
			out = append(out, k)
		}
	}
	return out
}

// Get returns nil for what is not there.
func (b *Bucket) Get(key string) []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return bytes.Clone(b.objects[key].b)
}

func (b *Bucket) Put(key string, data []byte) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.version++
	b.objects[key] = object{data, b.version}
}

// Copy is all that the bucket has now, and Restore makes it have that again.
func (b *Bucket) Copy() map[string][]byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := map[string][]byte{}
	for k, o := range b.objects {
		out[k] = bytes.Clone(o.b)
	}
	return out
}

func (b *Bucket) Restore(all map[string][]byte) {
	b.mu.Lock()
	b.objects = map[string]object{}
	b.mu.Unlock()
	for k, data := range all {
		b.Put(k, data)
	}
}

// Holding returns the keys of the objects that have the text in them.
func (b *Bucket) Holding(text string) []string {
	var out []string
	for k, data := range b.Copy() {
		if bytes.Contains(data, []byte(text)) {
			out = append(out, k)
		}
	}
	slices.Sort(out)
	return out
}

func (b *Bucket) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	key := strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, "/b"), "/")
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return
	}
	list := r.Method == http.MethodGet && r.URL.Query().Get("list-type") == "2"
	if list {
		key = r.URL.Query().Get("prefix")
	}
	b.mu.Lock()
	before := b.before
	b.mu.Unlock()
	if before != nil {
		method := r.Method
		if list {
			method = "LIST"
		}
		if !before(method, key) {
			w.WriteHeader(http.StatusForbidden)
			return
		}
	}
	switch {
	case r.Method == http.MethodPut:
		b.Put(key, body)
	case r.Method == http.MethodDelete:
		b.mu.Lock()
		delete(b.objects, key)
		b.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodPost: // DeleteObjects, and parts of an upload
		w.WriteHeader(http.StatusNotImplemented)
	case list:
		type entry struct {
			Key  string `xml:"Key"`
			Size int    `xml:"Size"`
		}
		type common struct {
			Prefix string `xml:"Prefix"`
		}
		var out struct {
			XMLName  xml.Name `xml:"ListBucketResult"`
			Contents []entry  `xml:"Contents"`
			Common   []common `xml:"CommonPrefixes"`
		}
		delimiter := r.URL.Query().Get("delimiter")
		for _, k := range b.Keys(key) {
			if dir, _, ok := strings.Cut(k[len(key):], delimiter); delimiter != "" && ok {
				if at := (common{key + dir + delimiter}); !slices.Contains(out.Common, at) {
					out.Common = append(out.Common, at)
				}
				continue
			}
			out.Contents = append(out.Contents, entry{k, len(b.Get(k))})
		}
		xml.NewEncoder(w).Encode(out)
	default:
		b.mu.Lock()
		o, ok := b.objects[key]
		b.mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		data, code := o.b, http.StatusOK
		w.Header().Set("ETag", fmt.Sprintf(`"%d"`, o.version))
		if from, to, ok := strings.Cut(strings.TrimPrefix(r.Header.Get("Range"), "bytes="), "-"); ok {
			a, _ := strconv.Atoi(from)
			z, _ := strconv.Atoi(to)
			if a >= len(data) {
				w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
				return
			}
			data, code = data[a:min(z+1, len(data))], http.StatusPartialContent
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		w.WriteHeader(code)
		if r.Method == http.MethodGet {
			w.Write(data)
		}
	}
}
