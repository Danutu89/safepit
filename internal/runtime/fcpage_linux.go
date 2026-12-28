package runtime

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

const (
	uffdioAPI          = 0xc018aa3f // _IOWR(0xAA, 0x3F, struct uffdio_api)
	uffdNew            = 0xaa00     // USERFAULTFD_IOC_NEW
	uffdFeatureRemoved = 1 << 3     // UFFD_FEATURE_EVENT_REMOVE

	uffdEventFault  = 0x12
	uffdEventRemove = 0x15
	uffdMessage     = 32 // sizeof(struct uffd_msg)
)

// canPageMemory reports whether this kernel tells the node which memory a guest
// waits for, and which it gave back meanwhile.
var canPageMemory = sync.OnceValue(func() bool {
	dev, err := unix.Open("/dev/userfaultfd", unix.O_RDWR|unix.O_CLOEXEC, 0)
	if err != nil {
		return false
	}
	defer unix.Close(dev)
	fd, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(dev), uffdNew, unix.O_CLOEXEC|unix.O_NONBLOCK)
	if errno != 0 {
		return false
	}
	defer unix.Close(int(fd))
	return uffdAPI(int(fd)) == nil
})

func uffdAPI(fd int) error {
	api := struct{ api, features, ioctls uint64 }{api: 0xAA, features: uffdFeatureRemoved}
	return uffdIoctl(fd, uffdioAPI, unsafe.Pointer(&api))
}

// The states of a block.
const (
	blockMissing = iota
	blockArriving
	blockThere
)

// uffdPager is the pager of one VM.
type uffdPager struct {
	fd      int
	pid     int
	mem     pagedMemory
	regions []uffdRegion

	state []atomic.Uint32 // of each block; those without data are there from the start
	asked []atomic.Bool   // somebody waits for it, and it is being fetched

	// mu is held to read events and shared to copy. While an event about given
	// back memory is not read, the kernel refuses to copy, so a copy never puts
	// back what the guest gave away: it either comes before the memory goes, or
	// sees it in removed.
	mu      sync.RWMutex
	removed []uint64 // a bit for each page of the memory file

	filledMu sync.Mutex
	filled   map[uint64]int // bytes copied to each huge page of the VMM
}

// startPager waits for the VMM pid on ln and takes over the memory it offers.
func startPager(ctx context.Context, ln *net.UnixListener, mem pagedMemory, pid int) (guestPager, error) {
	stop := context.AfterFunc(ctx, func() { ln.Close() })
	defer stop()
	_ = ln.SetDeadline(time.Now().Add(fcAPITimeout))
	conn, err := ln.AcceptUnix()
	if err != nil {
		return nil, errors.Join(err, ctx.Err())
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(fcAPITimeout))
	fd, regions, err := recvUffd(conn)
	if err != nil {
		return nil, err
	}
	// A page that is there already came before the userfaultfd: from here on,
	// whoever reads the memory waits for the pager.
	p, err := newUffdPager(fd, pid, mem, regions)
	if err != nil {
		unix.Close(fd)
		return nil, err
	}
	return p, nil
}

func newUffdPager(fd, pid int, mem pagedMemory, regions []uffdRegion) (*uffdPager, error) {
	if err := checkRegions(regions, mem.Size()); err != nil {
		return nil, err
	}
	if err := unix.SetNonblock(fd, true); err != nil {
		return nil, fmt.Errorf("%w: %w", errPager, err)
	}
	bs := mem.BlockSize()
	n := int((mem.Size() + bs - 1) / bs)
	p := &uffdPager{fd: fd, pid: pid, mem: mem, regions: regions, state: make([]atomic.Uint32, n), asked: make([]atomic.Bool, n),
		removed: make([]uint64, mem.Size()/int64(os.Getpagesize())/64+1), filled: map[uint64]int{}}
	// What has no data is zero, which is what the kernel gives without a
	// handler. Neighbours go together: each call may split a mapping.
	next := int64(0)
	for _, i := range append(mem.Blocks(), int64(n)) {
		for j := next; j < i; j++ {
			p.state[j].Store(blockThere)
		}
		if i > next {
			if err := p.release(next*bs, min(i*bs, mem.Size())-next*bs); err != nil {
				return nil, fmt.Errorf("%w: %w", errPager, err)
			}
		}
		next = i + 1
	}
	return p, p.untouched()
}

// hostRange is where a part of the memory file is in the VMM.
type hostRange struct {
	addr uint64
	off  int64
	len  int64
}

// where finds a stretch of the memory file in the VMM.
func (p *uffdPager) where(off, n int64) []hostRange {
	var out []hostRange
	for _, r := range p.regions {
		from, to := max(off, int64(r.Offset)), min(off+n, int64(r.Offset+r.Size))
		if from < to {
			out = append(out, hostRange{addr: r.Base + uint64(from) - r.Offset, off: from, len: to - from})
		}
	}
	return out
}

// release gives a stretch back to the kernel. Whoever waits for it goes on.
func (p *uffdPager) release(off, n int64) error {
	for _, h := range p.where(off, n) {
		if err := uffdIoctl(p.fd, uffdioUnregister, unsafe.Pointer(&uffdRange{h.addr, uint64(h.len)})); err != nil {
			return fmt.Errorf("unregister guest memory: %w", err)
		}
	}
	return nil
}

// run implements guestPager.
func (p *uffdPager) run(ctx context.Context, first []int64) (needed []int64, err error) {
	defer unix.Close(p.fd)
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var wake [2]int
	if err := unix.Pipe2(wake[:], unix.O_CLOEXEC|unix.O_NONBLOCK); err != nil {
		return nil, fmt.Errorf("%w: %w", errPager, err)
	}
	defer unix.Close(wake[0])

	var fetches sync.WaitGroup // of blocks that the guest waits for
	started := time.Now()
	fault := func(i int64) {
		if p.state[i].Load() != blockMissing || p.asked[i].Swap(true) {
			return
		}
		if time.Since(started) < hotTime {
			needed = append(needed, i)
		}
		fetches.Add(1)
		go func() {
			defer fetches.Done()
			if err := p.mem.Read(ctx, i, func(b []byte) error { return p.install(ctx, i, b) }); err != nil {
				cancel(err)
			}
		}()
	}
	events := make(chan struct{})
	go func() {
		defer close(events)
		if err := p.events(wake[0], fault); err != nil {
			cancel(err)
		}
	}()
	err = p.mem.ReadAll(ctx, first, func(i int64) bool {
		return i < 0 || i >= int64(len(p.state)) || p.asked[i].Load() || p.state[i].Load() != blockMissing
	}, func(i int64, b []byte) error { return p.install(ctx, i, b) })
	if err != nil {
		cancel(err)
	} else {
		// What ReadAll left to somebody else may still be on its way: until
		// everything is there the guest can ask for more.
		err = p.settle(ctx)
	}
	// A guest that gives memory back just now may have looked before the last
	// block was released, and waits until its event is read.
	if err == nil {
		time.Sleep(20 * time.Millisecond)
	}
	unix.Close(wake[1])
	<-events
	fetches.Wait()
	if cause := context.Cause(ctx); cause != nil {
		return needed, cause
	}
	if err != nil {
		return needed, err
	}
	p.collapse()
	return needed, nil
}

// settle waits until every block is there.
func (p *uffdPager) settle(ctx context.Context) error {
	for i := range p.state {
		for p.state[i].Load() != blockThere {
			select {
			case <-ctx.Done():
				return context.Cause(ctx)
			case <-time.After(time.Millisecond):
			}
		}
	}
	return nil
}

// events reads what the kernel tells about the memory until stop is closed on
// its other end.
func (p *uffdPager) events(stop int, fault func(i int64)) error {
	buf := make([]byte, 64*uffdMessage)
	var faults []int64
	for {
		fds := []unix.PollFd{{Fd: int32(p.fd), Events: unix.POLLIN}, {Fd: int32(stop), Events: unix.POLLIN}}
		if _, err := unix.Poll(fds, -1); err != nil && !errors.Is(err, unix.EINTR) {
			return fmt.Errorf("%w: poll: %w", errPager, err)
		}
		if fds[0].Revents&(unix.POLLERR|unix.POLLNVAL) != 0 {
			return fmt.Errorf("%w: poll: events %#x", errPager, fds[0].Revents)
		}
		faults = faults[:0]
		p.mu.Lock()
		n, err := unix.Read(p.fd, buf)
		for at := 0; err == nil && at+uffdMessage <= n; at += uffdMessage {
			m := buf[at : at+uffdMessage]
			a, b := binary.NativeEndian.Uint64(m[8:]), binary.NativeEndian.Uint64(m[16:])
			switch m[0] {
			case uffdEventFault: // flags, address
				if off, ok := p.offset(b); ok {
					faults = append(faults, off/p.mem.BlockSize())
				}
			case uffdEventRemove: // start, end
				p.remove(a, b)
			}
		}
		p.mu.Unlock()
		if err != nil && !errors.Is(err, unix.EAGAIN) && !errors.Is(err, unix.EINTR) {
			return fmt.Errorf("%w: read: %w", errPager, err)
		}
		for _, i := range faults {
			fault(i)
		}
		if err != nil && fds[1].Revents != 0 {
			return nil
		}
	}
}

// offset is where an address of the VMM is in the memory file.
func (p *uffdPager) offset(addr uint64) (int64, bool) {
	for _, r := range p.regions {
		if addr >= r.Base && addr-r.Base < r.Size {
			return int64(addr - r.Base + r.Offset), true
		}
	}
	return 0, false
}

// remove notes that the guest gave memory back: it is zero from now on. Caller
// holds p.mu.
func (p *uffdPager) remove(start, end uint64) {
	page := uint64(os.Getpagesize())
	for _, r := range p.regions {
		from, to := max(start, r.Base), min(end, r.Base+r.Size)
		for a := from; a < to; a += page {
			n := (a - r.Base + r.Offset) / page
			p.removed[n/64] |= 1 << (n % 64)
		}
	}
}

func (p *uffdPager) isRemoved(off int64) bool {
	n := off / int64(os.Getpagesize())
	return p.removed[n/64]&(1<<(n%64)) != 0
}

// install puts block i where the guest has it, unless it is there.
func (p *uffdPager) install(ctx context.Context, i int64, b []byte) error {
	if !p.state[i].CompareAndSwap(blockMissing, blockArriving) {
		return nil
	}
	start := i * p.mem.BlockSize()
	for _, h := range p.where(start, int64(len(b))) {
		part := b[h.off-start:][:h.len]
		runs, _ := dataRuns(part)
		for _, r := range runs {
			if err := p.copy(ctx, h.addr+uint64(r.from), h.off+int64(r.from), part[r.from:r.to]); err != nil {
				return err
			}
			p.count(h.addr+uint64(r.from), r.to-r.from)
		}
	}
	if err := p.release(start, int64(len(b))); err != nil {
		return err
	}
	p.state[i].Store(blockThere)
	return nil
}

// copy puts b at dst in the VMM, off in the memory file, except the pages that
// the guest gave back.
func (p *uffdPager) copy(ctx context.Context, dst uint64, off int64, b []byte) error {
	page := os.Getpagesize()
	for len(b) > 0 {
		if err := ctx.Err(); err != nil {
			return context.Cause(ctx)
		}
		done, err := func() (int, error) {
			p.mu.RLock()
			defer p.mu.RUnlock()
			if p.isRemoved(off) {
				return page, nil
			}
			n := page
			for n < len(b) && !p.isRemoved(off+int64(n)) {
				n += page
			}
			n = min(n, len(b))
			c := uffdCopy{dst: dst, src: uint64(uintptr(unsafe.Pointer(&b[0]))), len: uint64(n)}
			err := uffdIoctl(p.fd, uffdioCopy, unsafe.Pointer(&c))
			if err == nil || c.copied > 0 {
				return int(c.copied), nil
			}
			if errors.Is(err, syscall.EEXIST) {
				// Nobody else brings pages, and what the guest gave back is in
				// removed. So whatever this is, the guest may have read it.
				same, err := p.same(dst, b[:min(page, len(b))])
				if err == nil && !same {
					err = fmt.Errorf("%w, at %#x", errForeignPage, off)
				}
				return page, err
			}
			return 0, err
		}()
		switch {
		case errors.Is(err, syscall.EAGAIN):
			// An event waits to be read, for which p.mu has to be free.
			time.Sleep(20 * time.Microsecond)
		case err != nil:
			return fmt.Errorf("fill guest memory: %w", err)
		}
		done = min(done, len(b))
		dst, off, b = dst+uint64(done), off+int64(done), b[done:]
	}
	return nil
}

// count notes how much data the huge pages of the VMM got.
func (p *uffdPager) count(addr uint64, n int) {
	p.filledMu.Lock()
	defer p.filledMu.Unlock()
	for n > 0 {
		huge := addr &^ (hugePage - 1)
		here := min(n, int(huge+hugePage-addr))
		p.filled[huge] += here
		addr, n = addr+uint64(here), n-here
	}
}

// collapse asks for huge pages under what has much data, as loadMemory does.
func (p *uffdPager) collapse() {
	var chunks []memChunk
	for addr, n := range p.filled {
		if n < minHugeData {
			continue
		}
		for _, r := range p.regions {
			if addr >= r.Base && addr+hugePage <= r.Base+r.Size {
				chunks = append(chunks, memChunk{dst: addr, len: hugePage, huge: true})
			}
		}
	}
	slices.SortFunc(chunks, func(a, b memChunk) int { return int(int64(a.dst - b.dst)) })
	collapse(p.pid, chunks)
}

// same reports whether the VMM has b at addr. Caller holds p.mu, so the page
// can't go away meanwhile: that would leave this process waiting for itself.
func (p *uffdPager) same(addr uint64, b []byte) (bool, error) {
	got := make([]byte, len(b))
	to := unix.Iovec{Base: &got[0]}
	to.SetLen(len(got))
	n, err := unix.ProcessVMReadv(p.pid, []unix.Iovec{to}, []unix.RemoteIovec{{Base: uintptr(addr), Len: len(b)}}, 0)
	if err != nil {
		return false, fmt.Errorf("read a page that is there: %w", err)
	}
	return n == len(b) && bytes.Equal(got, b), nil
}

// untouched implements guestPager.
func (p *uffdPager) untouched() error {
	f, err := os.Open(fmt.Sprintf("/proc/%d/pagemap", p.pid))
	if err != nil {
		return nil // copy still looks at each page that it finds
	}
	defer f.Close()
	page, bs := int64(os.Getpagesize()), p.mem.BlockSize()
	entries := make([]byte, bs/page*8)
	for i := range p.state {
		if p.state[i].Load() != blockMissing {
			continue
		}
		start := int64(i) * bs
		for _, h := range p.where(start, min(bs, p.mem.Size()-start)) {
			b := entries[:h.len/page*8]
			if _, err := f.ReadAt(b, int64(h.addr)/page*8); err != nil {
				return nil
			}
			for at := 0; at < len(b); at += 8 {
				const present, swapped = 1 << 63, 1 << 62
				// Only then the state: a block on its way now may have been
				// missing when the loop came to it.
				if binary.NativeEndian.Uint64(b[at:])&(present|swapped) != 0 && p.state[i].Load() == blockMissing {
					return fmt.Errorf("%w, at %#x", errForeignPage, h.off+int64(at)/8*page)
				}
			}
		}
	}
	return nil
}
