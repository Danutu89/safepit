package main

import (
	"os"

	"golang.org/x/sys/unix"
)

// dropFromCache has the next read of f, which is on the disk, come from there.
func dropFromCache(f *os.File) { _ = unix.Fadvise(int(f.Fd()), 0, 0, unix.FADV_DONTNEED) }
