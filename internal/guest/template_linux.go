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
	return settle(ctx, "/proc", itablePace, func() error {
		_, err := trimFS(ctx, "/")
		return err
	})
}

// itablePace sets init_itable of the root filesystem: how many times as long as
// it took to initialize the inode tables of one group ext4lazyinit waits before
// the next. Its other mount flags stay.
func itablePace(n int) error {
	var st unix.Statfs_t
	if err := unix.Statfs("/", &st); err != nil {
		return err
	}
	// The ST_ flags of statfs have the values of the MS_ flags of mount.
	const kept = unix.MS_RDONLY | unix.MS_NOSUID | unix.MS_NODEV | unix.MS_NOEXEC | unix.MS_SYNCHRONOUS |
		unix.MS_MANDLOCK | unix.MS_NOATIME | unix.MS_NODIRATIME | unix.MS_RELATIME
	return unix.Mount("", "/", "", unix.MS_REMOUNT|uintptr(st.Flags)&kept, fmt.Sprintf("init_itable=%d", n))
}

// defaultItablePace is init_itable when a mount does not say.
const defaultItablePace = 10

// settle is prepareTemplate for the /proc, the init_itable of the root and the
// trim of its test.
func settle(ctx context.Context, proc string, pace func(int) error, trim func() error) error {
	// What the boot read once and nobody maps. Best effort, as below.
	_ = os.WriteFile(filepath.Join(proc, "sys/vm/drop_caches"), []byte("3"), 0o200)

	// The first command of a sandbox then finds the shell in memory.
	_ = exec.CommandContext(ctx, "/bin/sh", "-c", ":").Run()

	// The kernel initializes the inode tables of a filesystem that grew in the
	// background, writing to the disk. Without this every sandbox would do it.
	// After each group it waits ten times as long as that took, so one slow write
	// of the host made it minutes, past what the node waits for a template (on a
	// cloud VM: 1 to 335 s, and 0.4 to 6 s without the wait). The sandboxes then
	// get the default back.
	if kernelThread(proc, "ext4lazyinit") {
		if err := pace(0); err != nil {
			slog.Warn("template: the inode tables are initialized at the pace of the kernel", "err", err)
		} else {
			defer func() {
				if err := pace(defaultItablePace); err != nil {
					slog.Warn("template: init_itable was not put back", "err", err)
				}
			}()
		}
	}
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
