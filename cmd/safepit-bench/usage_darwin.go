package main

import (
	"os"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// readProcess fills in what macOS says about this process: proc_pid_rusage(3)
// with RUSAGE_INFO_V2. Sandboxes have no processes of their own here (the
// local runtime runs the agent inside the server).
func readProcess(c *counters, _ string) error {
	const (
		callPIDRusage = 9
		flavorV2      = 2
		resident      = 2 + 6      // words: a uuid, then the counters
		diskWritten   = 2 + 17     // ri_diskio_byteswritten
		words         = 2 + 18 + 4 // with room to spare
	)
	var buf [words]uint64
	if _, _, errno := syscall.Syscall6(unix.SYS_PROC_INFO, callPIDRusage, uintptr(os.Getpid()), flavorV2, 0,
		uintptr(unsafe.Pointer(&buf)), 0); errno != 0 {
		return errno
	}
	c.RSS, c.DiskWritten = int64(buf[resident]), int64(buf[diskWritten])
	return nil
}

// groupCPU and groupWritten exist only where there are cgroups.
func groupCPU() (int64, bool)           { return 0, false }
func groupWritten(string) (int64, bool) { return 0, false }

func cpuModel() string {
	s, _ := unix.Sysctl("machdep.cpu.brand_string")
	return s
}

func memTotal() uint64 {
	n, _ := unix.SysctlUint64("hw.memsize")
	return n
}

func loadAvg() float64 {
	raw, err := unix.SysctlRaw("vm.loadavg")
	if err != nil || len(raw) < 24 {
		return -1
	}
	load := *(*uint32)(unsafe.Pointer(&raw[0]))
	scale := *(*int64)(unsafe.Pointer(&raw[16]))
	return float64(load) / float64(scale)
}
