package runtime

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
)

// Volumes: files of the node that a VM gets as further disks while it runs.
//
// A VM has as many places for them as it had at its boot (VolumeSlots). Each is a
// drive on an empty file, which the guest sees as a disk of size 0: volume1 is
// /dev/vdb, volume2 is /dev/vdc. AttachDrive has the drive use another file, and
// DetachDrive the empty one again. Only our build of Firecracker can do that. The
// guest mounts and unmounts; nothing here talks to it.
//
// These are the pieces for volumes, and nothing uses them yet: VolumeSlots is 0.

const emptyImage = "empty.img"

var (
	// ErrNoSlot is a drive that the VM does not have, or that has a volume already.
	ErrNoSlot = errors.New("runtime/firecracker: no free place for the volume")
	errInUse  = errors.New("runtime/firecracker: a volume is attached: detach it first")
)

func volumeDrive(n int) string { return "volume" + strconv.Itoa(n) }

// volumeSlots is how many places a new VM has for volumes.
func (f *Firecracker) volumeSlots() int {
	if !f.fork() {
		return 0
	}
	return f.VolumeSlots
}

// slotDrives are the places of a VM that boots.
func (f *Firecracker) slotDrives(l fcLayout) []fcDrive {
	var out []fcDrive
	for n := 1; n <= f.volumeSlots(); n++ {
		out = append(out, f.forkDrive(fcDrive{DriveID: volumeDrive(n), PathOnHost: l.vmmPath(emptyImage)}))
	}
	return out
}

// stageSlots makes the empty file in the directory of a VM, which one that is
// restored opens too.
func (f *Firecracker) stageSlots(l fcLayout, id string) error {
	if f.volumeSlots() == 0 {
		return nil
	}
	fh, err := os.OpenFile(l.hostPath(emptyImage), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("runtime/firecracker: places for volumes: %w", err)
	}
	if err := errors.Join(fh.Close(), f.giveToVMM(l, id, emptyImage)); err != nil {
		return fmt.Errorf("runtime/firecracker: places for volumes: %w", err)
	}
	return nil
}

// AttachDrive gives a running sandbox the file image of the node as its disk drive
// ("volume1"). The file has to be on the file system of the VMs, and is the VMM's
// until DetachDrive. When it fails the drive is empty as before.
func (f *Firecracker) AttachDrive(ctx context.Context, id, drive, image string) (err error) {
	in, api, err := f.apiFor(id)
	if err != nil {
		return err
	}
	n, err := strconv.Atoi(strings.TrimPrefix(drive, "volume"))
	if err != nil || drive != volumeDrive(n) || n < 1 || n > f.VolumeSlots || !isSafepitFork(in.version(f)) {
		return fmt.Errorf("%w: %q", ErrNoSlot, drive)
	}
	name := drive + ".img"
	f.mu.Lock()
	_, taken := in.volumes[drive]
	if !taken {
		if in.volumes == nil {
			in.volumes = map[string]string{}
		}
		in.volumes[drive] = image
	}
	f.mu.Unlock()
	if taken {
		return fmt.Errorf("%w: %s has one", ErrNoSlot, drive)
	}
	path := in.layout.hostPath(name)
	linked := false
	defer func() {
		if err == nil {
			return
		}
		if linked {
			err = errors.Join(err, takeBack(path))
		}
		f.mu.Lock()
		delete(in.volumes, drive)
		f.mu.Unlock()
	}()
	fh, err := openRegular(image)
	if err != nil {
		return fmt.Errorf("runtime/firecracker: volume: %w", err)
	}
	defer fh.Close()
	want, err := fh.Stat()
	if err != nil {
		return err
	}
	if err := os.Link(image, path); err != nil {
		return fmt.Errorf("runtime/firecracker: volume: %w", err)
	}
	linked = true
	if got, err := os.Lstat(path); err != nil || !os.SameFile(got, want) {
		return fmt.Errorf("runtime/firecracker: volume: %s changed meanwhile", image)
	}
	if err := f.giveToVMM(in.layout, id, name); err != nil {
		return fmt.Errorf("runtime/firecracker: volume: %w", err)
	}
	return api.patch(ctx, "/drives/"+drive, fcDriveUpdate{DriveID: drive, PathOnHost: in.layout.vmmPath(name)})
}

// DetachDrive takes the volume out of a drive, which the guest unmounted before.
// Firecracker writes nothing more to it once this returns, and the file is the
// node's again. When it fails the volume is still attached.
func (f *Firecracker) DetachDrive(ctx context.Context, id, drive string) error {
	in, api, err := f.apiFor(id)
	if err != nil {
		return err
	}
	f.mu.Lock()
	_, there := in.volumes[drive]
	f.mu.Unlock()
	if !there {
		return fmt.Errorf("%w: %q has no volume", ErrNotFound, drive)
	}
	if err := api.patch(ctx, "/drives/"+drive, fcDriveUpdate{DriveID: drive, PathOnHost: in.layout.vmmPath(emptyImage)}); err != nil {
		return err
	}
	if err := takeBack(in.layout.hostPath(drive + ".img")); err != nil {
		return fmt.Errorf("runtime/firecracker: volume: %w", err)
	}
	f.mu.Lock()
	delete(in.volumes, drive)
	f.mu.Unlock()
	return nil
}

// takeBack makes a volume the node's, and removes its name in the jail. It may be
// called again.
func takeBack(path string) error {
	if err := ownFile(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// noVolumes refuses what would have two VMs, or a snapshot, on one volume.
func (f *Firecracker) noVolumes(in *fcInst) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(in.volumes) == 0 {
		return nil
	}
	return fmt.Errorf("%w (%s)", errInUse, strings.Join(slices.Sorted(maps.Keys(in.volumes)), ", "))
}
