package runtime

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// Safepit's build of Firecracker (github.com/Danutu89/firecracker, whose
// PATCHES_SAFEPIT.md has the contract) takes requests that the official one of
// the same version refuses. Its version says which one it is, so everything here
// is only asked of a VMM that reports a build of ours; the official one gets the
// same requests as ever.

// forkMark is in the version of every build of ours, as in 1.19.0-safepit1.
const forkMark = "-safepit"

// fcVsockFiles is the RLIMIT_NOFILE with which our Firecracker takes all of its
// 16384 vsock connections. The jailer's default of 2048 stops it at 1023.
const fcVsockFiles = 17409

// isSafepitFork reports whether the line that `firecracker --version` writes
// first is that of a build of ours.
func isSafepitFork(version string) bool { return strings.Contains(version, forkMark) }

// fork reports whether the VMs that this node starts run on a build of ours. One
// that it adopted may still run on another: see fcInst.version.
func (f *Firecracker) fork() bool { return isSafepitFork(f.FirecrackerVersion) }

// forkDrive turns on, for a writable drive, what our build adds:
//
//   - io_uring, now with discards too, where the host has it;
//   - write-zeroes: what the guest zeroes becomes a hole in the file;
//   - a thread of its own for the queue, so that a request which waits for a piece
//     of a disk still on its way (fc_arriving.go) holds up neither the API nor vsock;
//   - with DirectIO, no page cache of the host under the one of the guest.
func (f *Firecracker) forkDrive(d fcDrive) fcDrive {
	d.IOEngine, d.Discard, d.WriteZeroes, d.NumQueues = "Async", true, true, 1
	if f.syncDisks {
		d.IOEngine = "Sync"
	}
	if f.DirectIO {
		d.DirectIO, d.BlockSize = true, 4096
	}
	return d
}

// checkMadeBy refuses a snapshot that this node's Firecracker can't continue. The
// official one either doesn't know the drives of ours, or loads the snapshot and
// never tells the guest that its connections are gone.
func (f *Firecracker) checkMadeBy(version string) error {
	if isSafepitFork(version) && !f.fork() {
		return fmt.Errorf("runtime/firecracker: the snapshot was made by %s and needs that build, this node runs %s", version, f.versionName())
	}
	return nil
}

func (f *Firecracker) versionName() string {
	if f.FirecrackerVersion == "" {
		return "a Firecracker of unknown version"
	}
	return f.FirecrackerVersion
}

// fcVMConfig is what the node reads of GET /vm/config.
type fcVMConfig struct {
	Drives []struct {
		DriveID   string `json:"drive_id"`
		NumQueues int    `json:"num_queues"`
	} `json:"drives"`
}

// ownThread reports whether a drive of a VM has threads of its own. A restored one
// is as its snapshot was made, which may have been before this.
func ownThread(ctx context.Context, api *fcClient, drive string) (bool, error) {
	var c fcVMConfig
	if err := api.do(ctx, "GET", "/vm/config", nil, &c); err != nil {
		return false, err
	}
	for _, d := range c.Drives {
		if d.DriveID == drive {
			return d.NumQueues > 0, nil
		}
	}
	return false, errors.New("runtime/firecracker: the VM has no drive " + drive)
}
