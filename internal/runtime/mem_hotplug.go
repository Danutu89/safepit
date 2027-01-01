package runtime

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"
)

// Memory that a sandbox gets, or gives back, while it runs.
//
// With Options.LiveMaxMemoryMiB a VM also has a virtio-mem device: a range of
// addresses beside the memory it boots with, empty at first. PATCH /hotplug/memory
// says how much of it the guest should have. The driver of the guest then takes or
// returns blocks until that is so, and Firecracker frees what is returned. The
// memory that the VM booted with stays: a sandbox gets no smaller than that
// without a restart.
//
// It is the guest that does it, so it may also not do it: an old kernel, one that
// is out of memory, or pages that can't move. Then all of it is undone.

const (
	hotplugBlockMiB = 2
	// hotplugSlotMiB is what the total is a multiple of, and the least that
	// Firecracker takes.
	hotplugSlotMiB = 128
	// hotplugStepMiB: the driver works in page blocks, which are 4 MiB in a
	// kernel without huge pages. It never reaches a size between two of them.
	hotplugStepMiB = 4
	// hotplugPerBoot is how many times its first memory a sandbox can get on top.
	// The kernel uses the new part only for what it can move, so its own data and
	// the tables for the new part (a 64th) stay in the first. Up to four times as
	// much is fine (Documentation/admin-guide/mm/memory-hotplug.rst). A restart
	// gives more, with a larger first part.
	hotplugPerBoot = 4
)

type fcHotplugMemory struct {
	TotalSizeMiB int `json:"total_size_mib"`
	BlockSizeMiB int `json:"block_size_mib"`
	SlotSizeMiB  int `json:"slot_size_mib"`
}

type fcHotplugUpdate struct {
	RequestedSizeMiB int `json:"requested_size_mib"`
}

type fcHotplugStatus struct {
	TotalSizeMiB     int `json:"total_size_mib"`
	PluggedSizeMiB   int `json:"plugged_size_mib"`
	RequestedSizeMiB int `json:"requested_size_mib"`
}

// hotplugMemory is the body of PUT /hotplug/memory, or nil for a VM without the
// device. A snapshot keeps the device that it was made with, so this is part of
// warmKey.
func (f *Firecracker) hotplugMemory(spec Spec) any {
	if f.Jailer == "" || !f.hasLiveDevices() {
		return nil
	}
	boot := effectiveMemoryMiB(spec)
	total := min(f.live.maxMemoryMiB-boot, hotplugPerBoot*boot) / hotplugSlotMiB * hotplugSlotMiB
	if total <= 0 {
		return nil
	}
	return fcHotplugMemory{TotalSizeMiB: total, BlockSizeMiB: hotplugBlockMiB, SlotSizeMiB: hotplugSlotMiB}
}

// ResizeMemory implements LiveResizer. The limits of the cgroup go up before the
// guest gets more, and down only once it gave back what is over them: below what
// the VMM holds, the kernel would kill it.
func (f *Firecracker) ResizeMemory(ctx context.Context, id string, memMiB int) error {
	if f.live.maxMemoryMiB == 0 {
		return ErrNoLiveResize
	}
	in, api, vm, err := f.liveVM(ctx, id)
	if err != nil {
		return err
	}
	was := f.specOf(in)
	if memMiB == effectiveMemoryMiB(was) {
		return nil
	}
	var dev fcHotplugStatus
	if err := api.do(ctx, "GET", "/hotplug/memory", nil, &dev); err != nil {
		if refused := (*fcAPIError)(nil); errors.As(err, &refused) { // it has none
			return ErrNoLiveResize
		}
		return err
	}
	plug := memMiB - vm.MemSizeMiB
	if plug < 0 || plug > dev.TotalSizeMiB || plug%hotplugStepMiB != 0 {
		return ErrNoLiveResize
	}
	// While its memory still arrives, the node may be about to fill what the guest
	// would give back.
	if err := in.paging.wait(ctx); err != nil {
		return err
	}
	to := was
	to.MemoryMiB = memMiB
	grows := memMiB > effectiveMemoryMiB(was)
	if grows {
		if err := f.holdMemory(in, to); err != nil {
			return errors.Join(fmt.Errorf("runtime/firecracker: more memory: %w", err), f.holdMemory(in, was))
		}
	}
	err = f.plugMemory(ctx, api, plug)
	if err == nil && !grows {
		err = f.holdMemory(in, to)
	}
	if err != nil {
		err = fmt.Errorf("runtime/firecracker: %d MiB of memory instead of %d: %w", memMiB, effectiveMemoryMiB(was), err)
		ctx, cancel := cleanupContext(ctx)
		defer cancel()
		if !grows {
			return errors.Join(err, f.holdMemory(in, was), f.plugMemory(ctx, api, dev.RequestedSizeMiB))
		}
		if back := f.plugMemory(ctx, api, dev.RequestedSizeMiB); back != nil {
			// The guest may hold more than before: it keeps the room for it.
			slog.ErrorContext(ctx, "the memory limit of a sandbox is still raised", "sandbox", id, "err", back)
			return errors.Join(err, back)
		}
		return errors.Join(err, f.holdMemory(in, was))
	}
	f.resized(in, func(s *Spec) { s.MemoryMiB = memMiB })
	return nil
}

// holdMemory gives the VMM of in the limits of spec, and the room that its memory
// files need meanwhile.
func (f *Firecracker) holdMemory(in *fcInst, spec Spec) error {
	in.roomMu.Lock()
	defer in.roomMu.Unlock()
	return f.limitMemory(f.cgroup(in.id), spec, int64(in.memFiles*effectiveMemoryMiB(spec))<<20)
}

// plugMemory returns once the guest has this much of the device's memory.
func (f *Firecracker) plugMemory(ctx context.Context, api *fcClient, mib int) error {
	if err := api.patch(ctx, "/hotplug/memory", fcHotplugUpdate{RequestedSizeMiB: mib}); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, f.live.limit())
	defer cancel()
	var dev fcHotplugStatus
	poll := newPoll(liveResizePoll)
	for {
		if err := api.do(ctx, "GET", "/hotplug/memory", nil, &dev); err != nil {
			return err
		}
		if dev.PluggedSizeMiB == mib {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("the guest has %d MiB of the %d it should have: %w", dev.PluggedSizeMiB, mib, ctx.Err())
		case <-time.After(poll.next()):
		}
	}
}
