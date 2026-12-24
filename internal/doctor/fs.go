package doctor

import "fmt"

func fmtMagic(magic uint64) string {
	return fmt.Sprintf("fs-0x%x", magic)
}

// reflinkForFS only answers yes or no when the filesystem type is enough to
// tell without guessing (no probing writes). XFS can have reflink disabled
// per filesystem, so it stays unknown.
func reflinkForFS(fs string) ReflinkState {
	st := ReflinkState{Filesystem: fs}
	switch fs {
	case "btrfs", "bcachefs", "apfs":
		st.Known, st.Supported = true, true
	case "ext4", "tmpfs", "vfat":
		st.Known, st.Supported = true, false
	}
	return st
}
