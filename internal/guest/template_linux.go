package guest

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"
)

// TemplateBoot reports whether this VM was started for a template snapshot.
func TemplateBoot() bool { return hasCmdlineFlag("safepit.template=1") }

func setHostname(name string) error {
	if err := unix.Sethostname([]byte(name)); err != nil {
		return fmt.Errorf("sethostname: %w", err)
	}
	ensureHostsEntry(slog.Default(), name)
	return nil
}

// prepareTemplate brings the VM to rest and makes its snapshot small: every
// sandbox pays for what is in it.
func prepareTemplate(ctx context.Context) error {
	// What the boot read once and nobody maps. Best effort, as below.
	_ = os.WriteFile("/proc/sys/vm/drop_caches", []byte("3"), 0o200)

	// The first command of a sandbox then finds the shell in memory.
	_ = exec.CommandContext(ctx, "/bin/sh", "-c", ":").Run()

	// The kernel initializes the inode tables of a filesystem that grew in the
	// background, writing to the disk. Without this every sandbox would do it.
	for kernelThread("ext4lazyinit") {
		select {
		case <-ctx.Done():
			return fmt.Errorf("the filesystem is still being initialized: %w", ctx.Err())
		case <-time.After(20 * time.Millisecond):
		}
	}
	unix.Sync()

	// What is in use goes together, so it fills few huge pages. The guest kernel
	// may lack it.
	_ = os.WriteFile("/proc/sys/vm/compact_memory", []byte("1"), 0o200)
	return nil
}

func kernelThread(name string) bool {
	comms, _ := filepath.Glob("/proc/[0-9]*/comm")
	for _, c := range comms {
		if b, err := os.ReadFile(c); err == nil && string(bytes.TrimSpace(b)) == name {
			return true
		}
	}
	return false
}
