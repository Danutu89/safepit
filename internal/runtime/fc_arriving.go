package runtime

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/Danutu89/safepit/internal/snapshot"
)

// A root disk that arrives while the guest runs.
//
// A sandbox that wakes on another node has its disk in the shared store, as its
// memory (fcpage.go). Our build of Firecracker lets the guest run before all of it
// is there: beside the file of a drive it looks for a table, <file>.arriving, with
// the state of each piece, and a request of the guest waits for the pieces that it
// touches. The format is in docs/api_requests/block-arriving.md there: 32-bit words
// in the byte order of the machine, first the size of a piece, then a state for each.
//
// The node fills the pieces, first those that a request waits for, and removes the
// table once all are there. Until then the sandbox depends on this process and on
// the store in the same ways as with its memory, and a piece that can't be had ends
// it: else its file system would go on with an I/O error of a disk that is fine.
//
// The VMM can write the table, so nothing in it is trusted: what is there is only
// known from arrival.state, and the table is read and written, never mapped, as a
// VMM that cuts a mapped file short would end the node with a SIGBUS.

const arrivingSuffix = ".arriving"

const (
	pieceMissing uint32 = iota
	piecePresent
	pieceFailed
	pieceWanted // missing, and a request of the guest waits for it
)

const (
	// arrivalPoll is between two looks at what the guest waits for. Firecracker
	// looks for the answer every 2 ms.
	arrivalPoll = 2 * time.Millisecond
	// arrivalLimit is how long the guest may wait for one piece. After 60 s
	// Firecracker gives the guest an I/O error.
	arrivalLimit = 55 * time.Second
)

// arrivingTable is the file that Firecracker reads. A piece is written to the disk
// before its state is.
type arrivingTable struct{ file *os.File }

// newArrivingTable makes the table of a file of size bytes. Every piece is there but
// those in missing.
func newArrivingTable(path string, size, piece int64, missing []int64) (*arrivingTable, error) {
	if piece <= 0 || piece > math.MaxUint32 || size <= 0 {
		return nil, fmt.Errorf("no table for %d bytes in pieces of %d", size, piece)
	}
	n := (size + piece - 1) / piece
	b := make([]byte, 4*(n+1))
	binary.NativeEndian.PutUint32(b, uint32(piece))
	for i := int64(1); i <= n; i++ {
		binary.NativeEndian.PutUint32(b[4*i:], piecePresent)
	}
	for _, i := range missing {
		if i < 0 || i >= n {
			return nil, fmt.Errorf("piece %d of %d", i, n)
		}
		binary.NativeEndian.PutUint32(b[4*(i+1):], pieceMissing)
	}
	fh, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if _, err := fh.Write(b); err != nil {
		fh.Close()
		return nil, err
	}
	return &arrivingTable{fh}, nil
}

func (t *arrivingTable) set(i int64, state uint32) error {
	var b [4]byte
	binary.NativeEndian.PutUint32(b[:], state)
	_, err := t.file.WriteAt(b[:], 4*(i+1))
	return err
}

// read fills b with the states from the first piece on, 4 bytes each.
func (t *arrivingTable) read(b []byte) error {
	_, err := t.file.ReadAt(b, 4)
	return err
}

// arrival fills a disk whose guest may already run. Its paging says when it is whole.
type arrival struct {
	*paging
	from  pagedMemory
	disk  *os.File
	table *arrivingTable
	path  string // of the table
	// state is what the node knows of each piece: blockMissing, blockArriving or
	// blockThere.
	state []atomic.Uint32
	limit time.Duration // arrivalLimit, except in tests
}

// startArrival makes a file of a sandbox whose VMM has not started, with its table,
// and begins to fill it. It closes disk at the end, unless it returns an error.
func (f *Firecracker) startArrival(ctx context.Context, l fcLayout, id, name string, disk *snapshot.Paged) (*arrival, error) {
	disk.Persist() // the guest may depend on it before the first read fails
	return f.arrive(ctx, l, id, name, disk, disk.Close)
}

func (f *Firecracker) arrive(ctx context.Context, l fcLayout, id, name string, from pagedMemory, release func()) (_ *arrival, err error) {
	a := &arrival{from: from, path: l.hostPath(name + arrivingSuffix), limit: arrivalLimit}
	if a.disk, err = f.newSized(l, id, name, from.Size()); err != nil {
		return nil, err
	}
	blocks := from.Blocks()
	if a.table, err = newArrivingTable(a.path, from.Size(), from.BlockSize(), blocks); err == nil {
		err = f.giveToVMM(l, id, name+arrivingSuffix)
	}
	if err != nil {
		a.close()
		return nil, err
	}
	a.state = make([]atomic.Uint32, (from.Size()+from.BlockSize()-1)/from.BlockSize())
	for i := range a.state {
		a.state[i].Store(blockThere)
	}
	for _, i := range blocks {
		a.state[i].Store(blockMissing)
	}
	ctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	a.paging = &paging{cancel: cancel, whole: make(chan struct{}), ended: make(chan struct{})}
	go func() {
		defer close(a.ended)
		defer cancel()
		err := a.run(ctx)
		release()
		if err = errors.Join(err, a.close()); err == nil {
			// Whoever opens the disk from here on finds a whole file.
			err = os.Remove(a.path)
		}
		if err != nil {
			a.err = fmt.Errorf("runtime/firecracker: root disk: %w", err)
		}
		close(a.whole)
	}()
	return a, nil
}

func (a *arrival) close() error {
	err := a.disk.Close()
	if a.table != nil {
		err = errors.Join(err, a.table.file.Close())
	}
	return err
}

// run returns when every piece is there, or one can't be.
func (a *arrival) run(ctx context.Context) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	put := func(i int64, b []byte) error { return a.install(i, b) }
	var wanted sync.WaitGroup
	watched := make(chan struct{})
	stop := make(chan struct{})
	go func() {
		defer close(watched)
		if err := a.watch(stop, func(i int64) {
			wanted.Add(1)
			go func() {
				defer wanted.Done()
				if err := a.from.Read(ctx, i, func(b []byte) error { return put(i, b) }); err != nil {
					cancel(err)
				}
			}()
		}); err != nil {
			cancel(err)
		}
	}()
	err := a.from.ReadAll(ctx, nil, func(i int64) bool { return a.state[i].Load() != blockMissing }, put)
	if err != nil {
		cancel(err)
	}
	// What ReadAll left to a request may still be on its way, and is watched too.
	for i := 0; i < len(a.state) && ctx.Err() == nil; {
		if a.state[i].Load() == blockThere {
			i++
			continue
		}
		select {
		case <-ctx.Done():
		case <-time.After(arrivalPoll):
		}
	}
	close(stop)
	<-watched
	wanted.Wait()
	return context.Cause(ctx)
}

// install writes a piece, unless somebody else did.
func (a *arrival) install(i int64, b []byte) error {
	if !a.state[i].CompareAndSwap(blockMissing, blockArriving) {
		return nil
	}
	// Zero pages stay holes, as in the file that was stored.
	runs, _ := dataRuns(b)
	for _, r := range runs {
		if _, err := a.disk.WriteAt(b[r.from:r.to], i*a.from.BlockSize()+int64(r.from)); err != nil {
			return err
		}
	}
	if err := a.table.set(i, piecePresent); err != nil {
		return err
	}
	a.state[i].Store(blockThere)
	return nil
}

// watch calls fetch once for each piece that the guest begins to wait for, until stop
// is closed. It returns an error when the guest got one instead of a piece, or is
// about to.
func (a *arrival) watch(stop <-chan struct{}, fetch func(i int64)) error {
	since := map[int64]time.Time{}
	states := make([]byte, 4*len(a.state))
	tick := time.NewTicker(arrivalPoll)
	defer tick.Stop()
	for {
		select {
		case <-stop:
			return nil
		case <-tick.C:
		}
		if err := a.table.read(states); err != nil {
			return fmt.Errorf("the table of its pieces: %w", err)
		}
		for i := range a.state {
			state := binary.NativeEndian.Uint32(states[4*i:])
			if state != pieceWanted && state != pieceFailed || a.state[i].Load() == blockThere {
				continue
			}
			from, asked := since[int64(i)]
			switch {
			case state == pieceFailed || asked && time.Since(from) > a.limit:
				return fmt.Errorf("piece %d did not come in time", i)
			case !asked:
				since[int64(i)] = time.Now()
				fetch(int64(i))
			}
		}
	}
}

// diskLater returns when the guest of a VM that was just loaded may run: at once if
// its drive has a thread that can wait for the pieces, else once they are all there.
func (f *Firecracker) diskLater(ctx context.Context, in *fcInst, api *fcClient, a *arrival) error {
	apart, err := ownThread(ctx, api, "rootfs")
	if err != nil {
		return err
	}
	if !apart {
		return a.wait(ctx)
	}
	if closed(a.whole) && a.err != nil {
		return a.err
	}
	in.disk = a.paging
	proc := in.proc // launch still writes in when the guest answers
	go func() {
		var gone <-chan struct{}
		if vmm, ok := proc.(watchedVMM); ok {
			gone = vmm.exited()
		}
		select {
		case <-gone:
			a.cancel()
			return
		case <-a.whole:
		}
		// As with memory: Exited knows more about a VMM that ended by itself, and
		// whoever stops the arrival is ending the sandbox.
		if a.err == nil || errors.Is(a.err, context.Canceled) || errors.Is(a.err, syscall.ESRCH) {
			return
		}
		slog.ErrorContext(ctx, "sandbox lost: its disk can't be read from the snapshot store", "sandbox", in.id, "err", a.err)
		f.mu.Lock()
		in.lost = "its disk could not be read from the snapshot store"
		f.mu.Unlock()
		_ = proc.Kill()
	}()
	return nil
}

// failed reports whether some of it will never come.
func (p *paging) failed() bool { return p != nil && closed(p.whole) && p.err != nil }
