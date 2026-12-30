package runtime

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// Rebooter is implemented by runtimes that can start a sandbox again on the disk
// it had, after its VM ended, its node died or the machine restarted. Its memory
// is gone then: it boots.
//
// The calls about one sandbox come one at a time.
type Rebooter interface {
	// HoldDisk keeps the disk of the sandbox until Destroy or DropDisk, whatever
	// becomes of its VM. Once it returns nil, that holds through a power cut.
	// Holding it again changes nothing.
	HoldDisk(id string) error
	// HasDisk reports whether the disk of the sandbox is held.
	HasDisk(id string) bool
	// DropDisk undoes HoldDisk: the disk goes with the VM again.
	DropDisk(id string) error
	// Halt ends what is left of the VM of a sandbox whose disk is held, also of
	// one that a previous process started, and leaves the disk. No VM is fine.
	Halt(ctx context.Context, id string) error
	// Reboot is Create on the held disk of spec.ID, which it only makes larger.
	// Halt comes first. When it fails the disk is still held.
	Reboot(ctx context.Context, spec Spec) (*Instance, error)
	// SweepDisks removes the held disks that keep doesn't have.
	SweepDisks(keep map[string]bool) error
}

// heldDir has the held disks. No sandbox has a name with a dot, so no sweep
// takes it for one. The name there is a second one of the file in the
// sandbox's directory: the VMM, which owns that directory and may have been
// broken into, can't exchange what the node boots from.
const (
	heldDir    = ".disks"
	heldSuffix = ".ext4"
)

func (f *Firecracker) heldDisk(id string) string {
	return filepath.Join(f.DataDir, heldDir, id+heldSuffix)
}

// HasDisk implements Rebooter.
func (f *Firecracker) HasDisk(id string) bool {
	if checkID(id) != nil {
		return false
	}
	st, err := os.Lstat(f.heldDisk(id))
	return err == nil && st.Mode().IsRegular()
}

// HoldDisk implements Rebooter.
func (f *Firecracker) HoldDisk(id string) error {
	in, err := f.get(id)
	if err != nil {
		return err
	}
	if err := checkID(id); err != nil {
		return fmt.Errorf("runtime/firecracker: %w", err)
	}
	if err := f.holdDisk(id, in.layout.hostPath("rootfs.ext4")); err != nil {
		return fmt.Errorf("runtime/firecracker: keep the disk of %s: %w", id, err)
	}
	return nil
}

func (f *Firecracker) holdDisk(id, disk string) error {
	dir, held := filepath.Join(f.DataDir, heldDir), f.heldDisk(id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	fh, err := openRegular(disk) // never what a link leads to
	if err != nil {
		return err
	}
	defer fh.Close()
	st, err := fh.Stat()
	if err != nil {
		return err
	}
	if old, err := os.Lstat(held); err == nil && !os.SameFile(old, st) {
		if err := os.Remove(held); err != nil {
			return err
		}
	}
	// A hard link of a link is one of the link itself: the check comes after.
	if err := os.Link(disk, held); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	if now, err := os.Lstat(held); err != nil || !os.SameFile(now, st) {
		return errors.Join(errors.New("it was exchanged meanwhile"), err, os.Remove(held))
	}
	if err := fh.Sync(); err != nil {
		return err
	}
	// The directory may be new, and so may the one that it is in.
	for _, d := range []string{dir, f.DataDir, filepath.Dir(f.DataDir)} {
		if err := syncDir(d); err != nil {
			return err
		}
	}
	return nil
}

// DropDisk implements Rebooter.
func (f *Firecracker) DropDisk(id string) error {
	if err := checkID(id); err != nil {
		return fmt.Errorf("runtime/firecracker: %w", err)
	}
	if err := os.Remove(f.heldDisk(id)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("runtime/firecracker: %w", err)
	}
	return nil
}

// SweepDisks implements Rebooter.
func (f *Firecracker) SweepDisks(keep map[string]bool) error {
	entries, err := os.ReadDir(filepath.Join(f.DataDir, heldDir))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var errs []error
	for _, e := range entries {
		if id, ok := strings.CutSuffix(e.Name(), heldSuffix); !ok || !keep[id] {
			errs = append(errs, os.Remove(filepath.Join(f.DataDir, heldDir, e.Name())))
		}
	}
	return errors.Join(errs...)
}

// Halt implements Rebooter.
func (f *Firecracker) Halt(_ context.Context, id string) error {
	if !f.HasDisk(id) {
		return fmt.Errorf("runtime/firecracker: the disk of %s is not kept", id)
	}
	in, err := f.get(id)
	if err != nil {
		// Perhaps the directory of its proxy's socket, or the jail of a previous
		// process that could not be removed before.
		return f.remove(f.layout(id), id, nil)
	}
	return f.end(in)
}

// Reboot implements Rebooter.
func (f *Firecracker) Reboot(ctx context.Context, spec Spec) (*Instance, error) {
	if !f.HasDisk(spec.ID) {
		return nil, fmt.Errorf("runtime/firecracker: the disk of %s is not kept", spec.ID)
	}
	held := f.heldDisk(spec.ID)
	if user, err := f.diskUser(held); err != nil || user != "" {
		return nil, errors.Join(fmt.Errorf("runtime/firecracker: the disk of %s may be in use by a VM in %q", spec.ID, user), err)
	}
	return f.bootOn(ctx, spec, false, func(dst string) error { return os.Link(held, dst) })
}

// diskUser names the directory of a VM that has the file disk too, "" for none:
// two VMs on one disk would destroy it. One whose jail could not be removed may
// still run.
func (f *Firecracker) diskUser(disk string) (string, error) {
	st, err := os.Lstat(disk)
	if err != nil {
		return "", err
	}
	for _, pattern := range []string{"*/rootfs.ext4", "*/*/root/rootfs.ext4"} {
		found, err := filepath.Glob(filepath.Join(f.DataDir, pattern))
		if err != nil {
			return "", err
		}
		for _, p := range found {
			if other, err := os.Lstat(p); err == nil && os.SameFile(st, other) {
				return filepath.Dir(p), nil
			}
		}
	}
	return "", nil
}

var _ Rebooter = (*Firecracker)(nil)
