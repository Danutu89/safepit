package guest

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

const mlockOnFault = 1 // MLOCK_ONFAULT, which x/sys/unix lacks

// LockProgram keeps in memory what this program has used of its own file, now and
// from now on. In a VM that has no memory left and no swap, the kernel drops the
// code of the running programs and reads it back, over and over. The agent would
// not get to run then, and the sandbox would answer nothing: not even an exec
// that ends the program that did it.
func LockProgram() error {
	exe, err := os.Readlink("/proc/self/exe")
	if err != nil {
		return err
	}
	maps, err := os.ReadFile("/proc/self/maps")
	if err != nil {
		return err
	}
	locked := false
	for line := range strings.Lines(string(maps)) {
		// 00400000-00a4d000 r-xp 00000000 fe:00 1234    /usr/sbin/guest-agent
		f := strings.Fields(line)
		if len(f) != 6 || f[5] != exe {
			continue
		}
		from, to, _ := strings.Cut(f[0], "-")
		start, err := strconv.ParseUint(from, 16, 64)
		if err != nil {
			return err
		}
		end, err := strconv.ParseUint(to, 16, 64)
		if err != nil {
			return err
		}
		if _, _, errno := unix.Syscall(unix.SYS_MLOCK2, uintptr(start), uintptr(end-start), mlockOnFault); errno != 0 {
			return fmt.Errorf("mlock: %w", errno)
		}
		locked = true
	}
	if !locked {
		return errors.New("its file is not in /proc/self/maps")
	}
	return nil
}
