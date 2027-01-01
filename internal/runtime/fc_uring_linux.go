package runtime

import (
	"os"
	"strings"
	"unsafe"

	"golang.org/x/sys/unix"
)

// canUseIOUring reports whether a VMM may use io_uring here, as another user than
// root. Before Linux 5.12 the kernel's workers ran outside the cgroup of the VMM,
// and so outside of the sandbox's limits.
func canUseIOUring() bool {
	var u unix.Utsname
	if unix.Uname(&u) != nil || !versionAtLeast("Linux v"+unix.ByteSliceToString(u.Release[:]), 5, 12) {
		return false
	}
	// 1 leaves it to root and to one group, 2 to nobody. Older kernels have no such file.
	if b, err := os.ReadFile("/proc/sys/kernel/io_uring_disabled"); err == nil && strings.TrimSpace(string(b)) != "0" {
		return false
	}
	var params [120]byte // struct io_uring_params
	fd, _, errno := unix.Syscall(unix.SYS_IO_URING_SETUP, 1, uintptr(unsafe.Pointer(&params)), 0)
	if errno != 0 { // a kernel without it, or a container whose seccomp filter refuses it
		return false
	}
	unix.Close(int(fd))
	return true
}
