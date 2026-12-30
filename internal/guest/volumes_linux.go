//go:build linux

package guest

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// volumeWait is how long the kernel may take to find the second disk.
const volumeWait = 5 * time.Second

// mountVolume mounts the second disk of the VM at path, and lets its file system
// fill it: the node may have made it bigger since.
func mountVolume(path string) error {
	dev, num, err := awaitVolumeDisk("/sys/block", volumeWait)
	if err != nil {
		return err
	}
	at, err := mountsOf(num)
	if err != nil {
		return err
	}
	if len(at) == 0 {
		if err := mountDisk(dev, path); err != nil {
			return err
		}
	} else if real, err := filepath.EvalSymlinks(path); err != nil || !slices.Contains(at, real) {
		return fmt.Errorf("the volume is mounted at %s already", at[0])
	}
	if err := growFSTo(context.Background(), path, 0); err != nil {
		return fmt.Errorf("fill the volume: %w", err)
	}
	return nil
}

func mountDisk(dev, path string) error {
	var was *unix.Stat_t // of the directory that the image has there
	var st unix.Stat_t
	if unix.Stat(path, &st) == nil {
		was = &st
	}
	if err := os.MkdirAll(path, 0o755); err != nil {
		return err
	}
	// The kernel read the disk when it found it, and another VM may have written it
	// since.
	if err := dropCache(dev); err != nil {
		return fmt.Errorf("%s: %w", dev, err)
	}
	if err := unix.Mount(dev, path, "ext4", unix.MS_NOATIME, "errors=remount-ro"); err != nil {
		return fmt.Errorf("mount the volume at %s: %w", path, err)
	}
	if was != nil && emptyVolume(path) {
		// A new volume is usable by whom the directory was made for.
		if err := errors.Join(os.Chown(path, int(was.Uid), int(was.Gid)), unix.Chmod(path, was.Mode&0o7777)); err != nil {
			return errors.Join(fmt.Errorf("the volume at %s: %w", path, err), unix.Unmount(path, 0))
		}
	}
	return nil
}

// emptyVolume says that nobody has put anything in the volume at path.
func emptyVolume(path string) bool {
	d, err := os.Open(path)
	if err != nil {
		return false
	}
	defer d.Close()
	names, _ := d.Readdirnames(2)
	return len(names) == 0 || len(names) == 1 && names[0] == "lost+found"
}

func dropCache(dev string) error {
	f, err := os.Open(dev)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, _, errno := unix.Syscall(unix.SYS_IOCTL, f.Fd(), unix.BLKFLSBUF, 0); errno != 0 {
		return errno
	}
	return nil
}

// unmountVolume takes the second disk from wherever it is mounted.
func unmountVolume(string) error {
	dev, num, err := volumeDisk("/sys/block")
	if err != nil {
		return err
	}
	at, err := mountsOf(num)
	if err != nil {
		return err
	}
	for _, p := range slices.Backward(at) { // the last one may be on top of others
		if err := unix.Unmount(p, 0); err != nil {
			return fmt.Errorf("unmount %s: %w", p, err)
		}
	}
	// The mounts of other namespaces are not in the list, but the kernel gives a
	// disk that is mounted anywhere to nobody else.
	fd, err := unix.Open(dev, unix.O_RDONLY|unix.O_EXCL|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("the volume is still in use: %w", err)
	}
	return unix.Close(fd)
}

func syncVolume(path string) error {
	_, num, err := volumeDisk("/sys/block")
	if err != nil {
		return err
	}
	at, err := mountsOf(num)
	if err != nil || len(at) == 0 {
		return err // somebody unmounted it, which writes everything
	}
	d, err := os.Open(at[0])
	if err != nil {
		return err
	}
	defer d.Close()
	if err := unix.Syncfs(int(d.Fd())); err != nil {
		return fmt.Errorf("sync %s: %w", path, err)
	}
	return nil
}

// ---- finding it ----

// virtioDisk is the name of a whole virtio disk, not of a partition.
var virtioDisk = regexp.MustCompile(`^vd[a-z]+$`)

var errNoVolumeDisk = errors.New("the VM has no second disk")

func awaitVolumeDisk(sysBlock string, limit time.Duration) (dev string, num uint64, err error) {
	for end := time.Now().Add(limit); ; time.Sleep(10 * time.Millisecond) {
		if dev, num, err = volumeDisk(sysBlock); !errors.Is(err, errNoVolumeDisk) || time.Now().After(end) {
			return dev, num, err
		}
	}
}

// volumeDisk is the virtio disk that isn't the root's. The VM has two at most, so
// the order in which the kernel found them doesn't matter.
func volumeDisk(sysBlock string) (dev string, num uint64, err error) {
	var root unix.Stat_t
	if err := unix.Stat("/", &root); err != nil {
		return "", 0, err
	}
	return otherDisk(sysBlock, uint64(root.Dev))
}

func otherDisk(sysBlock string, root uint64) (dev string, num uint64, err error) {
	disks, err := os.ReadDir(sysBlock)
	if err != nil {
		return "", 0, err
	}
	for _, d := range disks {
		if !virtioDisk.MatchString(d.Name()) {
			continue
		}
		b, err := os.ReadFile(filepath.Join(sysBlock, d.Name(), "dev"))
		if err != nil {
			return "", 0, err
		}
		n, err := parseDev(strings.TrimSpace(string(b)))
		if err != nil {
			return "", 0, err
		}
		if n == root {
			continue
		}
		if dev != "" {
			return "", 0, errors.New("the VM has more than two disks")
		}
		dev, num = "/dev/"+d.Name(), n
	}
	if dev == "" {
		return "", 0, errNoVolumeDisk
	}
	return dev, num, nil
}

func parseDev(s string) (uint64, error) {
	a, b, _ := strings.Cut(s, ":")
	major, err1 := strconv.ParseUint(a, 10, 32)
	minor, err2 := strconv.ParseUint(b, 10, 32)
	if err := errors.Join(err1, err2); err != nil {
		return 0, fmt.Errorf("device %q: %w", s, err)
	}
	return unix.Mkdev(uint32(major), uint32(minor)), nil
}

func mountsOf(num uint64) ([]string, error) {
	b, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return nil, err
	}
	return mountsIn(string(b), num), nil
}

// mountsIn lists where a device is mounted, in the order of the mounts.
func mountsIn(mountinfo string, num uint64) (at []string) {
	for line := range strings.Lines(mountinfo) {
		f := strings.Fields(line)
		if len(f) < 5 {
			continue
		}
		if n, err := parseDev(f[2]); err == nil && n == num {
			at = append(at, unescapeMount(f[4]))
		}
	}
	return at
}

// unescapeMount reads a path as mountinfo writes it: spaces and such as \040.
func unescapeMount(s string) string {
	var out strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) {
			if c, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				out.WriteByte(byte(c))
				i += 3
				continue
			}
		}
		out.WriteByte(s[i])
	}
	return out.String()
}
