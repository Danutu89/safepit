//go:build linux

package runtime

import (
	"context"
	"errors"
	"fmt"
	"net"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// The guest can write in its socket directory, which is a bind mount from the
// host. It only needs room for three sockets, so it gets a small tmpfs of its
// own instead of the host's disk.
const gvSockMountOptions = "size=64k,nr_inodes=32,mode=0700"

// mountSockDir mounts the private tmpfs on dir, once.
func mountSockDir(dir string) error {
	var st, parent unix.Stat_t
	if err := unix.Stat(dir, &st); err != nil {
		return err
	}
	if err := unix.Stat(filepath.Dir(dir), &parent); err != nil {
		return err
	}
	if st.Dev != parent.Dev {
		return nil // already mounted
	}
	return unix.Mount("safepit", dir, "tmpfs", unix.MS_NOSUID|unix.MS_NODEV|unix.MS_NOEXEC, gvSockMountOptions)
}

// unmountSockDir undoes mountSockDir; a directory without the mount is fine.
func unmountSockDir(dir string) error {
	err := unix.Unmount(dir, unix.MNT_DETACH|unix.UMOUNT_NOFOLLOW)
	if err != nil && !errors.Is(err, unix.EINVAL) && !errors.Is(err, unix.ENOENT) && !errors.Is(err, unix.EPERM) {
		return fmt.Errorf("unmount %s: %w", dir, err)
	}
	return nil
}

// dialGuestSocket connects to a socket in a directory the guest can write (gVisor)
// or could write after breaking into its jailed VMM (Firecracker).
// The guest may have replaced it with a symlink to another sandbox's socket or
// to one of the host's, so the path is resolved once, without following it,
// and the connection goes to exactly the inode that was checked.
func dialGuestSocket(ctx context.Context, path string) (net.Conn, error) {
	fd, err := unix.Open(path, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("runtime: guest socket %s: %w", path, err)
	}
	defer unix.Close(fd)
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return nil, fmt.Errorf("runtime: guest socket %s: %w", path, err)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFSOCK {
		return nil, fmt.Errorf("runtime: %s is not a socket", path)
	}
	var d net.Dialer
	return d.DialContext(ctx, "unix", fmt.Sprintf("/proc/self/fd/%d", fd))
}
