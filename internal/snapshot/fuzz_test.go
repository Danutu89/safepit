package snapshot

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// FuzzManifest reads a manifest from a store that other nodes write too.
func FuzzManifest(f *testing.F) {
	const p = "sandboxes/x/fork/"
	good, _ := json.Marshal(&Manifest{SandboxID: "x", Runtime: "gvisor", Parts: map[string]string{"checkpoint.tar": p + "checkpoint.tar"}})
	f.Add(good)
	f.Add([]byte(`null`))
	f.Add([]byte(`{}`))
	f.Add([]byte(`{"runtime":"firecracker","parts":{"mem":"sandboxes/other/mem"}}`))
	f.Add([]byte(`{"runtime":"firecracker","parts":{"mem":"sandboxes/x/fork/../../other/mem"}}`))
	f.Add(append(bytes.Clone(good), good...))
	f.Add(append(bytes.Clone(good), 0))
	f.Add(good[:len(good)/2])
	f.Fuzz(func(t *testing.T, b []byte) {
		d := &Disk{Dir: t.TempDir()}
		if _, err := d.Put(t.Context(), p+"manifest.json", bytes.NewReader(b)); err != nil {
			t.Fatal(err)
		}
		m, err := GetManifest(t.Context(), d, p)
		if err != nil {
			return
		}
		if !json.Valid(b) {
			t.Fatalf("read a manifest from %q", b)
		}
		if m.Runtime == "" || len(m.Parts) == 0 {
			t.Fatalf("%q passes for a manifest", b)
		}
		for name, key := range m.Parts {
			if clean, err := cleanObjectKey(key); err != nil || clean != key || !strings.HasPrefix(key, p) {
				t.Fatalf("part %q of the snapshot in %s is %q", name, p, key)
			}
		}
		if err := PutManifest(t.Context(), d, p, m); err != nil {
			t.Fatal(err)
		}
		if again, err := GetManifest(t.Context(), d, p); err != nil || !reflect.DeepEqual(m, again) {
			t.Fatalf("written and read again: %+v, %v; it was %+v", again, err, m)
		}
	})
}

// FuzzKeys checks that a key, however it is written, stays inside the store
// and means the same thing to both stores and to every call.
func FuzzKeys(f *testing.F) {
	for _, k := range []string{"sandboxes/x/mem", "/a", "../../etc/passwd", "a/../../b", "", ".", "/", "a//b/", "a\x00b", "a\\..\\b", "%2e%2e/x", "a/./b", ".put-x"} {
		f.Add(k)
	}
	f.Fuzz(func(t *testing.T, key string) {
		if len(key) > 200 {
			return
		}
		root := t.TempDir()
		d := &Disk{Dir: filepath.Join(root, "store")}
		s := fuzzS3(t, nil)
		p, derr := d.path(key)
		clean, serr := cleanObjectKey(key)
		if (derr == nil) != (serr == nil) {
			t.Fatalf("disk: %v, S3: %v", derr, serr)
		}
		if _, err := d.Put(t.Context(), key, strings.NewReader("data")); err != nil {
			return
		}
		if derr != nil {
			t.Fatal("Put took a bad key")
		}
		if !strings.HasPrefix(p, d.Dir+"/") || !strings.HasPrefix(s.cachePath(clean), s.Config.CacheDir+"/") {
			t.Fatalf("%q is %q on disk and %q in the cache", key, p, s.cachePath(clean))
		}
		if es, _ := os.ReadDir(root); len(es) != 1 {
			t.Fatalf("%q was written outside the store: %v", key, es)
		}
		if u, err := s.objectURL(key, nil); err != nil || u.Path != "/b/snap/"+clean {
			t.Fatalf("%q is %v in the bucket, %v", key, u, err)
		}
		infos, err := d.List(t.Context(), "")
		if err != nil || (len(infos) != 1 && !strings.HasPrefix(filepath.Base(clean), putTmp)) {
			t.Fatalf("listed %v, %v", infos, err)
		}
		if len(infos) == 1 && infos[0].Key != clean {
			t.Fatalf("%q is listed as %q", key, infos[0].Key)
		}
		if err := d.Delete(t.Context(), clean); err != nil {
			t.Fatal(err)
		}
		if _, err := d.Stat(t.Context(), key); !errors.Is(err, ErrNotFound) {
			t.Fatalf("still there after Delete: %v", err)
		}
	})
}
