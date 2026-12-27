package snapshot

import (
	"bytes"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
)

// allocated is what path takes on disk; 0 on macOS, where the filesystem
// decides by itself which holes it keeps.
func allocated(t *testing.T, path string) int64 {
	t.Helper()
	if runtime.GOOS == "darwin" {
		return 0
	}
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return st.Sys().(*syscall.Stat_t).Blocks * 512
}

// A copy holds the same bytes and takes no room for the holes and zeros.
func TestCopySparse(t *testing.T) {
	const mib = 1 << 20
	random := func(n int) []byte {
		b := make([]byte, n)
		r := rand.New(rand.NewPCG(1, uint64(n)))
		for i := range b {
			b[i] = byte(r.Uint32()) | 1
		}
		return b
	}
	type piece struct {
		off  int64
		data []byte
	}
	for _, tc := range []struct {
		name   string
		size   int64
		pieces []piece
		most   int64 // bytes the copy may take on disk
	}{
		{"empty", 0, nil, 0},
		{"one byte", 1, []piece{{0, []byte{7}}}, 64 << 10},
		{"only a hole", 64 * mib, nil, 64 << 10},
		{"written zeros", 32 * mib, []piece{{0, make([]byte, 32*mib)}}, 64 << 10},
		{"pieces off every boundary", 64*mib + 123, []piece{
			{5, random(10)}, {mib - 3, random(9)}, {20*mib + 4095, random(3*mib + 7)}, {64*mib + 100, random(23)},
		}, 5 * mib},
		{"zeros between data", 4 * mib, []piece{{0, random(4096)}, {4096, make([]byte, 3*mib)}, {3*mib + 4096, random(5000)}}, mib},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			src, err := os.Create(filepath.Join(dir, "src"))
			if err != nil {
				t.Fatal(err)
			}
			defer src.Close()
			if err := src.Truncate(tc.size); err != nil {
				t.Fatal(err)
			}
			for _, p := range tc.pieces {
				if _, err := src.WriteAt(p.data, p.off); err != nil {
					t.Fatal(err)
				}
			}
			dst, err := os.Create(filepath.Join(dir, "dst"))
			if err != nil {
				t.Fatal(err)
			}
			if err := copySparse(dst, src, tc.size, nil); err != nil {
				t.Fatal(err)
			}
			if err := dst.Close(); err != nil {
				t.Fatal(err)
			}
			want, _ := os.ReadFile(src.Name())
			got, err := os.ReadFile(dst.Name())
			if err != nil || !bytes.Equal(got, want) {
				t.Fatalf("the copy differs (%d bytes for %d), err %v", len(got), len(want), err)
			}
			if n := allocated(t, dst.Name()); n > tc.most {
				t.Errorf("the copy takes %d bytes on disk, more than %d", n, tc.most)
			}
		})
	}
}

// A copy of base becomes a copy of src, whatever changed between them, and only
// the changed pages are written.
func TestCopyChanged(t *testing.T) {
	const size = 8<<20 + 777
	ones := func(n int, v byte) []byte { return bytes.Repeat([]byte{v}, n) }
	dir := t.TempDir()
	file := func(name string, write func(*os.File)) *os.File {
		f, err := os.Create(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { f.Close() })
		if err := f.Truncate(size); err != nil {
			t.Fatal(err)
		}
		write(f)
		return f
	}
	put := func(f *os.File, off int64, b []byte) {
		if _, err := f.WriteAt(b, off); err != nil {
			t.Fatal(err)
		}
	}
	template := func(f *os.File) {
		put(f, 0, ones(3<<20, 1))
		put(f, 6<<20, ones(1<<20, 2))
		put(f, size-100, ones(100, 3))
	}
	for name, change := range map[string]func(*os.File){
		"nothing":              func(*os.File) {},
		"one byte":             func(f *os.File) { put(f, 5000, []byte{9}) },
		"over a piece":         func(f *os.File) { put(f, 1<<20-10, ones(20, 9)) },
		"zeros over data":      func(f *os.File) { put(f, 1<<20, make([]byte, 1<<20)) },
		"data in a hole":       func(f *os.File) { put(f, 4<<20+5, ones(10000, 9)) },
		"the last byte":        func(f *os.File) { put(f, size-1, []byte{9}) },
		"a hole in the middle": func(f *os.File) { f.Truncate(1 << 20); f.Truncate(size) },
		// What a guest trims: base has data where src has a hole.
		"trimmed inside a piece": func(f *os.File) {
			f.Truncate(1<<20 + 12<<10)
			f.Truncate(size)
			put(f, 1<<20+40<<10, ones(2<<20-40<<10, 1))
			put(f, 6<<20, ones(1<<20, 2))
		},
		"trimmed, and written elsewhere": func(f *os.File) {
			f.Truncate(0)
			f.Truncate(size)
			put(f, 2<<20, ones(100<<10, 9))
			put(f, 5<<20, ones(100<<10, 9))
		},
		"all of it trimmed": func(f *os.File) { f.Truncate(0); f.Truncate(size) },
		"all of it":         func(f *os.File) { put(f, 0, ones(size, 9)) },
	} {
		t.Run(name, func(t *testing.T) {
			base, dst := file("base", template), file("dst", template)
			src := file("src", func(f *os.File) { template(f); change(f) })
			if err := CopyChanged(dst, src, base); err != nil {
				t.Fatal(err)
			}
			want, _ := os.ReadFile(src.Name())
			got, err := os.ReadFile(dst.Name())
			if err != nil || !bytes.Equal(got, want) {
				t.Errorf("the copy differs from its source: %v", err)
			}
			ro, err := os.Open(dst.Name())
			if err != nil {
				t.Fatal(err)
			}
			defer ro.Close()
			if err := CopyChanged(ro, src, src); err != nil {
				t.Errorf("wrote what is the same: %v", err)
			}
		})
	}
}

// Put stores a file as it would any reader, without giving its holes room.
func TestDiskPutFileKeepsHoles(t *testing.T) {
	d, err := NewDisk(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	src, err := os.Create(filepath.Join(t.TempDir(), "image"))
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	const size = 64 << 20
	if err := src.Truncate(size); err != nil {
		t.Fatal(err)
	}
	if _, err := src.WriteAt([]byte("kept"), 10<<20); err != nil {
		t.Fatal(err)
	}
	n, err := d.Put(t.Context(), "s/rootfs", src)
	if err != nil || n != size {
		t.Fatalf("Put = %d, %v", n, err)
	}
	p, _ := d.LocalPath("s/rootfs")
	want, _ := os.ReadFile(src.Name())
	if got, err := os.ReadFile(p); err != nil || !bytes.Equal(got, want) {
		t.Fatalf("the blob differs, err %v", err)
	}
	if n := allocated(t, p); n > 1<<20 {
		t.Errorf("the blob takes %d bytes on disk", n)
	}
}
