package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

func readProcess(c *counters, dataDir string) error {
	self := os.Getpid()
	c.RSS = procField("/proc/self/smaps_rollup", "Rss:") * 1024
	c.DiskWritten = procField("/proc/self/io", "write_bytes:")
	for _, pid := range sandboxProcs(self, dataDir) {
		dir := fmt.Sprintf("/proc/%d/", pid)
		if n := procField(dir+"smaps_rollup", "Pss:"); n > 0 {
			c.SandboxRSS += n * 1024
		}
		if n := procField(dir+"io", "write_bytes:"); n > 0 && c.DiskWritten >= 0 {
			c.DiskWritten += n
		}
	}
	// A process leaves its count to whoever reaps it. For a sandbox runsc
	// detached that is init, not the server: without it the count goes back
	// when a sandbox ends, by all it ever wrote.
	if n := procField("/proc/1/io", "write_bytes:"); n > 0 && self != 1 && c.DiskWritten >= 0 {
		c.DiskWritten += n
	}
	return nil
}

// sandboxProcs are the descendants of the server and the processes that name
// its data directory: runsc detaches its sandboxes, which then belong to init.
func sandboxProcs(self int, dataDir string) []int {
	stats, _ := filepath.Glob("/proc/[0-9]*/stat")
	parent := map[int]int{}
	named := map[int]bool{}
	for _, f := range stats {
		pid, _ := strconv.Atoi(filepath.Base(filepath.Dir(f)))
		b, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		// pid (comm) state ppid …; comm may hold anything, the last ')' ends it.
		if fields := strings.Fields(string(b[bytes.LastIndexByte(b, ')')+1:])); len(fields) > 1 {
			parent[pid], _ = strconv.Atoi(fields[1])
		}
		cmd, _ := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
		named[pid] = dataDir != "" && bytes.Contains(cmd, []byte(dataDir)) && !bytes.Contains(cmd, []byte("safepit-bench"))
	}
	var out []int
	for pid := range parent {
		for p := pid; p > 0; p = parent[p] {
			if pid != self && (parent[p] == self || named[p]) {
				out = append(out, pid)
				break
			}
		}
	}
	return out
}

// procField reads "Name:  123 kB" from a file of /proc, -1 if it is not there.
func procField(file, name string) int64 {
	b, err := os.ReadFile(file)
	if err != nil {
		return -1
	}
	for line := range strings.Lines(string(b)) {
		if rest, ok := strings.CutPrefix(line, name); ok {
			if n, err := strconv.ParseInt(strings.Fields(rest)[0], 10, 64); err == nil {
				return n
			}
		}
	}
	return -1
}

// groupCPU is the CPU of everything in this container (or machine), in
// microseconds: also of sandbox processes that are gone.
func groupCPU() (int64, bool) {
	b, err := os.ReadFile("/sys/fs/cgroup/cpu.stat")
	if err != nil {
		return 0, false
	}
	rest, ok := strings.CutPrefix(string(b), "usage_usec ")
	if !ok {
		return 0, false
	}
	n, err := strconv.ParseInt(strings.Fields(rest)[0], 10, 64)
	return n, err == nil
}

// groupWritten is what this container wrote to block devices, after flushing
// the file system of dir.
func groupWritten(dir string) (int64, bool) {
	d, err := os.Open(dir)
	if err != nil {
		return 0, false
	}
	defer d.Close()
	unix.Syncfs(int(d.Fd()))
	b, err := os.ReadFile("/sys/fs/cgroup/io.stat")
	if err != nil {
		return 0, false
	}
	// The same bytes appear under each layer (loop, dm, disk): the largest
	// device is the closest to what was written once.
	var most int64
	for _, f := range strings.Fields(string(b)) {
		if v, ok := strings.CutPrefix(f, "wbytes="); ok {
			n, _ := strconv.ParseInt(v, 10, 64)
			most = max(most, n)
		}
	}
	return most, len(b) > 0
}

func cpuModel() string {
	b, _ := os.ReadFile("/proc/cpuinfo")
	for line := range strings.Lines(string(b)) {
		if k, v, ok := strings.Cut(line, ":"); ok && strings.TrimSpace(k) == "model name" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func memTotal() uint64 { return uint64(max(procField("/proc/meminfo", "MemTotal:"), 0)) * 1024 }

func loadAvg() float64 {
	b, err := os.ReadFile("/proc/loadavg")
	if err != nil {
		return -1
	}
	f, _ := strconv.ParseFloat(strings.Fields(string(b))[0], 64)
	return f
}
