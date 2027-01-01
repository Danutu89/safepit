package runtime

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"sync"
	"syscall"
	"time"

	"github.com/Danutu89/safepit/internal/snapshot"
)

// Memory that arrives while the guest runs.
//
// A sandbox that wakes on another node has its memory in the shared store.
// Instead of waiting for all of it, the guest runs once its disk is there, and
// the node brings the memory over userfaultfd: the blocks that the guest needed
// first the last time, then all the others, and before any of them a block that
// the guest waits for right now. A block that is in place is taken out of the
// userfaultfd, and once all are, the VM is like one that was filled before it
// ran (fcmem_linux.go).
//
// With our build of Firecracker the disk comes the same way (fc_arriving.go), and
// then the guest does not wait for that either.
//
// Until then the guest depends on this process and on the store:
//
//   - the snapshot must stay (Spec.OwnSnapshot, WaitMemory);
//   - the VM can't be left for the next process (Keep);
//   - its memory is not whole, so whoever writes it out waits (freeze);
//   - when a block can't be had for minutes, the VM is ended and the sandbox
//     is lost: a guest must never see zeros instead of its memory.

// pagedMemory is the memory of a VM in the store, as *snapshot.Paged.
type pagedMemory interface {
	Size() int64
	BlockSize() int64
	Blocks() []int64
	Read(ctx context.Context, i int64, put func(p []byte) error) error
	ReadAll(ctx context.Context, first []int64, have func(i int64) bool, put func(i int64, p []byte) error) error
}

// guestPager puts blocks in the memory of one VM.
type guestPager interface {
	// run returns when all of the memory is there, or can't be. needed are the
	// blocks that the guest waited for in its first seconds.
	run(ctx context.Context, first []int64) (needed []int64, err error)
	// untouched fails with errForeignPage if the VMM has a page of a block that
	// was not brought yet. For a guest that does not run.
	untouched() error
}

// errForeignPage is a page of guest memory that is there without the node having
// brought it, with something else than the guest had. Another process that reads
// the memory of a new VMM (/proc/PID/mem) makes such pages, of zeros, if it comes
// between the mmap and the userfaultfd. Seen on GitHub's runners in about one
// restore of 2,000. The node does not write over them: Firecracker may have read
// them meanwhile, or put the new generation ID there. It starts another VMM.
var errForeignPage = errors.New("a page that the node did not bring")

// errPager marks an error of userfaultfd, not of the store or of the VMM.
var errPager = errors.New("userfaultfd")

// hotTime is how long after its start what a guest waits for counts as needed
// first.
const hotTime = 10 * time.Second

// pagedRestore is what a restore needs for memory that arrives later.
type pagedRestore struct {
	mem   *snapshot.Paged
	first []int64
	// keepHot stores what the guest needed, for the next time.
	keepHot func(ctx context.Context, needed []int64) error
}

// paging is the memory of a VM on its way.
type paging struct {
	cancel context.CancelFunc
	whole  chan struct{} // closed when the memory is there, or never will be
	err    error         // valid once whole is closed
	ended  chan struct{} // closed when nothing of it runs any more
}

// stop ends the paging of a VM that goes, and waits for it.
func (p *paging) stop() {
	if p != nil {
		p.cancel()
		<-p.ended
	}
}

// pending reports whether some of the memory is still on its way.
func (p *paging) pending() bool { return p != nil && !closed(p.whole) }

// wait returns once all of the memory is there.
func (p *paging) wait(ctx context.Context) error {
	if p == nil {
		return nil
	}
	select {
	case <-p.whole:
		return p.err
	case <-ctx.Done():
		return fmt.Errorf("runtime/firecracker: its memory or disk is still on its way: %w", ctx.Err())
	}
}

// whole returns once all of the memory and of the disk is there, or as soon as one of
// them can't be.
func (in *fcInst) whole(ctx context.Context) error {
	first, then := in.paging, in.disk
	if first != nil && then != nil {
		select {
		case <-first.whole:
		case <-then.whole:
			first, then = then, first
		case <-ctx.Done():
		}
	}
	if err := first.wait(ctx); err != nil {
		return err
	}
	return then.wait(ctx)
}

// ownsMemory says that all of the guest's memory is the VMM's own: a page that
// it does not have is zero, not still in a file or in the store.
func (in *fcInst) ownsMemory() bool {
	if in.paging != nil {
		return !in.paging.pending() && in.paging.err == nil
	}
	return in.ownMemory
}

// MemoryLoader is implemented by runtimes whose guests may run before all of
// their memory, or of their disk, is there.
type MemoryLoader interface {
	// MemoryPending reports whether the sandbox still needs the snapshot it was
	// restored from.
	MemoryPending(id string) bool
	// WaitMemory returns once it does not, or with why it never will.
	WaitMemory(ctx context.Context, id string) error
}

// MemoryPending implements MemoryLoader.
func (f *Firecracker) MemoryPending(id string) bool {
	in, err := f.get(id)
	return err == nil && (in.paging.pending() || in.disk.pending())
}

// WaitMemory implements MemoryLoader.
func (f *Firecracker) WaitMemory(ctx context.Context, id string) error {
	in, err := f.get(id)
	if err != nil {
		return err
	}
	return in.whole(ctx)
}

// pagesMemory reports whether a guest may run before its memory is there: the
// kernel and Firecracker can do it, and it did not fail here before.
func (f *Firecracker) pagesMemory() bool {
	if f.noPaging.Load() {
		return false
	}
	return f.pageMemory != nil || f.StartVMM == nil && f.versionAtLeast(1, 17) && canPageMemory()
}

// loadPaged is loadSnapshot for memory in the store. The guest faults memory in
// while it starts, so it does that in its turn, as when the VMM maps the file.
func (f *Firecracker) loadPaged(ctx context.Context, in *fcInst, api *fcClient, p *pagedRestore, disk func() error, keep func(leave func())) (err error) {
	l := in.layout
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: l.hostPath("mem.sock"), Net: "unix"})
	if err != nil {
		return fmt.Errorf("runtime/firecracker: guest memory: %w", err)
	}
	defer ln.Close()
	if err := f.giveToVMM(l, in.id, "mem.sock"); err != nil {
		return fmt.Errorf("runtime/firecracker: guest memory: %w", err)
	}
	start, pid := f.pageMemory, 0
	if vmm, ok := in.proc.(*execProcess); ok {
		pid = vmm.pid()
	}
	if start == nil {
		start = startPager
	}
	leave, err := f.restores.load(ctx)
	if err != nil {
		return err
	}
	keep(leave)
	loadCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	loaded := make(chan error, 1)
	go func() {
		err := api.put(loadCtx, "/snapshot/load", fcSnapshotLoad{
			SnapshotPath:  l.vmmPath("snap.state"),
			MemBackend:    fcMemBackend{BackendType: "Uffd", BackendPath: l.vmmPath("mem.sock")},
			HugePages:     f.hugePages(int(p.mem.Size() >> 20)),
			VsockOverride: &fcVsock{UDSPath: l.vsockArg},
		})
		if err != nil {
			cancel()
		}
		loaded <- err
	}()
	pager, memErr := start(loadCtx, ln, p.mem, pid)
	if memErr != nil {
		cancel()
		if errors.Is(memErr, errPager) && ctx.Err() == nil {
			f.noPaging.Store(true)
			slog.WarnContext(ctx, "restored guests wait for all of their memory from now on", "err", memErr)
		}
		return errors.Join(<-loaded, fmt.Errorf("runtime/firecracker: guest memory: %w", memErr))
	}
	// The VMM may already need memory to load the rest.
	f.startPaging(ctx, in, pager, p)
	if err := <-loaded; err != nil {
		return err
	}
	leave()
	if err := disk(); err != nil {
		return err
	}
	if leave, err = f.restores.load(ctx); err != nil {
		return err
	}
	keep(leave)
	// The last moment when a wake that fails can be tried again.
	if err := pager.untouched(); err != nil {
		return fmt.Errorf("runtime/firecracker: guest memory: %w", err)
	}
	if closed(in.paging.whole) && in.paging.err != nil {
		return in.paging.err
	}
	in.mayRun = true
	return f.setVMState(ctx, api, "Resumed")
}

// startPaging runs a pager for as long as the VM needs it.
func (f *Firecracker) startPaging(ctx context.Context, in *fcInst, pager guestPager, p *pagedRestore) {
	ctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	pg := &paging{cancel: cancel, whole: make(chan struct{}), ended: make(chan struct{})}
	in.paging = pg
	p.mem.Persist()
	proc := in.proc // launch still writes in when the guest answers
	if vmm, ok := proc.(watchedVMM); ok {
		go func() {
			select {
			case <-vmm.exited():
				cancel()
			case <-pg.ended:
			}
		}()
	}
	go func() {
		defer close(pg.ended)
		defer cancel()
		started := time.Now()
		needed, err := pager.run(ctx, p.first)
		p.mem.Close()
		if err != nil {
			pg.err = fmt.Errorf("runtime/firecracker: guest memory: %w", err)
			// ESRCH: the VMM ended by itself, and Exited knows more.
			if ctx.Err() == nil && !errors.Is(err, syscall.ESRCH) {
				slog.ErrorContext(ctx, "sandbox lost: its memory can't be read from the snapshot store", "sandbox", in.id, "err", err)
				f.mu.Lock()
				in.lost = "its memory could not be read from the snapshot store"
				f.mu.Unlock()
				_ = proc.Kill()
			}
			close(pg.whole)
			return
		}
		close(pg.whole)
		slog.DebugContext(ctx, "guest memory complete", "sandbox", in.id, "ms", time.Since(started).Milliseconds(), "waited_for", len(needed))
		if p.keepHot != nil {
			ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			if err := p.keepHot(ctx, needed); err != nil && ctx.Err() == nil {
				slog.WarnContext(ctx, "the next wake will not know what memory comes first", "sandbox", in.id, "err", err)
			}
		}
	}()
}

// openPaged prepares a restore from blocks in the store: the memory, unless this
// node or its operator can't have it arrive later, and the disk. Each is nil
// when it has to be read as a whole blob.
func (f *Firecracker) openPaged(ctx context.Context, store snapshot.SnapshotStore, m *snapshot.Manifest) (mem *pagedRestore, disk *snapshot.Paged, err error) {
	po, ok := store.(snapshot.PagedOpener)
	if !ok {
		return nil, nil, nil
	}
	open := func(part string) (*snapshot.Paged, error) {
		p, err := po.OpenPaged(ctx, m.Part(part))
		if errors.Is(err, snapshot.ErrNotPaged) {
			return nil, nil
		}
		return p, err
	}
	var wg sync.WaitGroup
	var memErr, diskErr error
	var hot []int64
	var hotSize int64
	var paged *snapshot.Paged
	key := m.Part("mem")
	if po.LazyMemory() && f.pagesMemory() {
		wg.Add(2)
		go func() { defer wg.Done(); paged, memErr = open("mem") }()
		go func() { defer wg.Done(); hot, hotSize = snapshot.HotBlocks(ctx, store, key) }()
	}
	disk, diskErr = open("rootfs")
	wg.Wait()
	if paged != nil && paged.BlockSize()%int64(os.Getpagesize()) != 0 {
		paged.Close()
		paged = nil
	}
	if err := errors.Join(memErr, diskErr); err != nil {
		for _, p := range []*snapshot.Paged{paged, disk} {
			if p != nil {
				p.Close()
			}
		}
		return nil, nil, err
	}
	if paged != nil {
		size := paged.BlockSize()
		if hotSize != size {
			hot = nil
		}
		// More than half of the memory first is no order at all.
		limit := len(paged.Blocks())/2 + 1
		mem = &pagedRestore{mem: paged, first: hot, keepHot: func(ctx context.Context, needed []int64) error {
			return snapshot.PutHotBlocks(ctx, store, key, size, needed, hot, limit)
		}}
	}
	return mem, disk, nil
}

var _ MemoryLoader = (*Firecracker)(nil)
