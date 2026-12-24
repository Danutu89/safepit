package guest

import (
	"errors"
	"fmt"
	"io/fs"
	"os"

	"golang.org/x/sys/unix"
)

func openPTY() (master, slave *os.File, err error) {
	name := func(fd int) (string, error) {
		if err := unix.IoctlSetPointerInt(fd, unix.TIOCSPTLCK, 0); err != nil {
			return "", fmt.Errorf("unlock: %w", err)
		}
		n, err := unix.IoctlGetInt(fd, unix.TIOCGPTN)
		return fmt.Sprintf("/dev/pts/%d", n), err
	}
	master, slave, err = openMaster("/dev/ptmx", name)
	if errors.Is(err, fs.ErrNotExist) {
		return openMaster("/dev/pts/ptmx", name)
	}
	return master, slave, err
}

// blockUntilExit returns once pid, a child, has exited; it stays to be reaped.
func blockUntilExit(pid int) {
	for unix.Waitid(unix.P_PID, pid, nil, unix.WEXITED|unix.WNOWAIT, nil) == unix.EINTR {
	}
}
