package node

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/snapshot"
)

// bucket is as much of S3 as small blobs need.
type bucket struct {
	mu      sync.Mutex
	objects map[string]string
}

func (b *bucket) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b.mu.Lock()
	defer b.mu.Unlock()
	switch r.Method {
	case http.MethodPut:
		body, _ := io.ReadAll(r.Body)
		b.objects[r.URL.Path] = string(body)
	case http.MethodGet, http.MethodHead:
		body, ok := b.objects[r.URL.Path]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("ETag", `"1"`)
		http.ServeContent(w, r, "", time.Time{}, strings.NewReader(body))
	default:
		http.Error(w, "not in this test", http.StatusNotImplemented)
	}
}

func (b *bucket) keys() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	var keys []string
	for k := range b.objects {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// Opening the snapshot store cleans up after the previous process, and must
// leave what a hibernated sandbox is resumed from, however old.
func TestOpeningTheStoreKeepsTheHibernated(t *testing.T) {
	s3 := &bucket{objects: map[string]string{}}
	srv := httptest.NewServer(s3)
	defer srv.Close()
	t.Setenv("AWS_ACCESS_KEY_ID", "test")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test")

	for name, spec := range map[string]string{"disk": "", "S3": "s3://bucket/pre?endpoint=" + url.QueryEscape(srv.URL)} {
		t.Run(name, func(t *testing.T) {
			data := t.TempDir()
			d := hostDisk{state: data, snaps: filepath.Join(data, "snapshots")}
			start := func() (*Node, *hookRuntime) {
				store, err := snapshot.Open(spec, data)
				if err != nil {
					t.Fatal(err)
				}
				n, rt, _ := d.start(t, Config{Snapshots: store, SnapshotsPrivate: spec == ""})
				return n, rt
			}
			readMem := func(n *Node) string {
				t.Helper()
				path, err := n.cfg.Snapshots.(snapshot.LocalPather).LocalPath(hibernatePrefix("sb1") + "mem.bin")
				if err != nil {
					t.Fatal(err)
				}
				b, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				return string(b)
			}
			n, _ := start()
			createWithSecrets(t, n, "sb1")
			hibernate(t, n, "sb1")
			if got := readMem(n); got != "mem of sb1" { // on S3, now in the cache too
				t.Fatalf("memory %q", got)
			}
			if err := n.Close(); err != nil {
				t.Fatal(err)
			}
			objects := s3.keys()

			// A long time later, with a download and a write cut short.
			half := filepath.Join(d.snaps, "sandboxes", "sb1", "hibernate", ".put-1")
			if spec != "" {
				half = filepath.Join(data, "snapshot-cache", "pre", ".dl-1")
			}
			if err := os.MkdirAll(filepath.Dir(half), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(half, []byte("half"), 0o600); err != nil {
				t.Fatal(err)
			}
			old := time.Now().Add(-1000 * time.Hour)
			for path := range contents(t, hostDisk{state: data, snaps: data}) {
				if err := os.Chtimes(path, old, old); err != nil {
					t.Fatal(err)
				}
			}

			n2, rt2 := start()
			if _, err := os.Stat(half); !os.IsNotExist(err) {
				t.Errorf("the half-written file is still there: %v", err)
			}
			if got := s3.keys(); !slices.Equal(got, objects) {
				t.Errorf("in the bucket: %v, was %v", got, objects)
			}
			var mem string
			rt2.onRestore = func(context.Context, string) error { mem = readMem(n2); return nil }
			checkResumes(t, n2, rt2, "sb1", testPolicy)
			if mem != "mem of sb1" {
				t.Errorf("resumed from the memory %q", mem)
			}
		})
	}
}
