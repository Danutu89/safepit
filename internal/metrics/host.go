package metrics

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// AddHost adds what the machine of a node has and what of it is in use, by
// whatever runs there. dataDir is where the disks of the sandboxes are. What this
// system doesn't tell is not there: the memory, the CPU time and the network are
// only known on Linux. portMbps is the speed of its port by the word of its
// operator, which counts more than the machine's; 0: they didn't say.
func AddHost(r *Registry, dataDir string, portMbps int) { addHost(r, dataDir, portMbps, "/") }

func addHost(r *Registry, dataDir string, portMbps int, root string) {
	if r == nil {
		return
	}
	memTotal := r.Gauge("safepit_node_memory_total_bytes", "Memory of the machine.")
	memFree := r.Gauge("safepit_node_memory_available_bytes", "Memory of the machine that is still available.")
	cpus := r.Gauge("safepit_node_cpus", "CPUs of the machine.")
	cpu := r.MachineCounter("safepit_node_cpu_seconds_total", "CPU time of the machine.", Label{"mode", []string{"busy", "idle"}})
	diskTotal := r.Gauge("safepit_node_disk_total_bytes", "Size of the disk that --data-dir is on.")
	diskFree := r.Gauge("safepit_node_disk_available_bytes", "What is still available on it.")
	net := r.MachineCounter("safepit_node_network_bytes_total", "Traffic of the machine's ports to the network.", direction)
	speed := r.Gauge("safepit_node_network_speed_bytes_per_second", "Speed of those ports: --port-speed, or what the machine says; not there when nobody does, as in many VMs.")
	cpus.Set(float64(runtime.NumCPU()))
	if portMbps > 0 {
		speed.Set(float64(portMbps) * 1e6 / 8)
	}
	r.OnScrape(func(context.Context) {
		mem := lines(filepath.Join(root, "proc/meminfo"))
		for name, g := range map[string]*Gauges{"MemTotal:": memTotal, "MemAvailable:": memFree} {
			for _, f := range mem {
				if len(f) >= 2 && f[0] == name {
					if kb, err := strconv.ParseInt(f[1], 10, 64); err == nil {
						g.Set(float64(kb << 10))
					}
				}
			}
		}
		if busy, idle, ok := cpuSeconds(lines(filepath.Join(root, "proc/stat"))); ok {
			cpu.Set(busy, "busy")
			cpu.Set(idle, "idle")
		}
		var st unix.Statfs_t
		if unix.Statfs(dataDir, &st) == nil {
			diskTotal.Set(float64(st.Blocks) * float64(st.Bsize))
			diskFree.Set(float64(st.Bavail) * float64(st.Bsize))
		}
		if in, out, bps, ok := ports(root); ok {
			net.Set(in, "in")
			net.Set(out, "out")
			if portMbps > 0 {
				return
			}
			if speed.Forget(); bps > 0 {
				speed.Set(bps)
			}
		}
	})
}

func lines(path string) (out [][]string) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	for l := range strings.Lines(string(b)) {
		out = append(out, strings.Fields(l))
	}
	return out
}

// userHz is the unit of /proc/stat on every architecture that Safepit runs on.
const userHz = 100

func cpuSeconds(stat [][]string) (busy, idle float64, ok bool) {
	for _, f := range stat {
		if len(f) < 6 || f[0] != "cpu" {
			continue
		}
		// user nice system idle iowait irq softirq steal; those of guests are in
		// user already.
		for i, v := range f[1:min(len(f), 9)] {
			t, err := strconv.ParseFloat(v, 64)
			if err != nil {
				return 0, 0, false
			}
			if i == 3 || i == 4 {
				idle += t / userHz
			} else {
				busy += t / userHz
			}
		}
		return busy, idle, true
	}
	return 0, 0, false
}

// ports sums up the interfaces with a default route: the others lead to
// containers and VMs, whose traffic to the network goes through these too. The
// speed is 0 when one of them doesn't say it.
func ports(root string) (in, out, speed float64, ok bool) {
	var names []string
	for _, f := range lines(filepath.Join(root, "proc/net/route")) {
		if len(f) > 7 && f[1] == "00000000" && f[7] == "00000000" {
			names = append(names, f[0])
		}
	}
	for _, f := range lines(filepath.Join(root, "proc/net/ipv6_route")) {
		// The kernel's own unreachable route is on lo.
		if len(f) == 10 && f[0] == strings.Repeat("0", 32) && f[1] == "00" && f[9] != "lo" {
			names = append(names, f[9])
		}
	}
	slices.Sort(names)
	names = slices.Compact(names)
	known := true
	for _, f := range lines(filepath.Join(root, "proc/net/dev")) {
		// A long counter may follow the colon at once.
		name, rest, found := strings.Cut(strings.Join(f, " "), ":")
		if !found || !slices.Contains(names, name) {
			continue
		}
		v := strings.Fields(rest)
		if len(v) < 9 {
			continue
		}
		rx, err1 := strconv.ParseFloat(v[0], 64)
		tx, err2 := strconv.ParseFloat(v[8], 64)
		if err1 != nil || err2 != nil {
			continue
		}
		in, out, ok = in+rx, out+tx, true
		b, err := os.ReadFile(filepath.Join(root, "sys/class/net", name, "speed"))
		mbit, perr := strconv.ParseFloat(strings.TrimSpace(string(b)), 64)
		if err != nil || perr != nil || mbit <= 0 {
			known = false
			continue
		}
		speed += mbit * 1e6 / 8
	}
	if !known {
		speed = 0
	}
	return in, out, speed, ok
}
