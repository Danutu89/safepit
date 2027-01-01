//go:build darwin

package doctor

import (
	"strings"

	"golang.org/x/sys/unix"
)

func statFS(path string) (int64, string, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return 0, "", err
	}
	free := int64(st.Bavail * uint64(st.Bsize))
	name := strings.ToLower(strings.TrimRight(string(st.Fstypename[:]), "\x00"))
	return free, name, nil
}

func writeback(string) WritebackState { return WritebackState{} }
