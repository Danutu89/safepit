package main

import (
	"os"
	"runtime"
	"sync"
	"syscall"
)

// diskFlush makes files durable, those of several callers at once.
//
// On macOS fsync only hands a file to the disk, which may keep it in a cache of
// its own; what empties that (F_FULLFSYNC, which File.Sync does) takes some
// milliseconds, one after the other. It covers all that was handed to the same
// disk before it began, so those that wait at the same time share one.
type diskFlush struct {
	mu           sync.Mutex
	changed      *sync.Cond
	dev          int64 // of the files that share
	running      bool
	begun, ended int // how many of them; ended leaves out those that failed
	coming       int // files that a flush waits for
}

// comingFile is a file that is being written from memory, which takes no time.
// A flush waits for it: begun at once, it would hold up what is written beside
// it, and so do little more than one file, and the next one too.
type comingFile struct {
	d    *diskFlush
	here bool
}

func (d *diskFlush) expect() *comingFile {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.coming++
	return &comingFile{d: d}
}

// arrive is called with the lock held.
func (c *comingFile) arrive() {
	if c == nil || c.here {
		return
	}
	c.here = true
	if c.d.coming--; c.d.coming == 0 {
		c.d.changed.Broadcast()
	}
}

// done is for a file that may have failed on its way.
func (c *comingFile) done() {
	c.d.mu.Lock()
	defer c.d.mu.Unlock()
	c.arrive()
}

func newDiskFlush(dir os.FileInfo) *diskFlush {
	d := &diskFlush{dev: device(dir)}
	d.changed = sync.NewCond(&d.mu)
	return d
}

func device(info os.FileInfo) int64 {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		return int64(st.Dev)
	}
	return -1
}

// sync returns when what was written to f outlasts a power cut, like f.Sync. c
// is f, if that was expected.
func (d *diskFlush) sync(f *os.File, c *comingFile) error {
	if runtime.GOOS != "darwin" {
		return f.Sync()
	}
	if info, err := f.Stat(); err != nil || device(info) != d.dev {
		return f.Sync()
	}
	if err := syscall.Fsync(int(f.Fd())); err != nil {
		return f.Sync()
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	next := d.begun + 1 // the one under way began too early
	c.arrive()
	for d.ended < next {
		if d.running || d.coming > 0 {
			d.changed.Wait()
			continue
		}
		d.running = true
		d.begun++
		n := d.begun
		d.mu.Unlock()
		err := f.Sync()
		d.mu.Lock()
		d.running = false
		d.changed.Broadcast()
		if err != nil {
			return err // the others try on their own
		}
		d.ended = n
	}
	return nil
}
