//go:build linux

package guest

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unsafe"

	"golang.org/x/sys/unix"
)

// linkDevFDs creates the links udev or a container runtime would: devtmpfs
// only has device nodes, and without these bash's <(...) and scripts writing
// to /dev/stderr fail.
func linkDevFDs(dev string) error {
	for name, to := range map[string]string{
		"fd": "/proc/self/fd", "stdin": "/proc/self/fd/0", "stdout": "/proc/self/fd/1", "stderr": "/proc/self/fd/2",
	} {
		if err := os.Symlink(to, filepath.Join(dev, name)); err != nil && !errors.Is(err, os.ErrExist) {
			return fmt.Errorf("init: %w", err)
		}
	}
	return nil
}

// initEnv completes the environment the kernel gives PID 1, which is only
// HOME=/ and TERM=linux: without PATH the agent finds no command by name.
func initEnv(env []string) []string {
	out := make([]string, 0, len(env)+2)
	var path, home bool
	for _, kv := range env {
		if kv == "HOME=/" || kv == "PATH=" {
			continue
		}
		path = path || strings.HasPrefix(kv, "PATH=")
		home = home || strings.HasPrefix(kv, "HOME=")
		out = append(out, kv)
	}
	if !path {
		out = append(out, "PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin")
	}
	if !home {
		out = append(out, "HOME=/root")
	}
	return out
}

// ext4IocResizeFS is EXT4_IOC_RESIZE_FS, _IOW('f', 16, __u64).
const ext4IocResizeFS = 0x40086610

// growRootfs grows the mounted ext4 root to the size of its block device,
// online, with the ioctl resize2fs uses: the image needs no e2fsprogs.
func growRootfs() error {
	root, err := os.Open("/")
	if err != nil {
		return err
	}
	defer root.Close()
	var fs unix.Statfs_t
	if err := unix.Fstatfs(int(root.Fd()), &fs); err != nil {
		return fmt.Errorf("statfs /: %w", err)
	}
	if fs.Type != unix.EXT4_SUPER_MAGIC {
		return fmt.Errorf("the root filesystem is not ext4 (type %#x)", fs.Type)
	}
	var st unix.Stat_t
	if err := unix.Fstat(int(root.Fd()), &st); err != nil {
		return fmt.Errorf("stat /: %w", err)
	}
	sectors, err := deviceSectors("/sys/dev/block", uint64(st.Dev))
	if err != nil {
		return err
	}
	blocks := sectors * 512 / uint64(fs.Bsize)
	if _, _, errno := unix.Syscall(unix.SYS_IOCTL, root.Fd(), ext4IocResizeFS, uintptr(unsafe.Pointer(&blocks))); errno != 0 {
		return fmt.Errorf("resize ext4 to %d blocks: %w", blocks, errno)
	}
	return nil
}

// deviceSectors returns a block device's size in 512-byte sectors.
func deviceSectors(sysBlock string, dev uint64) (uint64, error) {
	p := filepath.Join(sysBlock, fmt.Sprintf("%d:%d", unix.Major(dev), unix.Minor(dev)), "size")
	b, err := os.ReadFile(p)
	if err != nil {
		return 0, err
	}
	return strconv.ParseUint(strings.TrimSpace(string(b)), 10, 64)
}

// hasCmdlineFlag reports whether the kernel command line contains word.
func hasCmdlineFlag(word string) bool {
	b, err := os.ReadFile("/proc/cmdline")
	return err == nil && slices.Contains(strings.Fields(string(b)), word)
}
