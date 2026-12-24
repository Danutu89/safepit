//go:build linux

package guest

import (
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// authMount makes sure dir is a mount of its own in memory. In a VM the agent
// mounts it; in a container, where it may not, the runtime already did.
func authMount(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	var st, up unix.Stat_t
	if err := unix.Lstat(dir, &st); err != nil {
		return err
	}
	if err := unix.Lstat(filepath.Dir(dir), &up); err != nil {
		return err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		return fmt.Errorf("%s is not a directory", dir)
	}
	if st.Dev == up.Dev {
		if err := unix.Mount("tmpfs", dir, "tmpfs", unix.MS_NOSUID|unix.MS_NODEV|unix.MS_NOEXEC, "mode=0700,size=256m"); err != nil {
			return fmt.Errorf("mount %s: %w", dir, err)
		}
	}
	var fs unix.Statfs_t
	if err := unix.Statfs(dir, &fs); err != nil {
		return err
	}
	if fs.Type != unix.TMPFS_MAGIC {
		return fmt.Errorf("%s is not in memory", dir)
	}
	return os.Chmod(dir, 0o700)
}
