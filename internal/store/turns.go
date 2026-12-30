//go:build unix

package store

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// turns lets the processes that write to one SQLite file take turns. SQLite has
// no line for its write lock: who finds it taken looks again every 100 ms after
// a while, and a busy process has it back within microseconds, so another one
// could wait for seconds. Here a process holds the file "turn" while it writes,
// and after turnTime it lines up for the next one: "next" is held by who is
// first in that line, so nobody gets past it.
//
// It is only manners. SQLite's own lock still decides who writes. A process that
// gets no turn, or cannot lock the files, writes as if there were none, and so
// does an older version that doesn't know them.
type turns struct {
	next, turn *os.File

	since time.Time     // when this process's turn began
	wait  time.Duration // how long to line up
}

const (
	turnTime = 5 * time.Millisecond
	turnLook = 200 * time.Microsecond
	// turnWait is how long a process that is stopped in its turn can hold up
	// the others. Until they get a turn again they wait only turnTime each.
	turnWait = time.Second
)

// openTurns returns nil where there is nothing to lock, as in a directory that
// can only be read.
func openTurns(path string) *turns {
	// As SQLite does for -wal: every name of the database has the same files.
	if p, err := filepath.EvalSymlinks(path); err == nil {
		path = p
	}
	next, err := openTurnFile(path, "-next")
	if err != nil {
		return nil
	}
	turn, err := openTurnFile(path, "-turn")
	if err != nil {
		next.Close()
		return nil
	}
	return &turns{next: next, turn: turn, wait: turnWait}
}

// openTurnFile makes what is missing with the owner of the database: root may
// run a command before the server that has to open the file too.
func openTurnFile(path, end string) (*os.File, error) {
	f, err := os.OpenFile(path+end, os.O_RDWR|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
	if errors.Is(err, os.ErrExist) {
		return os.OpenFile(path+end, os.O_RDWR|syscall.O_NOFOLLOW, 0)
	}
	if err == nil && os.Geteuid() == 0 {
		if fi, err := os.Stat(path); err == nil {
			if st, ok := fi.Sys().(*syscall.Stat_t); ok {
				f.Chown(int(st.Uid), int(st.Gid))
			}
		}
	}
	return f, err
}

func (t *turns) close() {
	if t != nil {
		t.next.Close()
		t.turn.Close()
	}
}

// take waits for a turn, and returns what lets the others have one.
func (t *turns) take() (end func()) {
	if t == nil {
		return func() {}
	}
	begin := time.Now()
	if begin.Sub(t.since) >= turnTime || !lockUntil(t.turn, begin) {
		until, ok := begin.Add(t.wait), false
		if lockUntil(t.next, until) {
			ok = lockUntil(t.turn, until)
			flock(t.next, syscall.LOCK_UN)
		}
		if !ok {
			t.wait = turnTime
			return func() {}
		}
		t.since, t.wait = time.Now(), turnWait
	}
	return func() { flock(t.turn, syscall.LOCK_UN) }
}

func lockUntil(f *os.File, until time.Time) bool {
	for {
		err := flock(f, syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return true
		}
		if err != syscall.EWOULDBLOCK && err != syscall.EINTR || !time.Now().Before(until) {
			return false
		}
		time.Sleep(turnLook)
	}
}

// flock doesn't touch the descriptor of a file that close has closed.
func flock(f *os.File, how int) error {
	c, err := f.SyscallConn()
	if err != nil {
		return err
	}
	if cerr := c.Control(func(fd uintptr) { err = syscall.Flock(int(fd), how) }); cerr != nil {
		return cerr
	}
	return err
}
