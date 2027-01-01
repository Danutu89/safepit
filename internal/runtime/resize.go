package runtime

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"syscall"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/snapshot"
)

// Resizer is implemented by runtimes whose sandboxes can change their size.
type Resizer interface {
	// DiskMiB is the size of the disk that the sandbox really has: its image may
	// be bigger than what its Spec asked for.
	DiskMiB(id string) (int, error)
	// GrowDisk makes the disk of a sandbox that runs at least this big, while
	// it runs. The guest then has to grow its filesystem (POST /v1/system/grow).
	GrowDisk(ctx context.Context, id string, diskMiB int) error
	// StartFrom is Create with a copy of the disk of the paused sandbox id
	// instead of the template's, cut to spec.DiskMiB when that is less. The
	// sandbox id stays as it is.
	StartFrom(ctx context.Context, id string, spec Spec) (*Instance, error)
}

// ShrinkError is a disk that could not be made smaller. Its text may be shown
// to the client.
type ShrinkError struct{ Why string }

func (e *ShrinkError) Error() string { return "the disk can't be made smaller: " + e.Why }

// Size is the size of a sandbox of s, with the defaults filled in.
func (s Spec) Size() proto.Size {
	return proto.Size{VCPUs: effectiveVCPUs(s), MemoryMiB: effectiveMemoryMiB(s), DiskMiB: effectiveDiskMiB(s)}
}

// Resized is s with another size of its own, and nothing left to wait for.
func (s Spec) Resized(to proto.Size) Spec {
	s.VCPUs, s.MemoryMiB, s.DiskMiB, s.Next, s.Revert = to.VCPUs, to.MemoryMiB, to.DiskMiB, nil, nil
	return s
}

// DiskMiB implements Resizer.
func (f *Firecracker) DiskMiB(id string) (int, error) {
	in, err := f.get(id)
	if err != nil {
		return 0, err
	}
	st, err := os.Lstat(in.layout.hostPath("rootfs.ext4"))
	if err != nil {
		return 0, fmt.Errorf("runtime/firecracker: %w", err)
	}
	return int(st.Size() >> 20), nil
}

type fcDriveUpdate struct {
	DriveID    string `json:"drive_id"`
	PathOnHost string `json:"path_on_host"`
}

// GrowDisk implements Resizer. Firecracker reads the size of the file again when
// it is told its path, and tells the guest.
func (f *Firecracker) GrowDisk(ctx context.Context, id string, diskMiB int) error {
	in, api, err := f.apiFor(id)
	if err != nil {
		return err
	}
	// The drive can't change its file while a request waits for a piece of it.
	if err := in.disk.wait(ctx); err != nil {
		return err
	}
	if err := growFile(in.layout.hostPath("rootfs.ext4"), int64(diskMiB)<<20); err != nil {
		return fmt.Errorf("runtime/firecracker: grow the disk: %w", err)
	}
	return api.patch(ctx, "/drives/rootfs", fcDriveUpdate{DriveID: "rootfs", PathOnHost: in.layout.vmmPath("rootfs.ext4")})
}

// growFile makes a file in a sandbox's directory at least size bytes long: the
// file itself, not what a VMM that was broken into may have put in its place.
func growFile(path string, size int64) error {
	fh, err := os.OpenFile(path, os.O_WRONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	st, err := fh.Stat()
	switch {
	case err != nil:
	case !st.Mode().IsRegular():
		err = fmt.Errorf("%s is not a regular file", path)
	case st.Size() < size:
		err = fh.Truncate(size)
	}
	return errors.Join(err, fh.Close())
}

// StartFrom implements Resizer.
func (f *Firecracker) StartFrom(ctx context.Context, id string, spec Spec) (*Instance, error) {
	from, err := f.get(id)
	if err != nil {
		return nil, err
	}
	if err := from.whole(ctx); err != nil {
		return nil, err
	}
	disk, err := openRegular(from.layout.hostPath("rootfs.ext4"))
	if err != nil {
		return nil, fmt.Errorf("runtime/firecracker: %w", err)
	}
	defer disk.Close()
	st, err := disk.Stat()
	if err != nil {
		return nil, err
	}
	return f.bootOn(ctx, spec, false, func(dst string) error {
		out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
		if err != nil {
			return err
		}
		defer out.Close()
		if _, err := snapshot.CopyFile(out, disk); err != nil {
			return err
		}
		if want := effectiveDiskMiB(spec); int64(want)<<20 < st.Size() {
			var as *syscall.Credential
			if l := f.layout(spec.ID); l.jailed {
				uid, gid := f.jailIDs(spec.ID)
				as = &syscall.Credential{Uid: uint32(uid), Gid: uint32(gid)}
				if err := out.Chown(uid, gid); err != nil {
					return err
				}
			}
			if err := shrinkExt4(ctx, out, want, as); err != nil {
				return err
			}
		}
		return out.Close()
	})
}

// shrinkTimeout is for each of the two programs.
const shrinkTimeout = 30 * time.Minute

// shrinkExt4 cuts an ext4 image to diskMiB, with the programs of e2fsprogs: the
// kernel can only grow one that is mounted. The sandbox wrote the image, so they
// read it as the user as, who has nothing else.
func shrinkExt4(ctx context.Context, image *os.File, diskMiB int, as *syscall.Credential) error {
	fsck, err := findTool("e2fsck")
	if err != nil {
		return err
	}
	resize, err := findTool("resize2fs")
	if err != nil {
		return err
	}
	run := func(bin string, args ...string) (int, string, error) {
		ctx, cancel := context.WithTimeout(ctx, shrinkTimeout)
		defer cancel()
		cmd := exec.CommandContext(ctx, bin, args...)
		cmd.Env = []string{"LC_ALL=C", "PATH=/usr/sbin:/usr/bin:/sbin:/bin"}
		cmd.Dir = "/"
		cmd.ExtraFiles = []*os.File{image} // 3: that user can't walk to its path
		if as != nil {
			cmd.SysProcAttr = &syscall.SysProcAttr{Credential: as}
		}
		out, err := cmd.CombinedOutput()
		if ctx.Err() != nil {
			return -1, "", ctx.Err()
		}
		var ee *exec.ExitError
		if err != nil && !errors.As(err, &ee) {
			return -1, "", fmt.Errorf("%s: %w", filepath.Base(bin), err)
		}
		return cmd.ProcessState.ExitCode(), lastLine(string(out)), nil
	}
	const fd = "/proc/self/fd/3"
	// It also replays the journal. 1 is a filesystem that had errors and has none now.
	code, said, err := run(fsck, "-f", "-y", fd)
	if err != nil {
		return err
	}
	if code != 0 && code != 1 {
		return &ShrinkError{"its filesystem has errors that e2fsck can't correct: " + said}
	}
	if code, said, err = run(resize, fd, fmt.Sprintf("%dM", diskMiB)); err != nil {
		return err
	}
	if code != 0 {
		return &ShrinkError{"resize2fs: " + said}
	}
	return image.Truncate(int64(diskMiB) << 20)
}

func findTool(name string) (string, error) {
	if goruntime.GOOS != "linux" {
		return "", &ShrinkError{"that works only on a Linux server"}
	}
	if p, err := exec.LookPath(name); err == nil {
		return p, nil
	}
	for _, dir := range []string{"/usr/sbin", "/sbin"} { // not in every PATH
		if p, err := exec.LookPath(filepath.Join(dir, name)); err == nil {
			return p, nil
		}
	}
	return "", &ShrinkError{"the server has no " + name + ": install e2fsprogs there"}
}

func lastLine(s string) string {
	s = strings.TrimSpace(strings.ToValidUTF8(s, ""))
	s = s[strings.LastIndexByte(s, '\n')+1:]
	if len(s) > 200 {
		s = strings.ToValidUTF8(s[:200], "")
	}
	return cmp.Or(s, "it gave no reason")
}

var _ Resizer = (*Firecracker)(nil)
