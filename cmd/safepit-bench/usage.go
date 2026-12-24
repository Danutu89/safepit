package main

import (
	goruntime "runtime"
	"syscall"
	"time"
)

// counters are the server's resource counters since it started, except for
// the memory figures, which are of this moment.
type counters struct {
	// CPUMicros is the CPU of the server process and of the children it has
	// waited for (runsc, a command of the local runtime).
	CPUMicros int64 `json:"cpu_us"`
	Mallocs   int64 `json:"mallocs"`
	AllocB    int64 `json:"alloc_bytes"`
	// DiskWritten is what the server, those children and the live processes of
	// its sandboxes caused to be written. A runsc or VMM that has exited since
	// is missing. -1: the system does not say.
	DiskWritten int64 `json:"disk_written"`
	RSS         int64 `json:"rss"`
	// SandboxRSS is the proportional memory of the processes of the sandboxes.
	SandboxRSS int64 `json:"sandbox_rss"`
	HeapInuse  int64 `json:"heap_inuse"`
	Goroutines int   `json:"goroutines"`
}

func (c *counters) add(o counters) {
	c.CPUMicros += o.CPUMicros
	c.Mallocs += o.Mallocs
	c.AllocB += o.AllocB
	c.DiskWritten += o.DiskWritten
	c.RSS += o.RSS
	c.SandboxRSS += o.SandboxRSS
	c.HeapInuse += o.HeapInuse
	c.Goroutines += o.Goroutines
}

func readUsage(dataDir string, gc bool) (counters, error) {
	if gc {
		// Two cycles: what sync.Pool holds goes only in the second.
		goruntime.GC()
		goruntime.GC()
	}
	var c counters
	var m goruntime.MemStats
	goruntime.ReadMemStats(&m)
	c.Mallocs, c.AllocB, c.HeapInuse = int64(m.Mallocs), int64(m.TotalAlloc), int64(m.HeapInuse)
	c.Goroutines = goruntime.NumGoroutine()
	var err error
	if c.CPUMicros, err = cpuMicros(); err != nil {
		return c, err
	}
	return c, readProcess(&c, dataDir)
}

// cpuMicros is the CPU time of this process and the children it waited for.
func cpuMicros() (int64, error) {
	var total time.Duration
	for _, who := range []int{syscall.RUSAGE_SELF, syscall.RUSAGE_CHILDREN} {
		var ru syscall.Rusage
		if err := syscall.Getrusage(who, &ru); err != nil {
			return 0, err
		}
		total += time.Duration(ru.Utime.Nano() + ru.Stime.Nano())
	}
	return total.Microseconds(), nil
}
