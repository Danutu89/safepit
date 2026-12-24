package snapshot

import (
	"context"
	"errors"
	"io"
	"path/filepath"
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
