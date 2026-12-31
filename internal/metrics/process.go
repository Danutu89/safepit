package metrics

import (
	"context"
	"os"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// AddProcess adds what this process takes of its machine, under the names that
// the clients of Prometheus have for it. The CPU time goes on from that of the
// processes that handed over; the rest is of this one alone.
func AddProcess(r *Registry, version string, since time.Time) {
	if r == nil {
		return
	}
	r.Gauge("safepit_build_info", "1, with the version of this process.", Label{"version", []string{version}}).Set(1, version)
	r.Gauge("process_start_time_seconds", "When this process started, in seconds since 1970.").Set(float64(since.UnixMilli()) / 1000)
	r.CounterFunc("process_cpu_seconds_total", "CPU time, the egress proxies and all that goes through this process included.", processCPU)
	goroutines := r.Gauge("go_goroutines", "Goroutines.")
	heap := r.Gauge("go_memstats_heap_inuse_bytes", "Memory of the Go heap in use.")
	memory := r.Gauge("process_resident_memory_bytes", "Resident memory.")
	open := r.Gauge("process_open_fds", "Open file descriptors.")
	limit := r.Gauge("process_max_fds", "How many file descriptors may be open.")
	r.OnScrape(func(context.Context) {
		goroutines.Set(float64(runtime.NumGoroutine()))
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		heap.Set(float64(m.HeapInuse))
		if b, err := os.ReadFile("/proc/self/statm"); err == nil {
			if f := strings.Fields(string(b)); len(f) > 1 {
				if pages, err := strconv.ParseInt(f[1], 10, 64); err == nil {
					memory.Set(float64(pages * int64(os.Getpagesize())))
				}
			}
		}
		for _, dir := range []string{"/proc/self/fd", "/dev/fd"} {
			if d, err := os.Open(dir); err == nil {
				names, err := d.Readdirnames(-1)
				d.Close()
				if err == nil {
					open.Set(float64(len(names) - 1)) // without d
					break
				}
			}
		}
		var l syscall.Rlimit
		if syscall.Getrlimit(syscall.RLIMIT_NOFILE, &l) == nil {
			limit.Set(float64(l.Cur))
		}
	})
}

func processCPU() float64 {
	var u syscall.Rusage
	if syscall.Getrusage(syscall.RUSAGE_SELF, &u) != nil {
		return 0
	}
	return time.Duration(u.Utime.Nano() + u.Stime.Nano()).Seconds()
}

// AddBackup adds when the backup last ended well: when the file stamp was last
// changed, which the backup does at its end.
func AddBackup(r *Registry, stamp string) {
	if r == nil || stamp == "" {
		return
	}
	at := r.Gauge("safepit_backup_timestamp_seconds", "When the last backup ended well, in seconds since 1970; 0 when none did (--backup-stamp).")
	r.OnScrape(func(context.Context) {
		var t float64
		if fi, err := os.Stat(stamp); err == nil {
			t = float64(fi.ModTime().Unix())
		}
		at.Set(t)
	})
}
