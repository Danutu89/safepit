package snapshot

import (
	"os"
	"syscall"
)

// fallbackCacheBytes is the limit of the cache when the size of its disk can't
// be read.
const fallbackCacheBytes = 10 << 30

// defaultCacheBytes is the limit of the cache unless the operator sets one: a
// tenth of the disk it is on. A small cache costs only a second download: the
// file just asked for always fits, and a running VM keeps its own link to what
// it was restored from.
func defaultCacheBytes(dir string) int64 {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return fallbackCacheBytes
	}
	if n := int64(st.Blocks) * int64(st.Bsize) / 10; n > 0 {
		return n
	}
	return fallbackCacheBytes
}

// diskUsage is how much of the disk a file takes: less than its size when it
// has holes, as the memory and the disk of a sandbox do.
func diskUsage(fi os.FileInfo) int64 {
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		return min(fi.Size(), int64(st.Blocks)*512)
	}
	return fi.Size()
}
