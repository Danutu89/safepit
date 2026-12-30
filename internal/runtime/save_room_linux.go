package runtime

import (
	"os"

	"golang.org/x/sys/unix"
)

// dropCache frees the memory of a file that is on the disk. The kernel can take
// seconds for that by itself.
func dropCache(fh *os.File) {
	_ = unix.Fadvise(int(fh.Fd()), 0, 0, unix.FADV_DONTNEED)
}
