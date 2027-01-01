//go:build linux

package doctor

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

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

// loopMajor is the major number of loop devices.
const loopMajor = 7

// writeback reads the limits of /proc/sys/vm and, when dir is on a loop device,
// whether that one uses direct I/O.
func writeback(dir string) WritebackState {
	var wb WritebackState
	num := func(name string) int64 {
		b, err := os.ReadFile("/proc/sys/vm/" + name)
		if err != nil {
			return -1
		}
		v, err := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
		if err != nil {
			return -1
		}
		return v
	}
	if b := num("dirty_bytes"); b > 0 {
		wb.Known, wb.LimitBytes, wb.Sysctl = true, b, fmt.Sprintf("vm.dirty_bytes = %d", b)
	} else if r := num("dirty_ratio"); r >= 0 {
		if total := memTotal(); total > 0 {
			wb.Known, wb.LimitBytes, wb.Sysctl = true, total/100*r, fmt.Sprintf("vm.dirty_ratio = %d", r)
		}
	}
	var st unix.Stat_t
	if dir == "" || unix.Stat(dir, &st) != nil || unix.Major(uint64(st.Dev)) != loopMajor {
		return wb
	}
	dev := fmt.Sprintf("/sys/dev/block/%d:%d", loopMajor, unix.Minor(uint64(st.Dev)))
	wb.Loop = fmt.Sprintf("loop%d", unix.Minor(uint64(st.Dev)))
	if p, err := filepath.EvalSymlinks(dev); err == nil {
		wb.Loop = filepath.Base(p)
	}
	if b, err := os.ReadFile(dev + "/loop/dio"); err == nil {
		wb.LoopKnown, wb.LoopDirectIO = true, strings.TrimSpace(string(b)) == "1"
	}
	return wb
}

func memTotal() int64 {
	b, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0
	}
	for line := range strings.Lines(string(b)) {
		if f := strings.Fields(line); len(f) == 3 && f[0] == "MemTotal:" && f[2] == "kB" {
			kb, _ := strconv.ParseInt(f[1], 10, 64)
			return kb << 10
		}
	}
	return 0
}
