package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	goruntime "runtime"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// Guest memory of a restored VM.
//
// Firecracker can map the memory file itself, but then the guest takes one
// fault for every 4 KiB page it touches, and a fault leaves the VM: that costs
// microseconds on bare metal and over 100 µs where the host is a VM itself. So
// the node fills the memory before the guest runs and has the kernel put it in
// 2 MiB pages. Firecracker offers its memory for this over userfaultfd. Nothing
// is left to serve once the guest runs: the node can stop, and the guest cannot
// wait for a page that nobody brings.

const (
	hugePage = 2 << 20

	// Above this much memory in use, waiting for all of it costs more than the
	// faults on what the guest needs first.
	maxEagerMemory = 2 << 30

	// A huge page with less data than this stays small pages: it would cost each
	// sandbox 2 MiB for a few pages.
	minHugeData = hugePage / 8

	uffdioCopy       = 0xc028aa03 // _IOWR(0xAA, 0x03, struct uffdio_copy)
	uffdioUnregister = 0x8010aa01 // _IOR(0xAA, 0x01, struct uffdio_range)
	madvCollapse     = 25         // MADV_COLLAPSE, Linux 6.1
)

type uffdCopy struct {
	dst, src, len, mode uint64
	copied              int64
}

type uffdRange struct{ start, len uint64 }

// uffdRegion is a part of guest memory as Firecracker describes it.
type uffdRegion struct {
	Base   uint64 `json:"base_host_virt_addr"`
	Size   uint64 `json:"size"`
	Offset uint64 `json:"offset"`
}

// memChunk is a part of the memory file that has data, and where it goes in
// the VMM. It never crosses a huge page of the VMM.
type memChunk struct {
	off int64
	dst uint64
	len int

	huge bool // copied whole, for collapse
}

// canLoadMemory reports whether this host lets the node fill guest memory.
func canLoadMemory() bool {
	return unix.Access("/dev/userfaultfd", unix.R_OK|unix.W_OK) == nil
}

// eagerMemory reports whether a memory file is small enough to load at once.
func eagerMemory(f *os.File) bool {
	var st unix.Stat_t
	return unix.Fstat(int(f.Fd()), &st) == nil && st.Blocks*512 <= maxEagerMemory
}

// loadMemory waits for the VMM pid on ln and copies the memory file into the
// memory it offers.
func loadMemory(ctx context.Context, ln *net.UnixListener, mem *os.File, pid int) error {
	st, err := mem.Stat()
	if err != nil {
		return err
	}
	stop := context.AfterFunc(ctx, func() { ln.Close() })
	defer stop()
	conn, err := ln.AcceptUnix()
	if err != nil {
		return errors.Join(err, ctx.Err())
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(fcAPITimeout))
	uffd, regions, err := recvUffd(conn)
	if err != nil {
		return err
	}
	defer unix.Close(uffd)
	chunks, err := memChunks(mem, st.Size(), regions)
	if err != nil {
		return err
	}
	if err := copyChunks(ctx, uffd, mem, chunks); err != nil {
		return err
	}
	// The rest is zero, which is what the kernel gives without a handler.
	for _, r := range regions {
		if err := uffdIoctl(uffd, uffdioUnregister, unsafe.Pointer(&uffdRange{r.Base, r.Size})); err != nil {
			return fmt.Errorf("unregister guest memory: %w", err)
		}
	}
	collapse(pid, chunks)
	return nil
}

// recvUffd reads Firecracker's one message: the regions, and the userfaultfd.
func recvUffd(conn *net.UnixConn) (fd int, regions []uffdRegion, err error) {
	buf, oob := make([]byte, 16<<10), make([]byte, unix.CmsgSpace(4*4))
	n, oobn, _, _, err := conn.ReadMsgUnix(buf, oob)
	if err != nil {
		return -1, nil, fmt.Errorf("guest memory handshake: %w", err)
	}
	fd = -1
	msgs, _ := unix.ParseSocketControlMessage(oob[:oobn])
	for _, m := range msgs {
		fds, _ := unix.ParseUnixRights(&m)
		for _, got := range fds {
			unix.CloseOnExec(got)
			if fd < 0 {
				fd = got
			} else {
				unix.Close(got)
			}
		}
	}
	if fd < 0 {
		return -1, nil, errors.New("guest memory handshake: no file descriptor")
	}
	if err := json.Unmarshal(buf[:n], &regions); err != nil {
		unix.Close(fd)
		return -1, nil, fmt.Errorf("guest memory handshake: %w", err)
	}
	return fd, regions, nil
}

// memChunks lists what has data in the memory file.
func memChunks(mem *os.File, size int64, regions []uffdRegion) ([]memChunk, error) {
	if err := checkRegions(regions, size); err != nil {
		return nil, err
	}
	var chunks []memChunk
	for _, r := range regions {
		for off, end := int64(r.Offset), int64(r.Offset+r.Size); off < end; {
			data, err := unix.Seek(int(mem.Fd()), off, unix.SEEK_DATA)
			if errors.Is(err, unix.ENXIO) || err == nil && data >= end {
				break
			}
			if err != nil {
				return nil, fmt.Errorf("guest memory: %w", err)
			}
			// The whole huge page around it: a part of one stays small pages.
			dst := r.Base + uint64(data) - r.Offset
			from := max(r.Base, dst&^(hugePage-1))
			to := min(r.Base+r.Size, dst&^(hugePage-1)+hugePage)
			c := memChunk{off: int64(from - r.Base + r.Offset), dst: from, len: int(to - from)}
			chunks = append(chunks, c)
			off = c.off + int64(c.len)
		}
	}
	return chunks, nil
}

// checkRegions checks that the regions that a VMM offers are those of a memory
// file of this size.
func checkRegions(regions []uffdRegion, size int64) error {
	var total uint64
	page := uint64(os.Getpagesize())
	for _, r := range regions {
		if r.Size == 0 || (r.Base|r.Size|r.Offset)%page != 0 || r.Offset > uint64(size) || r.Size > uint64(size)-r.Offset || r.Base+r.Size < r.Base {
			return fmt.Errorf("guest memory: bad region %+v for %d bytes", r, size)
		}
		total += r.Size
	}
	if total != uint64(size) {
		return fmt.Errorf("guest memory: %d bytes in regions, %d in the file", total, size)
	}
	return nil
}

func copyChunks(ctx context.Context, uffd int, mem *os.File, chunks []memChunk) error {
	todo := make(chan *memChunk, len(chunks))
	for i := range chunks {
		todo <- &chunks[i]
	}
	close(todo)
	workers := min(4, goruntime.NumCPU(), len(chunks))
	errs := make([]error, workers)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// Read, not mapped: a VMM may still be able to cut the file short.
			buf, err := unix.Mmap(-1, 0, hugePage, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANONYMOUS)
			if err != nil {
				errs[i] = err
				return
			}
			defer unix.Munmap(buf)
			for c := range todo {
				if errs[i] = ctx.Err(); errs[i] != nil {
					return
				}
				b := buf[:c.len]
				if _, err := io.ReadFull(io.NewSectionReader(mem, c.off, int64(c.len)), b); err != nil {
					errs[i] = fmt.Errorf("guest memory file: %w", err)
					return
				}
				runs, data := dataRuns(b)
				if data >= minHugeData {
					c.huge = c.len == hugePage
					runs = []dataRun{{0, len(b)}}
				}
				for _, r := range runs {
					if errs[i] = uffdFill(uffd, c.dst+uint64(r.from), b[r.from:r.to]); errs[i] != nil {
						return
					}
				}
			}
		}()
	}
	wg.Wait()
	return errors.Join(errs...)
}

type dataRun struct{ from, to int }

// dataRuns lists the pages of b that are not all zero, neighbours together, and
// says how many bytes they are.
func dataRuns(b []byte) (runs []dataRun, data int) {
	page := os.Getpagesize()
	for from := 0; from < len(b); from += page {
		to := min(from+page, len(b))
		if allZero(b[from:to]) {
			continue
		}
		data += to - from
		if n := len(runs); n > 0 && runs[n-1].to == from {
			runs[n-1].to = to
		} else {
			runs = append(runs, dataRun{from, to})
		}
	}
	return runs, data
}

var zeroes [64 << 10]byte

func allZero(b []byte) bool {
	for len(b) > 0 {
		n := min(len(b), len(zeroes))
		if !bytes.Equal(b[:n], zeroes[:n]) {
			return false
		}
		b = b[n:]
	}
	return true
}

// uffdFill puts b at dst in the VMM. A thread that waits for one of these
// pages goes on.
func uffdFill(uffd int, dst uint64, b []byte) error {
	for len(b) > 0 {
		c := uffdCopy{dst: dst, src: uint64(uintptr(unsafe.Pointer(&b[0]))), len: uint64(len(b))}
		err := uffdIoctl(uffd, uffdioCopy, unsafe.Pointer(&c))
		goruntime.KeepAlive(b)
		if errors.Is(err, syscall.EEXIST) {
			return fmt.Errorf("fill guest memory: %w, at %#x", errForeignPage, dst)
		}
		if err != nil && !errors.Is(err, syscall.EAGAIN) {
			return fmt.Errorf("fill guest memory: %w", err)
		}
		// EAGAIN: only a part, or nothing yet (then copied is an errno).
		if c.copied > 0 {
			dst += uint64(c.copied)
			b = b[c.copied:]
		}
	}
	return nil
}

func uffdIoctl(fd int, req uintptr, arg unsafe.Pointer) error {
	for {
		_, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), req, uintptr(arg))
		switch errno {
		case 0:
			return nil
		case unix.EINTR:
		default:
			return errno
		}
	}
}

// collapse asks for huge pages under what was copied. Without them the guest
// runs the same, slower.
func collapse(pid int, chunks []memChunk) {
	pidfd, err := unix.PidfdOpen(pid, 0)
	if err != nil {
		return
	}
	defer unix.Close(pidfd)
	todo := make(chan memChunk, len(chunks))
	for _, c := range chunks {
		if c.huge {
			todo <- c
		}
	}
	close(todo)
	var wg sync.WaitGroup
	for range min(4, goruntime.NumCPU(), len(todo)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for c := range todo {
				iov := struct{ base, len uint64 }{c.dst, uint64(c.len)}
				unix.Syscall6(unix.SYS_PROCESS_MADVISE, uintptr(pidfd), uintptr(unsafe.Pointer(&iov)), 1, madvCollapse, 0, 0)
			}
		}()
	}
	wg.Wait()
}
