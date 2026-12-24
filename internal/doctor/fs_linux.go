//go:build linux

package doctor

import "golang.org/x/sys/unix"

const (
	magicExt2     = 0xEF53
	magicBtrfs    = 0x9123683E
	magicXFS      = 0x58465342
	magicBcachefs = 0xCA451A4E
	magicAPFS     = 0x1A2B3C4D
	magicTmpfs    = 0x01021994
	magicOverlay  = 0x794C7630
	magicZFS      = 0x2FC12FC1
	magicNFS      = 0x6969
	magicFUSE     = 0x65735546
	magicMSDOS    = 0x4D44
)

func statFS(path string) (int64, string, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return 0, "", err
	}
	free := int64(uint64(st.Bavail) * uint64(st.Bsize))
	return free, fsName(uint64(st.Type) & 0xffffffff), nil
}

func fsName(magic uint64) string {
	switch magic {
	case magicExt2:
		return "ext4"
	case magicBtrfs:
		return "btrfs"
	case magicXFS:
		return "xfs"
	case magicBcachefs:
		return "bcachefs"
	case magicAPFS:
		return "apfs"
	case magicTmpfs:
		return "tmpfs"
	case magicOverlay:
		return "overlayfs"
	case magicZFS:
		return "zfs"
	case magicNFS:
		return "nfs"
	case magicFUSE:
		return "fuse"
	case magicMSDOS:
		return "vfat"
	}
	return fmtMagic(magic)
}
