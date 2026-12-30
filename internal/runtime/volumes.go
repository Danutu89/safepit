package runtime

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
)

// Volumes are disks that outlive their sandboxes: an ext4 image each, in
// <DataDir>/.volumes, which only the node can enter. A VM gets the file itself,
// by a hard link in its directory, as a second drive. The guest-agent mounts it
// when the node says so; the node never does, since whoever had the sandbox
// decides what is in it.
//
// The link is also what says that a volume is taken: it is there from before the
// VMM starts until the VMM is gone and its directory is removed, whatever
// happens to the node in between. So a volume with a second link is in use.

// VolumeKeeper is implemented by runtimes with volumes.
type VolumeKeeper interface {
	// CreateVolume makes an empty volume, with a file system.
	CreateVolume(ctx context.Context, id string, sizeMiB int) error
	// GrowVolume makes a volume that no sandbox has at least this big. The guest
	// grows the file system when it mounts it.
	GrowVolume(id string, sizeMiB int) error
	// DeleteVolume removes a volume that no sandbox has. One that isn't there is
	// no error.
	DeleteVolume(id string) error
}

// Volume is a volume in a Spec.
type Volume struct {
	ID   string `json:"id"`
	Path string `json:"path"` // where the guest mounts it
}

var (
	// ErrVolumeInUse is a volume that a VM has.
	ErrVolumeInUse = errors.New("runtime: the volume is in use")
	// ErrNoVolume is a volume that isn't on this node.
	ErrNoVolume = errors.New("runtime: the volume is not on this node")
	// ErrHasVolume refuses to copy the memory of a sandbox with a volume: it has
	// the state of a file system that goes on without it.
	ErrHasVolume = errors.New("runtime: a sandbox with a volume has no memory snapshots")
)

const (
	volumesDirName = ".volumes" // no sandbox id starts with a dot, see leftovers
	volumeSuffix   = ".ext4"
	volumeTmp      = "new-"
)

func (f *Firecracker) volumesDir() string { return filepath.Join(f.DataDir, volumesDirName) }

func (f *Firecracker) volumePath(id string) (string, error) {
	if err := checkID(id); err != nil {
		return "", fmt.Errorf("runtime/firecracker: volume: %w", err)
	}
	return filepath.Join(f.volumesDir(), id+volumeSuffix), nil
}

// volumeFile names the drive of the i-th volume, and its file in the VM's
// directory.
func volumeFile(i int) (drive, name string) {
	drive = fmt.Sprintf("volume%d", i)
	return drive, drive + volumeSuffix
}

// sweepVolumes removes the volumes that a previous node did not finish. Caller
// has the lock of DataDir.
func (f *Firecracker) sweepVolumes() error {
	left, err := filepath.Glob(filepath.Join(f.volumesDir(), volumeTmp+"*.tmp"))
	if err != nil {
		return err
	}
	for _, p := range left {
		if err := os.Remove(p); err != nil {
			return fmt.Errorf("runtime/firecracker: an unfinished volume: %w", err)
		}
	}
	return nil
}

// CreateVolume implements VolumeKeeper.
func (f *Firecracker) CreateVolume(ctx context.Context, id string, sizeMiB int) (err error) {
	dst, err := f.volumePath(id)
	if err != nil {
		return err
	}
	mkfs, err := findTool("mkfs.ext4")
	if err != nil {
		return ErrNoMkfs
	}
	if err := os.MkdirAll(f.volumesDir(), 0o700); err != nil {
		return fmt.Errorf("runtime/firecracker: volume: %w", err)
	}
	tmp, err := os.CreateTemp(f.volumesDir(), volumeTmp+"*.tmp") // 0600
	if err != nil {
		return fmt.Errorf("runtime/firecracker: volume: %w", err)
	}
	defer func() {
		tmp.Close()
		_ = os.Remove(tmp.Name()) // the volume has a name of its own by now
	}()
	if err := tmp.Truncate(int64(sizeMiB) << 20); err != nil {
		return fmt.Errorf("runtime/firecracker: volume: %w", err)
	}
	// Few blocks are kept for root: that is who most sandboxes run as.
	cmd := exec.CommandContext(ctx, mkfs, "-q", "-F", "-L", "safepit-volume", "-b", "4096", "-m", "1", tmp.Name())
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("runtime/firecracker: mkfs.ext4: %w: %s", err, strings.TrimSpace(out.String()))
	}
	if err := tmp.Sync(); err != nil {
		return fmt.Errorf("runtime/firecracker: volume: %w", err)
	}
	f.volMu.Lock()
	defer f.volMu.Unlock()
	// A link, and not a rename: it never takes the place of another volume.
	if err := os.Link(tmp.Name(), dst); err != nil {
		return fmt.Errorf("runtime/firecracker: volume: %w", err)
	}
	if err := os.Remove(tmp.Name()); err != nil {
		return fmt.Errorf("runtime/firecracker: volume: %w", err)
	}
	return syncDir(f.volumesDir())
}

// freeVolume returns the path of a volume that no VM has, or that only has does,
// a path in the directory of a VM. Caller holds f.volMu.
func (f *Firecracker) freeVolume(id, has string) (string, error) {
	p, err := f.volumePath(id)
	if err != nil {
		return "", err
	}
	st, err := os.Lstat(p)
	if errors.Is(err, fs.ErrNotExist) {
		return "", ErrNoVolume
	}
	if err != nil {
		return "", fmt.Errorf("runtime/firecracker: volume: %w", err)
	}
	sys, ok := st.Sys().(*syscall.Stat_t)
	if !ok || !st.Mode().IsRegular() {
		return "", fmt.Errorf("runtime/firecracker: volume: %s is not a regular file", p)
	}
	links := uint64(1)
	if has != "" {
		// A VMM that was broken into can put another file there.
		if other, err := os.Lstat(has); err != nil || !os.SameFile(st, other) {
			return "", ErrVolumeInUse
		}
		links = 2
	}
	if uint64(sys.Nlink) != links {
		return "", ErrVolumeInUse
	}
	return p, nil
}

// GrowVolume implements VolumeKeeper.
func (f *Firecracker) GrowVolume(id string, sizeMiB int) error {
	f.volMu.Lock()
	defer f.volMu.Unlock()
	p, err := f.freeVolume(id, "")
	if err != nil {
		return err
	}
	if err := growFile(p, int64(sizeMiB)<<20); err != nil {
		return fmt.Errorf("runtime/firecracker: grow a volume: %w", err)
	}
	return nil
}

// DeleteVolume implements VolumeKeeper.
func (f *Firecracker) DeleteVolume(id string) error {
	f.volMu.Lock()
	defer f.volMu.Unlock()
	p, err := f.freeVolume(id, "")
	if errors.Is(err, ErrNoVolume) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := os.Remove(p); err != nil {
		return fmt.Errorf("runtime/firecracker: delete a volume: %w", err)
	}
	return syncDir(f.volumesDir())
}

// attachVolumes puts the volumes of spec in the directory of its new VM. With
// spec.VolumesFrom they are those of that VM, which goes on having them: the
// node sees to it that only one guest has them mounted.
func (f *Firecracker) attachVolumes(l fcLayout, spec Spec) error {
	f.volMu.Lock()
	defer f.volMu.Unlock()
	for i, v := range spec.Volumes {
		_, name := volumeFile(i)
		has := ""
		if spec.VolumesFrom != "" {
			has = f.layout(spec.VolumesFrom).hostPath(name)
		}
		p, err := f.freeVolume(v.ID, has)
		if err != nil {
			return err
		}
		if err := os.Link(p, l.hostPath(name)); err != nil {
			return fmt.Errorf("runtime/firecracker: volume: %w", err)
		}
		// The file keeps this user when the VM is gone. That gives nobody a way to
		// it: the directory of the volumes is closed to all but the node.
		if err := f.giveToVMM(l, spec.ID, name); err != nil {
			return fmt.Errorf("runtime/firecracker: chown a volume: %w", err)
		}
	}
	return nil
}

// volumeDrive is the drive of the i-th volume. What the guest syncs has to be on
// the machine's disk, so that it outlives a power cut: Firecracker does that only
// with Writeback. The root disk has nothing to outlive.
func (f *Firecracker) volumeDrive(l fcLayout, i int) fcDrive {
	drive, name := volumeFile(i)
	d := fcDrive{DriveID: drive, PathOnHost: l.vmmPath(name), CacheType: "Writeback"}
	if f.Trims() {
		d.IOEngine, d.Discard = "Sync", true
	}
	return d
}

var _ VolumeKeeper = (*Firecracker)(nil)
