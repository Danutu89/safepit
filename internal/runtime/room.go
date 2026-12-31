package runtime

import (
	"fmt"
	"os"
	goruntime "runtime"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/Danutu89/safepit/internal/proto"
)

// Room is what the machine has left for another sandbox.
type Room struct {
	DiskBytes   int64 // where the disks of the sandboxes are
	MemoryBytes int64 // -1 when not known

	// What the machine has in all; 0 when not known.
	TotalDisk, TotalMemory int64
	CPUs                   int
}

// Roomer is implemented by runtimes whose sandboxes share the machine's disk
// and memory without having them reserved: one that fills either harms the others.
type Roomer interface {
	Room() (Room, error)
}

// Room implements Roomer. The memory of ready VMs counts as free: they go when a
// sandbox needs it.
func (f *Firecracker) Room() (Room, error) {
	room, err := roomIn(f.DataDir)
	if room.MemoryBytes >= 0 {
		room.MemoryBytes += f.ready.heldMemory()
	}
	return room, err
}

// Room implements Roomer.
func (g *GVisor) Room() (Room, error) { return roomIn(g.DataDir) }

func roomIn(dir string) (Room, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		return Room{}, fmt.Errorf("runtime: free space of %s: %w", dir, err)
	}
	return Room{
		DiskBytes: int64(st.Bavail) * int64(st.Bsize), MemoryBytes: availableMemory("/proc/meminfo"),
		TotalDisk: int64(st.Blocks) * int64(st.Bsize), TotalMemory: max(meminfoBytes("/proc/meminfo", "MemTotal:"), 0),
		CPUs: goruntime.NumCPU(),
	}, nil
}

func availableMemory(meminfo string) int64 { return meminfoBytes(meminfo, "MemAvailable:") }

// meminfoBytes is a line of /proc/meminfo in bytes, or -1.
func meminfoBytes(meminfo, name string) int64 {
	b, err := os.ReadFile(meminfo)
	if err != nil {
		return -1
	}
	for line := range strings.Lines(string(b)) {
		if f := strings.Fields(line); len(f) == 3 && f[0] == name && f[2] == "kB" {
			if kb, err := strconv.ParseInt(f[1], 10, 64); err == nil {
				return kb << 10
			}
		}
	}
	return -1
}

// MemoryBytes is how much memory the guest of s has.
func (s Spec) MemoryBytes() int64 {
	if s.MemoryMiB > 0 {
		return int64(s.MemoryMiB) << 20
	}
	return proto.DefaultMemoryMiB << 20
}
