package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"sync"

	"github.com/Danutu89/safepit/internal/snapshot"
)

// A snapshot for a store that is not on this machine.
//
// The official Firecracker writes the memory of the VM to a file, which the node
// then sends: the memory goes over the disk, and its page cache counts for the VMM
// (roomForMemoryFile). Our build can write its state alone and say where the memory
// is in its process. The node then copies from there what the guest has in use, at
// the speed of memory, and nothing of it is ever on the disk.
//
// The stores read a file, so the copy is one, of the node and in memory
// (memfd_create). It is as big as what the guest has in use, and is there until the
// store has it. A node without the room for that has the VMM write its file.

// memoryMap is the file in which our Firecracker says where the memory is.
const memoryMap = "snap.map"

const maxMemoryMap = 1 << 20

// uffdRegion is a part of guest memory as Firecracker describes it, to a
// page fault handler and in a memoryMap.
type uffdRegion struct {
	Base   uint64 `json:"base_host_virt_addr"`
	Size   uint64 `json:"size"`
	Offset uint64 `json:"offset"`
}

// memorySize is how big the memory file of these regions is. One of a VM that can
// grow (mem_hotplug.go) has all that it may ever get, with a hole for what it has not.
func memorySize(regions []uffdRegion) int64 {
	var size int64
	for _, r := range regions {
		if r.Size > math.MaxInt64-uint64(size) {
			return -1
		}
		size += int64(r.Size)
	}
	return size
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

// freezeFor is freeze for a snapshot that goes to store. mem is the memory, or nil
// when it is in snap.mem. room gives back what that took of the limits, and is to
// be called at the end, as thaw is, even after an error.
func (f *Firecracker) freezeFor(ctx context.Context, in *fcInst, api *fcClient, store snapshot.SnapshotStore, goesOn bool) (mem *os.File, thaw func() error, room func(), err error) {
	room = func() {}
	if thaw, err = f.stop(ctx, in, api); err != nil {
		return nil, thaw, room, err
	}
	// As in freeze.
	removeSnapshot(in.layout)
	if pid, ok := f.readsMemory(in, store); ok {
		mem, room, err = f.stateAndMemory(ctx, in, api, pid, goesOn)
		if err == nil || ctx.Err() != nil {
			return mem, thaw, room, err
		}
		room()
		slog.InfoContext(ctx, "the memory of a sandbox goes over the disk to the snapshot store", "sandbox", in.id, "why", err)
		removeSnapshot(in.layout)
	}
	room = f.roomForMemoryFile(in)
	return nil, thaw, room, f.writeSnapshot(ctx, in, api, goesOn)
}

// readsMemory reports whether the node can read the memory of a VM for store, and
// from which process. On a store on this disk the file of the VMM is what is kept.
func (f *Firecracker) readsMemory(in *fcInst, store snapshot.SnapshotStore) (pid int, ok bool) {
	if _, here := store.(snapshot.Linker); here || !isSafepitFork(in.version(f)) || !in.ownsMemory() {
		return 0, false
	}
	if vmm, ok := in.proc.(watchedVMM); ok && (canCaptureMemory || f.readMemory != nil) {
		return vmm.pid(), true
	}
	return 0, f.readMemory != nil
}

// stateAndMemory has the VMM of a paused VM write snap.state, and returns a copy of
// its memory. release is for when that is not needed any more.
func (f *Firecracker) stateAndMemory(ctx context.Context, in *fcInst, api *fcClient, pid int, goesOn bool) (mem *os.File, release func(), err error) {
	var took int64
	release = sync.OnceFunc(func() { f.capturing.Add(-took) })
	req := f.snapshotRequest(in, goesOn)
	req.MemMapPath = in.layout.vmmPath(memoryMap)
	if err := api.put(ctx, "/snapshot/create", req); err != nil {
		return nil, release, err
	}
	regions, err := readMemoryMap(in.layout.hostPath(memoryMap))
	if err != nil {
		return nil, release, err
	}
	size := memorySize(regions)
	if has := int64(effectiveMemoryMiB(f.specOf(in))) << 20; size < has || size > has*(1+hotplugPerBoot) {
		return nil, release, fmt.Errorf("runtime/firecracker: guest memory: %d MiB in the VMM, the sandbox has %d", size>>20, has>>20)
	}
	if err := checkRegions(regions, size); err != nil {
		return nil, release, err
	}
	read := f.readMemory
	if read == nil {
		read = captureMemory
	}
	mem, err = read(ctx, pid, regions, size, func(need int64) error {
		took = need
		return f.roomToCapture(f.capturing.Add(need))
	})
	if err != nil {
		return nil, release, fmt.Errorf("runtime/firecracker: guest memory: %w", err)
	}
	if vmm, ok := in.proc.(watchedVMM); ok && closed(vmm.exited()) {
		mem.Close() // the PID may have been another process's
		return nil, release, errors.New("runtime/firecracker: guest memory: the VMM ended")
	}
	return mem, release, nil
}

// readMemoryMap reads what the VMM says. It may have been broken into, and can only
// name memory of its own.
func readMemoryMap(path string) ([]uffdRegion, error) {
	fh, err := openRegular(path)
	if err != nil {
		return nil, err
	}
	defer fh.Close()
	b, err := io.ReadAll(io.LimitReader(fh, maxMemoryMap))
	if err != nil {
		return nil, err
	}
	var regions []uffdRegion
	if err := json.Unmarshal(b, &regions); err != nil {
		return nil, fmt.Errorf("where the guest memory is: %w", err)
	}
	return regions, nil
}

// roomToCapture returns errNoRoom unless the copies of guest memory that are there
// or on their way, all bytes of them, leave half of what is free. The sandboxes that
// run may still grow, and the node must not be killed for its own memory limit.
func (f *Firecracker) roomToCapture(all int64) error {
	look := f.warm.room
	if look == nil {
		look = f.Room
	}
	room, err := look()
	if err != nil {
		return err
	}
	free := room.MemoryBytes
	if left := ownMemoryLeft(); left >= 0 && (free < 0 || left < free) {
		free = left
	}
	if free >= 0 && free/2 < all {
		return fmt.Errorf("%w: %d MiB of memory are free, it takes %d", errNoRoom, free>>20, 2*all>>20)
	}
	return nil
}

// storedPart is a file of a frozen VM that goes to a store.
type storedPart struct {
	name string
	file *os.File
}

// openParts opens what makes the snapshot of a frozen VM: all of it, or the disk
// alone. mem, unless it is nil, is the memory; it goes with the others in closeParts,
// which is to be called even after an error.
func openParts(l fcLayout, mem *os.File, rootOnly bool) ([]storedPart, error) {
	var parts []storedPart
	if mem != nil {
		parts = append(parts, storedPart{"mem", mem})
	}
	for _, u := range snapshotFiles(l) {
		if rootOnly && u.part != "rootfs" || mem != nil && u.part == "mem" {
			continue
		}
		fh, err := openRegular(u.path)
		if err != nil {
			return parts, fmt.Errorf("open %s: %w", u.part, err)
		}
		parts = append(parts, storedPart{u.part, fh})
	}
	return parts, nil
}

func closeParts(parts []storedPart) {
	for _, p := range parts {
		p.file.Close()
	}
}

// storeParts stores the parts of m under prefix. base is the image that the disk
// began as, or "". A store elsewhere gets them all at once: the memory and the disk
// each have as many requests under way as it allows for one file. On this disk they
// would only be in each other's way. The first error ends the others.
func storeParts(ctx context.Context, store snapshot.SnapshotStore, m *snapshot.Manifest, prefix string, parts []storedPart, base string) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	_, here := store.(snapshot.Linker)
	// PutFile writes in its manifest, so each part has one of its own.
	got := make([]snapshot.Manifest, len(parts))
	var wg sync.WaitGroup
	for i, p := range parts {
		put := func() {
			var opt snapshot.BlockOptions
			if p.name == "rootfs" {
				opt.Base = base
			}
			if _, err := snapshot.PutFile(ctx, store, &got[i], prefix, p.name, p.file, opt); err != nil {
				cancel(fmt.Errorf("runtime/firecracker: store %s: %w", p.name, err))
			}
		}
		if here {
			if put(); ctx.Err() != nil {
				break
			}
			continue
		}
		wg.Add(1)
		go func() { defer wg.Done(); put() }()
	}
	wg.Wait()
	if err := context.Cause(ctx); err != nil {
		return err
	}
	m.Parts, m.Blocks = map[string]string{}, nil
	for _, g := range got {
		for name, key := range g.Parts {
			m.Parts[name] = key
		}
		for name, key := range g.Blocks {
			if m.Blocks == nil {
				m.Blocks = map[string]string{}
			}
			m.Blocks[name] = key
		}
		m.Format = max(m.Format, g.Format)
	}
	return nil
}
