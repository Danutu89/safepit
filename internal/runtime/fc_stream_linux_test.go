package runtime

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"unsafe"

	"golang.org/x/sys/unix"
)

// The memory of this process stands for that of a VMM: two regions, with pages that
// were written, only read, given back, and never touched.
func TestCaptureMemory(t *testing.T) {
	page := os.Getpagesize()
	const size = 8 * hugePage
	b, err := unix.Mmap(-1, 0, size+hugePage, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANONYMOUS)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Munmap(b)
	_ = unix.Madvise(b, unix.MADV_NOHUGEPAGE) // else one page brings its neighbours
	base := uint64(uintptr(unsafe.Pointer(&b[0])))
	const second = 5 * hugePage // in the file; in memory it is after a gap
	at := func(off int) []byte {
		if off >= second {
			off += hugePage
		}
		return b[off:]
	}
	want := make([]byte, size)
	write := func(off, n int) {
		for i := range n {
			at(off)[i], want[off+i] = byte(off/page+i+1), byte(off/page+i+1)
		}
	}
	write(0, 10)
	write(3*page, 3*page)
	write(hugePage-page, 2*page) // over the end of a huge page
	write(second-8, 8)           // the end of one region, the start of the other
	write(second, 8)
	write(size-1, 1)
	_ = at(9 * page)[0] // there, and zero
	write(20*page, 100)
	if err := unix.Madvise(at(20 * page)[:page], unix.MADV_DONTNEED); err != nil {
		t.Fatal(err)
	}
	clear(want[20*page : 21*page])
	regions := []uffdRegion{{Base: base, Size: second, Offset: 0}, {Base: base + second + hugePage, Size: size - second, Offset: second}}

	var need int64
	mem, err := captureMemory(t.Context(), os.Getpid(), regions, size, func(n int64) error { need = n; return nil })
	if err != nil {
		t.Fatal(err)
	}
	defer mem.Close()
	st, err := mem.Stat()
	if err != nil || st.Size() != size || !st.Mode().IsRegular() {
		t.Fatalf("the file: %v, %v", st, err)
	}
	got, err := io.ReadAll(io.NewSectionReader(mem, 0, size))
	if err != nil || !bytes.Equal(got, want) {
		t.Errorf("the memory differs, %v", err)
	}
	if pages := need / int64(page); pages < 9 || pages > 12 {
		t.Errorf("it says that %d pages are there", pages)
	}
	// What is zero takes nothing.
	var s unix.Stat_t
	if err := unix.Fstat(int(mem.Fd()), &s); err != nil || s.Blocks*512 > 12*int64(page) {
		t.Errorf("the copy takes %d bytes, %v", s.Blocks*512, err)
	}

	refused := errors.New("no room")
	if _, err := captureMemory(t.Context(), os.Getpid(), regions, size, func(int64) error { return refused }); !errors.Is(err, refused) {
		t.Errorf("without room: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := captureMemory(ctx, os.Getpid(), regions, size, func(int64) error { return nil }); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled: %v", err)
	}
	if _, err := captureMemory(t.Context(), 1<<30, regions, size, func(int64) error { return nil }); err == nil {
		t.Error("the memory of a process that is not there")
	}
}

func TestMemoryLeft(t *testing.T) {
	root := t.TempDir()
	write := func(dir, limit, used string) {
		d := filepath.Join(root, dir)
		if err := errors.Join(os.MkdirAll(d, 0o755), os.WriteFile(filepath.Join(d, "memory.max"), []byte(limit+"\n"), 0o644),
			os.WriteFile(filepath.Join(d, "memory.current"), []byte(used+"\n"), 0o644)); err != nil {
			t.Fatal(err)
		}
	}
	write("a", "1000", "400")
	write("a/b", "max", "300")
	write("a/b/c", "800", "300")
	write("free/x", "max", "5")
	write("over", "10", "12")
	for dir, want := range map[string]int64{"/a/b/c": 500, "/a/b": 600, "/free/x": -1, "/": -1, "/over": 0, "/none": -1} {
		if got := memoryLeft(root, dir); got != want {
			t.Errorf("%s: %d, want %d", dir, got, want)
		}
	}
}
