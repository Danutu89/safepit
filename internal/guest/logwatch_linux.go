package guest

import (
	"os"
	"strconv"
	"sync/atomic"

	"golang.org/x/sys/unix"
)

// inotifyLogs is a logWatch.
type inotifyLogs struct {
	f    *os.File
	dead atomic.Bool // nobody reads it any more
}

// newLogWatch returns nil where the kernel has no inotify, or no more of it.
func newLogWatch(wake func()) logWatch {
	fd, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
	if err != nil {
		return nil
	}
	w := &inotifyLogs{f: os.NewFile(uintptr(fd), "inotify")}
	go func() {
		// Which log it was doesn't matter: a look is at all of them.
		buf := make([]byte, 4<<10)
		for {
			_, err := w.f.Read(buf)
			if err != nil {
				w.dead.Store(true)
			}
			wake()
			if err != nil {
				return
			}
		}
	}()
	return w
}

// arm watches the file that is open and not its path, where the sandbox may put
// anything else. A file that is watched already isn't watched twice.
func (w *inotifyLogs) arm(l *os.File) bool {
	in, err := w.f.SyscallConn()
	if err != nil {
		return false
	}
	log, err := l.SyscallConn()
	if err != nil {
		return false
	}
	ok := false
	_ = in.Control(func(in uintptr) {
		_ = log.Control(func(log uintptr) {
			_, err := unix.InotifyAddWatch(int(in), "/proc/self/fd/"+strconv.Itoa(int(log)), unix.IN_MODIFY|unix.IN_ONESHOT)
			ok = err == nil
		})
	})
	return ok && !w.dead.Load()
}

func (w *inotifyLogs) close() { w.f.Close() }
