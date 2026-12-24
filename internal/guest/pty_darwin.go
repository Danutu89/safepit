package guest

import (
	"fmt"
	"os"
	"runtime"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

func openPTY() (master, slave *os.File, err error) {
	return openMaster("/dev/ptmx", func(fd int) (string, error) {
		if err := unix.IoctlSetInt(fd, unix.TIOCPTYGRANT, 0); err != nil {
			return "", fmt.Errorf("grant: %w", err)
		}
		if err := unix.IoctlSetInt(fd, unix.TIOCPTYUNLK, 0); err != nil {
			return "", fmt.Errorf("unlock: %w", err)
		}
		var st unix.Stat_t
		if err := unix.Fstat(fd, &st); err != nil {
			return "", err
		}
		return fmt.Sprintf("/dev/ttys%03d", unix.Minor(uint64(st.Rdev))), nil
	})
}

// blockUntilExit returns once pid, a child, has exited; it stays to be reaped.
// As the os package does it: neither syscall nor x/sys has waitid here.
func blockUntilExit(pid int) {
	const pPID = 1
	var siginfo [16]uint64
	for {
		_, _, e := syscall.Syscall6(syscall.SYS_WAITID, pPID, uintptr(pid), uintptr(unsafe.Pointer(&siginfo[0])), syscall.WEXITED|syscall.WNOWAIT, 0, 0)
		runtime.KeepAlive(&siginfo)
		if e != syscall.EINTR {
			return
		}
	}
}
