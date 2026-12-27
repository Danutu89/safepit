//go:build unix

package guest

import (
	"os"
	"syscall"
)

// fileUsage is how much space a file takes: less than its size when it has
// holes, as a log that its process writes at an offset of its own.
func fileUsage(fi os.FileInfo) int64 {
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && st.Blocks > 0 {
		return min(fi.Size(), st.Blocks*512)
	}
	return fi.Size()
}
