package guest

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
)

// The template of a sandbox may come with files that all of its sandboxes share
// (internal/runtime/pmem.go). They are on a virtio-pmem device, whose pages are
// those of the host's page cache.

const (
	toolchainDevice = "/dev/pmem0"
	// ToolchainDir is where they are in a sandbox.
	ToolchainDir = "/opt/safepit-toolchain"
)

// mountToolchain mounts dev on dir with mount, if there is such a device.
//
// Nothing may write to it: Firecracker maps the file read-only, and on arm64 a
// guest that writes there is stopped. A read-only mount alone would still replay a
// journal, which noload prevents. Without DAX (an old kernel, or an image whose blocks
// are not 4 KiB) the files are there too, only with copies in the memory of the
// guest: the error says so.
func mountToolchain(dev, dir string, mount func(dev, dir, data string) error) error {
	if _, err := os.Stat(dev); errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	var errs []error
	for _, data := range []string{"noload,dax", "noload"} {
		err := mount(dev, dir, data)
		if err == nil && len(errs) > 0 {
			return fmt.Errorf("mounted without DAX: %w", errors.Join(errs...))
		}
		if err == nil {
			return nil
		}
		errs = append(errs, fmt.Errorf("mount %s on %s (%s): %w", dev, dir, data, err))
	}
	return errors.Join(errs...)
}
