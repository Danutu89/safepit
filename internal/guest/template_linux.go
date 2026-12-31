package guest

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/debug"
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
	return settle(ctx, "/proc", func() error {
		_, err := trimFS(ctx, "/")
		return err
	})
}

// settle is prepareTemplate for the /proc and the trim of its test.
func settle(ctx context.Context, proc string, trim func() error) error {
	// What the boot read once and nobody maps. Best effort, as below.
	_ = os.WriteFile(filepath.Join(proc, "sys/vm/drop_caches"), []byte("3"), 0o200)

	// The first command of a sandbox then finds the shell in memory.
	_ = exec.CommandContext(ctx, "/bin/sh", "-c", ":").Run()

	// The kernel initializes the inode tables of a filesystem that grew in the
	// background, writing to the disk. Without this every sandbox would do it.
	for kernelThread(proc, "ext4lazyinit") {
		select {
		case <-ctx.Done():
			return fmt.Errorf("the filesystem is still being initialized: %w", ctx.Err())
		case <-time.After(20 * time.Millisecond):
		}
	}
	unix.Sync()

	// What the boot and the hooks deleted need not be in the disk of the snapshot.
	// The kernel remembers what it trimmed, so that a sandbox's own trim passes over it.
	if err := trim(); err != nil {
		slog.Warn("template: the disk was not trimmed", "err", err)
	}

	// The agent's own memory: it was busy only while it started.
	runtime.GC()
	debug.FreeOSMemory()

	// What is in use goes together, so it fills few huge pages. The guest kernel
	// may lack it.
	_ = os.WriteFile(filepath.Join(proc, "sys/vm/compact_memory"), []byte("1"), 0o200)
	return nil
}

func kernelThread(proc, name string) bool {
	comms, _ := filepath.Glob(filepath.Join(proc, "[0-9]*/comm"))
	for _, c := range comms {
		if b, err := os.ReadFile(c); err == nil && string(bytes.TrimSpace(b)) == name {
			return true
		}
	}
	return false
}
