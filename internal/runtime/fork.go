package runtime

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"

	"github.com/Danutu89/safepit/internal/snapshot"
)

// Fork copies a running or paused sandbox without the snapshot store. The
// source stands still while its VMM writes its memory and the node copies its
// disk; the VMM of the copy starts and loads the memory meanwhile.
func (f *Firecracker) forkVM(ctx context.Context, id string, spec Spec, done func()) (_ *Instance, err error) {
	done = sync.OnceFunc(done)
	defer done()
	in, api, err := f.apiFor(id)
	if err != nil {
		return nil, err
	}
	// Until the copy has its memory: the file counts for the source.
	defer f.roomForMemoryFile(in)()

	var mem *os.File
	defer func() {
		if mem != nil {
			mem.Close()
		}
	}()
	copied := make(chan error, 1)
	started := false // the copy of the disk, which then wakes the source
	thaw := func() error { return nil }
	defer func() {
		if !started {
			err = errors.Join(err, thaw())
		} else {
			err = errors.Join(err, <-copied)
		}
	}()
	prepare := func(l fcLayout) error {
		src := in.layout
		defer func() {
			if !started {
				removeSnapshot(src)
			}
		}()
		var err error
		if thaw, err = f.freeze(ctx, in, api, true); err != nil {
			return err
		}
		if err := forkToolchain(src, l); err != nil {
			return err
		}
		disk, err := openRegular(src.hostPath("rootfs.ext4"))
		if err != nil {
			return fmt.Errorf("runtime/firecracker: fork: %w", err)
		}
		// A ready disk of the template differs from the source's only where that
		// was written: comparing is several times cheaper than a whole copy.
		out, base, err := f.readyDisk(l, spec, disk)
		if err == nil && out == nil {
			out, err = f.newFile(l, spec.ID, "rootfs.ext4", disk)
		}
		if err != nil {
			disk.Close()
			return fmt.Errorf("runtime/firecracker: fork: %w", err)
		}
		if mem, err = f.takeSnapshot(src, l, spec.ID); err != nil {
			disk.Close()
			out.Close()
			if base != nil {
				base.Close()
			}
			return fmt.Errorf("runtime/firecracker: fork: %w", err)
		}
		// Not later: after done the next fork writes its own there.
		removeSnapshot(src)
		started = true
		go func() {
			defer close(copied)
			var err error
			if base != nil {
				err = errors.Join(snapshot.CopyChanged(out, disk, base), base.Close())
			} else {
				_, err = snapshot.CopyFile(out, disk)
			}
			err = errors.Join(err, out.Close(), disk.Close())
			if err != nil {
				err = fmt.Errorf("runtime/firecracker: fork: copy the disk: %w", err)
			}
			err = errors.Join(err, thaw())
			done()
			copied <- err
		}()
		return nil
	}
	configure, loaded := f.restoring(func() *os.File { return mem }, func() error { return <-copied })
	defer loaded()
	return f.launch(ctx, spec, prepare, func(ctx context.Context, fork *fcInst, api *fcClient) error {
		fork.cpu = in.cpu
		return configure(ctx, fork, api)
	}, func(ctx context.Context) error { return f.waitGuest(ctx, spec.ID) })
}

// takeSnapshot gives a new sandbox the snapshot of src. The VMM of src may still
// have the files open, and write them if it was broken into, so the copy gets
// its own; except the memory when the node fills it before the copy runs, from
// the file returned here.
func (f *Firecracker) takeSnapshot(src, l fcLayout, id string) (mem *os.File, err error) {
	if err := f.copyInto(src.hostPath("snap.state"), l, id, "snap.state"); err != nil {
		return nil, err
	}
	mem, err = openRegular(src.hostPath("snap.mem"))
	if err != nil {
		return nil, err
	}
	if f.fillsMemory(mem) != "" {
		return mem, nil
	}
	mem.Close()
	return nil, f.copyInto(src.hostPath("snap.mem"), l, id, "snap.mem")
}

func (f *Firecracker) copyInto(from string, l fcLayout, id, name string) error {
	in, err := openRegular(from)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := f.newFile(l, id, name, in)
	if err != nil {
		return err
	}
	_, err = snapshot.CopyFile(out, in)
	return errors.Join(err, out.Close())
}
