//go:build linux

package guest

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/Danutu89/safepit/internal/proto"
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
func growRootfs() error { return growRootfsTo(context.Background(), 0) }

// growRootfsTo is growRootfs once the device has at least want bytes: the kernel
// hears a moment later that its disk was made bigger.
func growRootfsTo(ctx context.Context, want int64) error { return growFSTo(ctx, "/", want) }

// growFSTo is growRootfsTo for the filesystem mounted at dir.
func growFSTo(ctx context.Context, dir string, want int64) error {
	root, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	var fs unix.Statfs_t
	if err := unix.Fstatfs(int(root.Fd()), &fs); err != nil {
		return fmt.Errorf("statfs %s: %w", dir, err)
	}
	if fs.Type != unix.EXT4_SUPER_MAGIC {
		return fmt.Errorf("the filesystem of %s is not ext4 (type %#x)", dir, fs.Type)
	}
	var st unix.Stat_t
	if err := unix.Fstat(int(root.Fd()), &st); err != nil {
		return fmt.Errorf("stat %s: %w", dir, err)
	}
	sectors, err := awaitSectors(ctx, "/sys/dev/block", uint64(st.Dev), uint64(want)/512)
	if err != nil {
		return err
	}
	blocks := sectors * 512 / uint64(fs.Bsize)
	if _, _, errno := unix.Syscall(unix.SYS_IOCTL, root.Fd(), ext4IocResizeFS, uintptr(unsafe.Pointer(&blocks))); errno != 0 {
		return fmt.Errorf("resize ext4 to %d blocks: %w", blocks, errno)
	}
	return nil
}

// awaitSectors is deviceSectors once there are at least want.
func awaitSectors(ctx context.Context, sysBlock string, dev, want uint64) (uint64, error) {
	for {
		n, err := deviceSectors(sysBlock, dev)
		if err != nil || n >= want {
			return n, err
		}
		select {
		case <-ctx.Done():
			return 0, fmt.Errorf("the disk still has %d MiB, not %d", n>>11, want>>11)
		case <-time.After(10 * time.Millisecond):
		}
	}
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

// fitrim is FITRIM, _IOWR('X', 121, struct fstrim_range).
const fitrim = 0xc0185879

// fstrimRange is struct fstrim_range. The kernel puts in len what it trimmed.
type fstrimRange struct{ start, len, minlen uint64 }

const (
	// trimPiece is what one ioctl covers, which nothing can stop half way. It is
	// whole block groups of ext4 (128 MiB): only for those the kernel remembers
	// that they were trimmed, and passes over them the next time.
	trimPiece = 1 << 30
	// trimMin leaves out the free stretches that are too small to matter: each
	// costs a request of its own.
	trimMin = 64 << 10
)

// trimFS tells the disk under the filesystem mounted at dir which blocks are
// free, as fstrim does: the image needs no util-linux. It stops between two
// pieces once ctx is done.
func trimFS(ctx context.Context, dir string) (proto.TrimResponse, error) {
	root, err := os.Open(dir)
	if err != nil {
		return proto.TrimResponse{}, err
	}
	defer root.Close()
	// What was deleted is free only once the journal says so.
	if err := unix.Syncfs(int(root.Fd())); err != nil {
		return proto.TrimResponse{}, fmt.Errorf("syncfs %s: %w", dir, err)
	}
	var fs unix.Statfs_t
	if err := unix.Fstatfs(int(root.Fd()), &fs); err != nil {
		return proto.TrimResponse{}, fmt.Errorf("statfs %s: %w", dir, err)
	}
	return trimPieces(ctx, fs.Blocks*uint64(fs.Bsize), func(r *fstrimRange) error {
		if _, _, errno := unix.Syscall(unix.SYS_IOCTL, root.Fd(), fitrim, uintptr(unsafe.Pointer(r))); errno != 0 {
			return errno
		}
		return nil
	})
}

// trimPieces calls trim for each piece of a filesystem of size bytes. Statfs
// leaves out what ext4 needs for itself, so the last piece has no end.
func trimPieces(ctx context.Context, size uint64, trim func(*fstrimRange) error) (proto.TrimResponse, error) {
	res := proto.TrimResponse{Supported: true}
	for start := uint64(0); ; start += trimPiece {
		if ctx.Err() != nil {
			return res, nil
		}
		r := fstrimRange{start: start, len: trimPiece, minlen: trimMin}
		last := start+trimPiece >= size
		if last {
			r.len = math.MaxUint64 - start
		}
		switch err := trim(&r); {
		case errors.Is(err, unix.EINTR):
			start -= trimPiece // the same again
			continue
		case errors.Is(err, unix.EOPNOTSUPP), errors.Is(err, unix.ENOTTY):
			return proto.TrimResponse{}, nil
		case err != nil:
			return res, fmt.Errorf("trim at %d: %w", start, err)
		}
		res.Bytes += int64(r.len)
		if last {
			res.Done = true
			return res, nil
		}
	}
}

// hasCmdlineFlag reports whether the kernel command line contains word.
func hasCmdlineFlag(word string) bool {
	b, err := os.ReadFile("/proc/cmdline")
	return err == nil && slices.Contains(strings.Fields(string(b)), word)
}
