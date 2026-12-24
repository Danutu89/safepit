package runtime

import (
	"archive/tar"
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func archive(t *testing.T, hdrs ...tar.Header) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, h := range hdrs {
		body := ""
		if h.Typeflag == tar.TypeReg {
			body = "owned"
			h.Size = int64(len(body))
		}
		if h.Mode == 0 {
			h.Mode = 0o755
		}
		if err := tw.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
		tw.Write([]byte(body))
	}
	tw.Close()
	return &buf
}

func TestReadTarStaysInItsDirectory(t *testing.T) {
	outside := t.TempDir()
	for name, hdrs := range map[string][]tar.Header{
		"file through a symlink": {
			{Name: "a", Typeflag: tar.TypeSymlink, Linkname: outside},
			{Name: "a/f", Typeflag: tar.TypeReg}},
		"file over a symlink": {
			{Name: "f", Typeflag: tar.TypeSymlink, Linkname: filepath.Join(outside, "f")},
			{Name: "f", Typeflag: tar.TypeReg}},
		"directory through a symlink": {
			{Name: "a", Typeflag: tar.TypeSymlink, Linkname: outside},
			{Name: "a/d", Typeflag: tar.TypeDir}},
		"symlink through a symlink": {
			{Name: "a", Typeflag: tar.TypeSymlink, Linkname: outside},
			{Name: "a/l", Typeflag: tar.TypeSymlink, Linkname: "x"}},
		"parent": {{Name: "../f", Typeflag: tar.TypeReg}},
	} {
		if err := readTar(archive(t, hdrs...), filepath.Join(t.TempDir(), "root")); err == nil {
			t.Errorf("%s: accepted", name)
		}
		wantNoEntries(t, outside)
	}
}

func TestTarRoundTrip(t *testing.T) {
	src, dst := t.TempDir(), filepath.Join(t.TempDir(), "new")
	for name, mode := range map[string]os.FileMode{"d/run.sh": 0o755, "d/e/secret": 0o600} {
		p := filepath.Join(src, name)
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(name), mode); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("d/run.sh", filepath.Join(src, "link")); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := writeTar(&buf, src); err != nil {
		t.Fatal(err)
	}
	if err := readTar(&buf, dst); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(dst, "link")); err != nil || string(b) != "d/run.sh" {
		t.Fatalf("through the symlink: %q %v", b, err)
	}
	if fi, err := os.Stat(filepath.Join(dst, "d/e/secret")); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode: %v %v", fi, err)
	}
	if fi, err := os.Stat(dst); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("root mode: %v %v", fi, err)
	}
}

// A running sandbox keeps writing and deleting files during its snapshot.
func TestWriteTarOfAChangingDirectory(t *testing.T) {
	root := t.TempDir()
	log := filepath.Join(root, "log")
	if err := os.WriteFile(log, []byte(strings.Repeat("x", 1<<20)), 0o600); err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	churn := func(f func()) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					f()
				}
			}
		}()
	}
	churn(func() {
		if f, err := os.OpenFile(log, os.O_APPEND|os.O_WRONLY, 0); err == nil {
			f.Write([]byte("more"))
			f.Close()
		}
	})
	churn(func() {
		p := filepath.Join(root, "tmp", "x")
		os.MkdirAll(filepath.Dir(p), 0o700)
		os.WriteFile(p, []byte("x"), 0o600)
		os.RemoveAll(filepath.Dir(p))
	})
	var err error
	for range 100 {
		var buf bytes.Buffer
		if err = writeTar(&buf, root); err != nil {
			break
		}
		if err = readTar(&buf, filepath.Join(t.TempDir(), "out")); err != nil {
			break
		}
	}
	close(stop)
	wg.Wait()
	if err != nil {
		t.Fatal(err)
	}
}

func TestTarKeepsModesTheUmaskMasks(t *testing.T) {
	src, dst := t.TempDir(), filepath.Join(t.TempDir(), "new")
	want := map[string]os.FileMode{"f": 0o627, "all": 0o666, "d": 0o777}
	for name, mode := range want {
		p := filepath.Join(src, name)
		var err error
		if name == "d" {
			err = os.Mkdir(p, 0o700)
		} else {
			err = os.WriteFile(p, nil, 0o600)
		}
		if err == nil {
			err = os.Chmod(p, mode)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	var buf bytes.Buffer
	if err := writeTar(&buf, src); err != nil {
		t.Fatal(err)
	}
	if err := readTar(&buf, dst); err != nil {
		t.Fatal(err)
	}
	for name, mode := range want {
		info, err := os.Stat(filepath.Join(dst, name))
		if err != nil || info.Mode().Perm() != mode {
			t.Errorf("%s: %v %v, want %v", name, info.Mode(), err, mode)
		}
	}
}
