package ext4

import (
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The images of testdata were copied while they were mounted: most of what is in
// them is still only in the journal. "new" has the defaults of mkfs.ext4, "old"
// block maps and a journal without checksums. The .want files are what find
// printed in the mounted ones.
func dirtyImage(t testing.TB, name string) []byte {
	t.Helper()
	fh, err := os.Open(filepath.Join("testdata", name+".img.gz"))
	if err != nil {
		t.Fatal(err)
	}
	defer fh.Close()
	zr, err := gzip.NewReader(fh)
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(zr)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func open(t testing.TB, img []byte) *FS {
	t.Helper()
	f, err := Open(bytes.NewReader(img), int64(len(img)))
	if err != nil {
		t.Fatal(err)
	}
	return f
}

// findMode writes a mode the way find does.
func findMode(m fs.FileMode) string {
	kind := "-"
	switch {
	case m&fs.ModeCharDevice != 0:
		kind = "c"
	case m.IsDir():
		kind = "d"
	case m&fs.ModeSymlink != 0:
		kind = "l"
	case m&fs.ModeNamedPipe != 0:
		kind = "p"
	}
	bits := m.Perm().String()
	if m&fs.ModeSetuid != 0 {
		bits = bits[:3] + "s" + bits[4:]
	}
	return kind + bits[1:]
}

func TestDirtyImages(t *testing.T) {
	for _, name := range []string{"new", "old"} {
		t.Run(name, func(t *testing.T) {
			f := open(t, dirtyImage(t, name))
			if len(f.journal) == 0 {
				t.Fatal("the image has an empty journal: it tests nothing")
			}
			var got []string
			var walk func(dir string)
			walk = func(dir string) {
				l, err := f.ReadDir(dir, 1000)
				if err != nil {
					t.Fatalf("%s: %v", dir, err)
				}
				for _, i := range l {
					p := strings.TrimPrefix(i.Path, "/")
					if p == "lost+found" {
						continue
					}
					got = append(got, fmt.Sprintf("%s %d %s %d.%09d0", p, i.Size, findMode(i.Mode), i.ModTime.Unix(), i.ModTime.Nanosecond()))
					if i.Mode.IsDir() && p != "many" && p != "new/deep" {
						walk(i.Path)
					}
				}
			}
			walk("/")
			slices.Sort(got)
			b, err := os.ReadFile(filepath.Join("testdata", name+".want"))
			if err != nil {
				t.Fatal(err)
			}
			want := strings.Split(strings.TrimSpace(string(b)), "\n")
			slices.Sort(want)
			if !slices.Equal(got, want) {
				t.Fatalf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
			}
			for p, want := range map[string]string{
				"/etc/hostname": "changed\n", "usr/name": "changed\n", "/../etc/./hostname": "changed\n",
				"big": strings.Repeat("a", 10), "/new/deep/299": "299\n", "bin/tool": "", "sparse": strings.Repeat("\x00", 5000001),
			} {
				r, err := f.Open(p)
				if err != nil {
					t.Fatalf("%s: %v", p, err)
				}
				if b, err := io.ReadAll(r); err != nil || string(b) != want {
					t.Errorf("%s: %d bytes, %v", p, len(b), err)
				}
			}
			for dir, want := range map[string]int{"many": 700, "/new/deep": 300, "bin": 1} {
				if l, err := f.ReadDir(dir, want); err != nil || len(l) != want {
					t.Errorf("%s: %d entries, %v", dir, len(l), err)
				}
				if _, err := f.ReadDir(dir, want-1); !errors.Is(err, ErrTooMany) {
					t.Errorf("%s with a lower limit: %v", dir, err)
				}
			}
			if i, err := f.Stat("/bin/tool"); err != nil || i.Path != "/bin/tool" || i.Mode&fs.ModeSetuid == 0 {
				t.Errorf("stat: %+v, %v", i, err)
			}
			for _, p := range []string{"/old", "/none/x", "long"} {
				if _, err := f.ReadDir(p, 10); !errors.Is(err, fs.ErrNotExist) {
					t.Errorf("%s: %v", p, err)
				}
			}
			for _, p := range []string{"loop", "loop/x", "big", "big/x"} {
				if _, err := f.ReadDir(p, 10); err == nil || errors.Is(err, fs.ErrNotExist) {
					t.Errorf("%s: %v", p, err)
				}
			}
			if _, err := f.Open("/etc"); err == nil {
				t.Error("opened a directory")
			}
		})
	}
}

// Images as mkfs.ext4 -d makes them, in the layouts it knows.
func TestMkfs(t *testing.T) {
	mkfs, err := exec.LookPath("mkfs.ext4")
	if err != nil {
		t.Skip("no mkfs.ext4")
	}
	src := t.TempDir()
	big := bytes.Repeat([]byte("0123456789abcdef"), 1<<16)
	if err := errors.Join(os.WriteFile(filepath.Join(src, "big"), big, 0o640), os.MkdirAll(filepath.Join(src, "a/b"), 0o755),
		os.WriteFile(filepath.Join(src, "a/b/c"), []byte("c"), 0o600)); err != nil {
		t.Fatal(err)
	}
	for _, opts := range []string{"", "-b 1024", "-b 2048 -I 128", "-b 1024 -O meta_bg,^resize_inode", "-O ^extents,^64bit", "-b 1024 -O ^extents,^64bit,^metadata_csum", "-O ^has_journal"} {
		t.Run(opts, func(t *testing.T) {
			img := filepath.Join(t.TempDir(), "img")
			if err := os.WriteFile(img, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Truncate(img, 40<<20); err != nil {
				t.Fatal(err)
			}
			args := append([]string{"-q", "-F", "-d", src}, strings.Fields(opts)...)
			if out, err := exec.Command(mkfs, append(args, img)...).CombinedOutput(); err != nil {
				t.Fatalf("%v: %s", err, out)
			}
			b, err := os.ReadFile(img)
			if err != nil {
				t.Fatal(err)
			}
			f := open(t, b)
			for p, want := range map[string][]byte{"big": big, "a/b/c": []byte("c")} {
				r, err := f.Open(p)
				if err != nil {
					t.Fatal(err)
				}
				if got, err := io.ReadAll(r); err != nil || !bytes.Equal(got, want) {
					t.Fatalf("%s: %d bytes, %v", p, len(got), err)
				}
			}
		})
	}
}

func TestNotAnImage(t *testing.T) {
	for _, b := range [][]byte{nil, make([]byte, 100), make([]byte, 1<<16)} {
		if _, err := Open(bytes.NewReader(b), int64(len(b))); err == nil {
			t.Errorf("opened %d zeros", len(b))
		}
	}
}

// Whatever a guest wrote on its disk, reading it ends, without a panic.
func FuzzImage(f *testing.F) {
	img := dirtyImage(f, "new")
	f.Add(uint32(1024+0x60), []byte{0xff}, uint32(5000), []byte{1})
	f.Add(uint32(4096+8), []byte{0, 0, 0, 0}, uint32(1024+0x28), []byte{0, 0, 0, 1})
	f.Fuzz(func(t *testing.T, at uint32, x []byte, at2 uint32, y []byte) {
		r := &patched{ReaderAt: bytes.NewReader(img), at: [2]int64{int64(at) % (1 << 20), int64(at2) % int64(len(img))}, with: [2][]byte{x, y}}
		fsys, err := Open(r, int64(len(img)))
		if err != nil {
			return
		}
		for _, p := range []string{"/", "/new/deep", "/bin", "loop", "many"} {
			_, _ = fsys.ReadDir(p, 1000)
		}
		if r, err := fsys.Open("etc/hostname"); err == nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(r, 1<<20))
		}
	})
}

type patched struct {
	io.ReaderAt
	at   [2]int64
	with [2][]byte
}

func (r *patched) ReadAt(p []byte, off int64) (int, error) {
	n, err := r.ReaderAt.ReadAt(p, off)
	for i, at := range r.at {
		for j, c := range r.with[i] {
			if k := at + int64(j) - off; k >= 0 && k < int64(n) {
				p[k] = c
			}
		}
	}
	return n, err
}
