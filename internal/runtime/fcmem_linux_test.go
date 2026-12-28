package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// memFile makes a sparse memory file with data at the given offsets.
func memFile(t *testing.T, size int64, data map[int64][]byte) *os.File {
	t.Helper()
	f, err := os.Create(filepath.Join(t.TempDir(), "mem"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	if err := f.Truncate(size); err != nil {
		t.Fatal(err)
	}
	for off, b := range data {
		if _, err := f.WriteAt(b, off); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

func TestMemChunks(t *testing.T) {
	const base = 100 * hugePage
	x := []byte("x")
	f := memFile(t, 8*hugePage, map[int64][]byte{hugePage + 5: x, 2*hugePage - 1: x, 6 * hugePage: x})
	got, err := memChunks(f, 8*hugePage, []uffdRegion{{Base: base, Size: 8 * hugePage}})
	if err != nil {
		t.Fatal(err)
	}
	want := []memChunk{{off: hugePage, dst: base + hugePage, len: hugePage}, {off: 6 * hugePage, dst: base + 6*hugePage, len: hugePage}}
	if len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Errorf("chunks %+v, want %+v", got, want)
	}

	// Two regions, the second not aligned to a huge page in the VMM: a chunk
	// stays inside its region and its huge page.
	regions := []uffdRegion{
		{Base: base, Size: 3 * hugePage},
		{Base: 2*base + 4096, Size: 5 * hugePage, Offset: 3 * hugePage},
	}
	got, err = memChunks(f, 8*hugePage, regions)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range got {
		r := regions[0]
		if c.off >= 3*hugePage {
			r = regions[1]
		}
		if c.dst < r.Base || c.dst+uint64(c.len) > r.Base+r.Size || c.dst-r.Base != uint64(c.off)-r.Offset {
			t.Errorf("%+v is not in %+v", c, r)
		}
		if c.dst/hugePage != (c.dst+uint64(c.len)-1)/hugePage {
			t.Errorf("%+v crosses a huge page", c)
		}
	}

	for name, rs := range map[string][]uffdRegion{
		"none":       nil,
		"short":      {{Base: base, Size: 7 * hugePage}},
		"beyond":     {{Base: base, Size: 9 * hugePage}},
		"offset":     {{Base: base, Size: 8 * hugePage, Offset: 1 << 62}},
		"overflow":   {{Base: base, Size: ^uint64(0) &^ 4095, Offset: 4096}},
		"empty":      {{Base: base}, {Base: base, Size: 8 * hugePage}},
		"misaligned": {{Base: base + 1, Size: 8 * hugePage}},
	} {
		if got, err := memChunks(f, 8*hugePage, rs); err == nil {
			t.Errorf("%s: accepted, %d chunks", name, len(got))
		}
	}
}

// offer plays the VMM's side of the handshake.
func offer(t *testing.T, sock string, msg []byte, fds ...int) {
	t.Helper()
	c, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: sock, Net: "unix"})
	if err != nil {
		t.Error(err)
		return
	}
	defer c.Close()
	var oob []byte
	if len(fds) > 0 {
		oob = unix.UnixRights(fds...)
	}
	if _, _, err := c.WriteMsgUnix(msg, oob, nil); err != nil {
		t.Error(err)
	}
}

func memSocket(t *testing.T) (*net.UnixListener, string) {
	t.Helper()
	sock := filepath.Join(shortTempDir(t, "spmem"), "s")
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: sock, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	return ln, sock
}

func TestLoadMemoryRefusesABadHandshake(t *testing.T) {
	f := memFile(t, hugePage, nil)
	null, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer null.Close()
	good, _ := json.Marshal([]uffdRegion{{Base: hugePage, Size: hugePage}})
	for name, tc := range map[string]struct {
		msg  []byte
		fds  []int
		want string
	}{
		"no fd":       {good, nil, "no file descriptor"},
		"not json":    {[]byte("hello"), []int{int(null.Fd())}, "handshake"},
		"wrong size":  {[]byte(`[]`), []int{int(null.Fd())}, "regions"},
		"not an uffd": {good, []int{int(null.Fd()), int(null.Fd())}, "guest memory"},
	} {
		ln, sock := memSocket(t)
		go offer(t, sock, tc.msg, tc.fds...)
		if err := loadMemory(t.Context(), ln, f, os.Getpid()); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// A VMM that dies before it connects must not leave the restore waiting.
func TestLoadMemoryStopsWithItsContext(t *testing.T) {
	ln, _ := memSocket(t)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if err := loadMemory(ctx, ln, memFile(t, hugePage, nil), os.Getpid()); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("got %v", err)
	}
}

// The real thing, with this process as the VMM: what the file has arrives
// where it belongs, the rest is zero and nothing waits for a handler.
func TestLoadMemory(t *testing.T) {
	const size = 6 * hugePage
	fd, _, errno := unix.Syscall(unix.SYS_USERFAULTFD, unix.O_CLOEXEC, 0, 0)
	if errno != 0 {
		t.Skipf("userfaultfd: %v (needs root)", errno)
	}
	defer unix.Close(int(fd))
	guest, err := unix.Mmap(-1, 0, size, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANONYMOUS)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Munmap(guest)
	base := uint64(uintptr(unsafe.Pointer(&guest[0])))
	// Firecracker asks for UFFD_FEATURE_EVENT_REMOVE: memory that is given back
	// (balloon.go) waits for whoever has the userfaultfd, if it is registered.
	api := struct{ api, features, ioctls uint64 }{api: 0xAA, features: 1 << 3}
	if err := uffdIoctl(int(fd), 0xc018aa3f, unsafe.Pointer(&api)); err != nil {
		t.Fatal(err)
	}
	reg := struct{ start, len, mode, ioctls uint64 }{base, size, 1, 0}
	if err := uffdIoctl(int(fd), 0xc020aa00, unsafe.Pointer(&reg)); err != nil {
		t.Fatal(err)
	}

	a, b := bytes.Repeat([]byte("a"), hugePage), []byte("the end")
	f := memFile(t, size, map[int64][]byte{hugePage + 4096: a, size - int64(len(b)): b, 4 * hugePage: make([]byte, 8192)})
	ln, sock := memSocket(t)
	msg, _ := json.Marshal([]uffdRegion{
		{Base: base, Size: 2 * hugePage}, {Base: base + 2*hugePage, Size: 4 * hugePage, Offset: 2 * hugePage},
	})
	go offer(t, sock, msg, int(fd))
	if err := loadMemory(t.Context(), ln, f, os.Getpid()); err != nil {
		t.Fatal(err)
	}
	want := make([]byte, size)
	copy(want[hugePage+4096:], a)
	copy(want[size-len(b):], b)
	if !bytes.Equal(guest, want) {
		t.Error("the memory is not what the file has")
	}

	// Nobody answers on the userfaultfd any more. A page that goes back to the
	// host, as Firecracker does it, and is used again must not wait for that.
	done := make(chan error, 1)
	go func() {
		err := unix.Madvise(guest[2*hugePage:4*hugePage], unix.MADV_DONTNEED)
		clear(want[2*hugePage : 4*hugePage])
		if err == nil && !bytes.Equal(guest, want) {
			err = errors.New("memory that was given back is not zero, or other memory changed")
		}
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("giving memory back waits for the userfaultfd")
	}
}

// A page that something else put there before the node is not written over, and
// not taken for the one of the snapshot.
func TestLoadMemoryForeignPage(t *testing.T) {
	const size = 2 * hugePage
	fd, _, errno := unix.Syscall(unix.SYS_USERFAULTFD, unix.O_CLOEXEC, 0, 0)
	if errno != 0 {
		t.Skipf("userfaultfd: %v (needs root)", errno)
	}
	defer unix.Close(int(fd))
	guest, err := unix.Mmap(-1, 0, size, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANONYMOUS)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Munmap(guest)
	base := uint64(uintptr(unsafe.Pointer(&guest[0])))
	// As a process that reads the memory of this one.
	page := make([]byte, 4096)
	from, to := unix.Iovec{Base: &page[0]}, unix.RemoteIovec{Base: uintptr(base), Len: len(page)}
	from.SetLen(len(page))
	if _, err := unix.ProcessVMReadv(os.Getpid(), []unix.Iovec{from}, []unix.RemoteIovec{to}, 0); err != nil {
		t.Fatal(err)
	}
	api := struct{ api, features, ioctls uint64 }{api: 0xAA, features: 1 << 3}
	if err := uffdIoctl(int(fd), 0xc018aa3f, unsafe.Pointer(&api)); err != nil {
		t.Fatal(err)
	}
	reg := struct{ start, len, mode, ioctls uint64 }{base, size, 1, 0}
	if err := uffdIoctl(int(fd), 0xc020aa00, unsafe.Pointer(&reg)); err != nil {
		t.Fatal(err)
	}
	f := memFile(t, size, map[int64][]byte{0: bytes.Repeat([]byte("a"), size)})
	ln, sock := memSocket(t)
	msg, _ := json.Marshal([]uffdRegion{{Base: base, Size: size}})
	go offer(t, sock, msg, int(fd))
	if err := loadMemory(t.Context(), ln, f, os.Getpid()); !errors.Is(err, errForeignPage) {
		t.Fatalf("got %v", err)
	}
	if !allZero(guest[:4096]) {
		t.Error("the page was written over")
	}
}
