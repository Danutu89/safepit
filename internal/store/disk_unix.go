//go:build linux || darwin

package store

import "syscall"

// freeDisk is how many bytes this user can still write in dir.
var freeDisk = func(dir string) (uint64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, err
	}
	return st.Bavail * uint64(st.Bsize), nil
}
