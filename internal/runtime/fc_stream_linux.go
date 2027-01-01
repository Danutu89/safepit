package runtime

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"golang.org/x/sys/unix"
)

const canCaptureMemory = true

// memRun is a stretch of guest memory that a VMM has: where, and its place in a
// memory file. It never crosses a huge page of the file.
type memRun struct {
	addr uint64
	off  int64
	len  int
}

// captureMemory copies the memory that the VMM pid has at regions to a file of size
// bytes in memory, with holes for what the guest never touched or gave back. Every
// page that the VMM does not have must be zero (ownsMemory), and its VM must stand
// still. room is asked before anything is copied, with how much it may be.
func captureMemory(ctx context.Context, pid int, regions []uffdRegion, size int64, room func(need int64) error) (*os.File, error) {
	type result struct {
		mem *os.File
		err error
	}
	done := make(chan result, 1)
	go func() {
		mem, err := captureNow(ctx, pid, regions, size, room)
		done <- result{mem, err}
	}()
	select {
	case r := <-done:
		return r.mem, r.err
	case <-ctx.Done():
		// A VMM that was broken into can have a read of its memory wait until it ends.
		go func() {
			if r := <-done; r.mem != nil {
				r.mem.Close()
			}
		}()
		return nil, ctx.Err()
	}
}

func captureNow(ctx context.Context, pid int, regions []uffdRegion, size int64, room func(need int64) error) (_ *os.File, err error) {
	// Both stay with the memory of this process when its PID goes to another.
	from, err := os.Open(fmt.Sprintf("/proc/%d/mem", pid))
	if err != nil {
		return nil, err
	}
	defer from.Close()
	pagemap, err := os.Open(fmt.Sprintf("/proc/%d/pagemap", pid))
	if err != nil {
		return nil, err
	}
	defer pagemap.Close()
	runs, need, err := pagesThere(ctx, pagemap, regions)
	if err != nil {
		return nil, err
	}
	if err := room(need); err != nil {
		return nil, err
	}
	fd, err := unix.MemfdCreate("guest-memory", unix.MFD_CLOEXEC)
	if err != nil {
		return nil, os.NewSyscallError("memfd_create", err)
	}
	out := os.NewFile(uintptr(fd), "guest-memory")
	defer func() {
		if err != nil {
			out.Close()
		}
	}()
	if err := out.Truncate(size); err != nil {
		return nil, err
	}
	var next atomic.Int64
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var wg sync.WaitGroup
	for range min(4, goruntime.NumCPU(), len(runs)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			buf := make([]byte, hugePage)
			for ctx.Err() == nil {
				i := next.Add(1) - 1
				if i >= int64(len(runs)) {
					return
				}
				r := runs[i]
				if err := copyRun(out, from, r, buf[:r.len]); err != nil {
					cancel(err)
					return
				}
			}
		}()
	}
	wg.Wait()
	if err := context.Cause(ctx); err != nil {
		return nil, err
	}
	return out, nil
}

func copyRun(out, from *os.File, r memRun, b []byte) error {
	if n, err := from.ReadAt(b, int64(r.addr)); n < len(b) {
		if err == nil || err == io.EOF { // the process ended
			err = io.ErrUnexpectedEOF
		}
		return fmt.Errorf("read the memory of the VMM at %#x: %w", r.off, err)
	}
	data, _ := dataRuns(b)
	for _, d := range data {
		if _, err := out.WriteAt(b[d.from:d.to], r.off+int64(d.from)); err != nil {
			return err
		}
	}
	return nil
}

// pagesThere lists the pages of regions that a process has in memory or in swap,
// neighbours together, and says how many bytes they are.
func pagesThere(ctx context.Context, pagemap *os.File, regions []uffdRegion) (runs []memRun, bytes int64, err error) {
	const present, swapped = 1 << 63, 1 << 62
	page := os.Getpagesize()
	entries := make([]byte, 512<<10)
	for _, r := range regions {
		if r.Base > math.MaxInt64-r.Size {
			return nil, 0, fmt.Errorf("bad region %+v", r)
		}
		for done := uint64(0); done < r.Size; {
			if err := ctx.Err(); err != nil {
				return nil, 0, err
			}
			b := entries[:min(uint64(len(entries)), (r.Size-done)/uint64(page)*8)]
			if n, err := pagemap.ReadAt(b, int64((r.Base+done)/uint64(page)*8)); n < len(b) {
				if err == nil || err == io.EOF {
					err = io.ErrUnexpectedEOF
				}
				return nil, 0, fmt.Errorf("which memory the VMM has: %w", err)
			}
			for at := 0; at < len(b); at += 8 {
				if binary.NativeEndian.Uint64(b[at:])&(present|swapped) == 0 {
					continue
				}
				past := done + uint64(at/8*page)
				addr, off := r.Base+past, int64(r.Offset+past)
				bytes += int64(page)
				if n := len(runs); n > 0 && runs[n-1].off+int64(runs[n-1].len) == off && runs[n-1].addr+uint64(runs[n-1].len) == addr && off%hugePage != 0 {
					runs[n-1].len += page
				} else {
					runs = append(runs, memRun{addr, off, page})
				}
			}
			done += uint64(len(b) / 8 * page)
		}
	}
	return runs, bytes, nil
}

// ownMemoryLeft is what the memory limits of this process's cgroup v2 leave it, or
// -1 without any.
func ownMemoryLeft() int64 {
	b, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return -1
	}
	for line := range strings.Lines(string(b)) {
		if dir, ok := strings.CutPrefix(strings.TrimSpace(line), "0::"); ok {
			return memoryLeft("/sys/fs/cgroup", dir)
		}
	}
	return -1
}

func memoryLeft(root, dir string) int64 {
	left := int64(-1)
	number := func(name string) (int64, error) {
		b, err := os.ReadFile(name)
		if err != nil {
			return 0, err
		}
		return strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
	}
	for dir = filepath.Clean("/" + dir); ; dir = filepath.Dir(dir) {
		// "max" is no number, and the root has no such file.
		limit, err := number(filepath.Join(root, dir, "memory.max"))
		used, uerr := number(filepath.Join(root, dir, "memory.current"))
		if errors.Join(err, uerr) == nil {
			if n := max(limit-used, 0); left < 0 || n < left {
				left = n
			}
		}
		if dir == "/" {
			return left
		}
	}
}
