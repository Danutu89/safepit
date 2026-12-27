package guest

import (
	"os"
	"path/filepath"
	"strconv"
	"syscall"

	"golang.org/x/sys/unix"
)

// openElsewhere reports whether another process has the file open, as a daemon
// that left the process group of its command may.
func openElsewhere(f *os.File) bool {
	fi, err := f.Stat()
	if err != nil {
		return false
	}
	want, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return false
	}
	self := os.Getpid()
	for _, p := range listProcs() {
		if p.pid == self {
			continue
		}
		dir := filepath.Join("/proc", strconv.Itoa(p.pid), "fd")
		fds, err := os.ReadDir(dir)
		if err != nil {
			continue // exited, or another user's
		}
		for _, fd := range fds {
			var st unix.Stat_t
			if unix.Stat(filepath.Join(dir, fd.Name()), &st) == nil && st.Ino == want.Ino && uint64(st.Dev) == uint64(want.Dev) {
				return true
			}
		}
	}
	return false
}
