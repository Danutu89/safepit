package guest

import (
	"errors"
	"fmt"

	"golang.org/x/sys/unix"
)

// MountToolchain mounts the files that the sandboxes of a template share.
func MountToolchain() error {
	return mountToolchain(toolchainDevice, ToolchainDir, func(dev, dir, data string) error {
		if err := readOnlyDevice(dev); err != nil {
			return err
		}
		err := unix.Mount(dev, dir, "ext4", unix.MS_RDONLY|unix.MS_NOSUID|unix.MS_NODEV, data)
		if errors.Is(err, unix.EBUSY) { // it is there already
			return nil
		}
		return err
	})
}

// readOnlyDevice has the kernel refuse writes to dev, also those of root: they
// would end the VM.
func readOnlyDevice(dev string) error {
	fd, err := unix.Open(dev, unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	if err := unix.IoctlSetPointerInt(fd, unix.BLKROSET, 1); err != nil {
		return fmt.Errorf("make %s read-only: %w", dev, err)
	}
	return nil
}
