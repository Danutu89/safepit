package guest

import (
	"os"
	"path/filepath"
	"strconv"
	"syscall"

	"golang.org/x/sys/unix"
)

// openElsewhere returns those of the files that another process has open, as a
// daemon that left the process group of its command may. It looks at every open
// file of every process, once for all of them.
func openElsewhere(files []*os.File) map[*os.File]bool {
	type inode struct{ dev, ino uint64 }
	want := map[inode]*os.File{}
	for _, f := range files {
		if fi, err := f.Stat(); err == nil {
			if st, ok := fi.Sys().(*syscall.Stat_t); ok {
				want[inode{uint64(st.Dev), st.Ino}] = f
			}
		}
	}
	open := map[*os.File]bool{}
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
			if unix.Stat(filepath.Join(dir, fd.Name()), &st) == nil {
				if f := want[inode{uint64(st.Dev), st.Ino}]; f != nil {
					open[f] = true
				}
			}
		}
	}
	return open
}
