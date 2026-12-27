package snapshot

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestDiskRoundTrip(t *testing.T) {
	ctx := context.Background()
	d, err := NewDisk(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Put(ctx, "sandboxes/a/s1/mem", strings.NewReader("memory")); err != nil {
		t.Fatal(err)
	}
	m := &Manifest{SandboxID: "a", Runtime: "local", Parts: map[string]string{"mem": "sandboxes/a/s1/mem"}}
	if err := PutManifest(ctx, d, "sandboxes/a/s1/", m); err != nil {
		t.Fatal(err)
	}
	got, err := GetManifest(ctx, d, "sandboxes/a/s1/")
	if err != nil || got.Parts["mem"] != "sandboxes/a/s1/mem" {
		t.Fatalf("manifest: %+v %v", got, err)
	}
	rc, err := d.Get(ctx, "sandboxes/a/s1/mem")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(rc)
	rc.Close()
	if string(b) != "memory" {
		t.Fatalf("got %q", b)
	}
	list, _ := d.List(ctx, "sandboxes/a/")
	if len(list) != 2 {
		t.Fatalf("list: %+v", list)
	}
	if err := d.Delete(ctx, "sandboxes/a/s1/mem"); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Stat(ctx, "sandboxes/a/s1/mem"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("want ErrNotFound, got %v", err)
	}
	// Keys cannot escape the directory.
	p, _ := d.LocalPath("../../etc/passwd")
	if !strings.HasPrefix(p, d.Dir) {
		t.Fatalf("escaped: %s", p)
	}
}

// listAll is List by its definition: every blob of the store whose key starts
// with prefix.
func listAll(t *testing.T, d *Disk, prefix string) []string {
	t.Helper()
	keys := []string{}
	err := filepath.WalkDir(d.Dir, func(p string, e fs.DirEntry, err error) error {
		if err != nil || e.IsDir() || strings.HasPrefix(e.Name(), putTmp) {
			return err
		}
		rel, err := filepath.Rel(d.Dir, p)
		if key := filepath.ToSlash(rel); strings.HasPrefix(key, prefix) {
			keys = append(keys, key)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(keys)
	return keys
}

func TestDiskListKeepsThePrefix(t *testing.T) {
	ctx := t.Context()
	parent := t.TempDir()
	d, err := NewDisk(filepath.Join(parent, "store"))
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{
		"top", "sandboxes/a/s1/mem", "sandboxes/a/s1/manifest.json", "sandboxes/a/fork/mem", "sandboxes/ab/s1/mem",
		"sandboxes/b/hibernate/mem", "sandboxes/b/..odd", "sandboxes/b/ sp ace/x", "sandboxes-old/a/mem", "bases/1/x",
	} {
		if _, err := d.Put(ctx, key, strings.NewReader(key)); err != nil {
			t.Fatal(err)
		}
	}
	// A blob being written, a file beside the store, and links out of it.
	for p, link := range map[string]string{
		"store/sandboxes/a/s1/" + putTmp + "1": "", "sandboxes/a/secret": "", "secret/x": "",
		"store/out": parent, "store/sandboxes/a/out": filepath.Join(parent, "secret"),
	} {
		p = filepath.Join(parent, p)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if link != "" {
			err = os.Symlink(link, p)
		} else {
			err = os.WriteFile(p, []byte("x"), 0o600)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	found := 0
	for _, prefix := range []string{
		"", "t", "top", "top/", "sandboxes", "sandboxes/", "sandboxes/a", "sandboxes/a/", "sandboxes/a/s1", "sandboxes/a/s1/", "sandboxes/a/s1/m",
		"sandboxes/a/s1/mem", "sandboxes/a/s1/mem/", "sandboxes/a/s1/mem/x", "sandboxes/ab/", "sandboxes/b/", "sandboxes/b/.", "sandboxes/b/..", "sandboxes/b/ sp",
		"sandboxes/none/", "none/", "bases/1/",
		// None of these is the start of a key.
		"/", "/sandboxes/", "//", ".", "./", "./sandboxes/", "..", "../", "../sandboxes/", "../sandboxes/a/", "sandboxes/../sandboxes/a/",
		"sandboxes/../../sandboxes/a/", "sandboxes//a/", "sandboxes/a//", "sandboxes/./a/", "out/", "out/secret/", "out/sandboxes/a/", "sandboxes/a/out/", "a\x00/", "a\x00",
		filepath.Join(parent, "sandboxes") + "/",
	} {
		want := listAll(t, d, prefix)
		list, err := d.List(ctx, prefix)
		if err != nil {
			t.Errorf("%q: %v", prefix, err)
		}
		got := []string{}
		for _, in := range list {
			got = append(got, in.Key)
			if in.ModTime.IsZero() || in.Size == 0 {
				t.Errorf("%q: %+v", prefix, in)
			}
		}
		found += len(got)
		if !slices.Equal(got, want) {
			t.Errorf("%q lists %q, want %q", prefix, got, want)
		}
	}
	if found < 40 {
		t.Errorf("only %d blobs in all the lists: the test compares nothing", found)
	}
}

// The blobs of one sandbox are found without a look at those of the others.
func TestDiskListReadsOnlyThePrefix(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root reads every directory")
	}
	d, err := NewDisk(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"sandboxes/a/s1/mem", "sandboxes/b/s1/mem", "bases/1/x"} {
		if _, err := d.Put(t.Context(), key, strings.NewReader("x")); err != nil {
			t.Fatal(err)
		}
	}
	for _, dir := range []string{"sandboxes/b", "bases"} {
		p := filepath.Join(d.Dir, dir)
		if err := os.Chmod(p, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.Chmod(p, 0o700) })
	}
	for _, prefix := range []string{"sandboxes/a/", "sandboxes/a/s1/", "sandboxes/a"} {
		if list, err := d.List(t.Context(), prefix); err != nil || len(list) != 1 {
			t.Errorf("%q: %+v, %v", prefix, list, err)
		}
	}
	// A sandbox whose blobs can't be read is not one without any.
	for _, prefix := range []string{"sandboxes/b/", "sandboxes/b/s1/"} {
		if list, err := d.List(t.Context(), prefix); err == nil {
			t.Errorf("%q: %+v and no error", prefix, list)
		}
	}
}

func TestS3Defaults(t *testing.T) {
	s := NewS3(S3Config{Bucket: "b"})
	if !s.pathStyle() || s.Config.PartSize != 64<<20 || s.Config.Region != "us-east-1" {
		t.Fatalf("defaults: pathStyle=%v partSize=%d region=%q", s.pathStyle(), s.Config.PartSize, s.Config.Region)
	}
}

func TestOpenSnapshotSpecs(t *testing.T) {
	dir := t.TempDir()
	st, err := Open("", dir)
	if err != nil {
		t.Fatal(err)
	}
	d, ok := st.(*Disk)
	if !ok || d.Dir != filepath.Join(dir, "snapshots") {
		t.Fatalf("default open: %T %+v", st, st)
	}
	st, err = Open("s3://mybucket/pre/fix?endpoint=http%3A%2F%2F127.0.0.1%3A9000&region=eu-central-1&path_style=true&cache_max_bytes=1024", dir)
	if err != nil {
		t.Fatal(err)
	}
	s3, ok := st.(*S3)
	if !ok {
		t.Fatalf("s3 open returned %T", st)
	}
	if s3.Config.Bucket != "mybucket" || s3.Config.Prefix != "pre/fix" ||
		s3.Config.Endpoint != "http://127.0.0.1:9000" || s3.Config.Region != "eu-central-1" ||
		!s3.pathStyle() || s3.Config.CacheMaxBytes != 1024 || s3.Config.CacheDir != filepath.Join(dir, "snapshot-cache") {
		t.Fatalf("s3 config: %+v", s3.Config)
	}
	st, err = Open("s3://b/p?path_style=false", dir)
	if err != nil {
		t.Fatal(err)
	}
	if s3 := st.(*S3); s3.pathStyle() || s3.Config.PathStyle {
		t.Fatalf("path_style=false: %+v", s3.Config)
	}
	if _, err := Open("bogus:spec", dir); err == nil {
		t.Fatal("unknown snapshot spec accepted")
	}
}
