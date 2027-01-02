package runtime

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"time"
)

// CPULimiter is implemented by runtimes whose sandboxes can get fewer vCPUs
// while they run. The guest goes on seeing all of them.
type CPULimiter interface {
	// CPUUsed is the CPU time that a sandbox took since it booted here.
	CPUUsed(id string) (time.Duration, error)
	// LimitCPU has a sandbox use at most that many vCPUs until it boots again,
	// when it has all of its own.
	LimitCPU(id string, vcpus float64) error
}

// ErrNoCPULimit is the error of a CPULimiter that can't limit on this machine.
var ErrNoCPULimit = errors.New("runtime: sandboxes have no cgroup v2 of their own here, so their CPUs can't be limited")

func (f *Firecracker) cpuCgroup(id string) (string, error) {
	in, err := f.get(id)
	if err != nil {
		return "", err
	}
	if !in.layout.jailed {
		return "", ErrNoCPULimit
	}
	return f.cgroup(id), nil
}

// CPUUsed implements CPULimiter.
func (f *Firecracker) CPUUsed(id string) (time.Duration, error) {
	dir, err := f.cpuCgroup(id)
	if err != nil {
		return 0, err
	}
	return cgroupCPU(dir)
}

// LimitCPU implements CPULimiter.
func (f *Firecracker) LimitCPU(id string, vcpus float64) error {
	dir, err := f.cpuCgroup(id)
	if err != nil {
		return err
	}
	return limitCgroupCPU(dir, vcpus)
}

func (g *GVisor) cpuCgroup(id string) (string, error) {
	if _, err := g.get(id); err != nil {
		return "", err
	}
	dir, v2 := g.cgroup(id)
	if !v2 {
		return "", ErrNoCPULimit
	}
	return dir, nil
}

// CPUUsed implements CPULimiter.
func (g *GVisor) CPUUsed(id string) (time.Duration, error) {
	dir, err := g.cpuCgroup(id)
	if err != nil {
		return 0, err
	}
	return cgroupCPU(dir)
}

// LimitCPU implements CPULimiter.
func (g *GVisor) LimitCPU(id string, vcpus float64) error {
	dir, err := g.cpuCgroup(id)
	if err != nil {
		return err
	}
	return limitCgroupCPU(dir, vcpus)
}

func cgroupCPU(dir string) (time.Duration, error) {
	b, err := os.ReadFile(filepath.Join(dir, "cpu.stat"))
	if err != nil {
		return 0, err
	}
	for line := range bytes.Lines(b) {
		if v, ok := bytes.CutPrefix(line, []byte("usage_usec ")); ok {
			us, err := strconv.ParseInt(string(bytes.TrimSpace(v)), 10, 64)
			return time.Duration(us) * time.Microsecond, err
		}
	}
	return 0, fmt.Errorf("runtime: %s/cpu.stat has no usage_usec", dir)
}

// cpuWeight is the cpu.weight of a sandbox. 2 vCPUs have the kernel's default,
// which is what the VMs of older nodes go on with.
func cpuWeight(vcpus int) int { return 50 * vcpus }

// limitCgroupCPU writes cpu.max only when it is another one: the kernel begins a
// new period with each write.
func limitCgroupCPU(dir string, vcpus float64) error {
	path := filepath.Join(dir, "cpu.max")
	want := fmt.Sprintf("%d %d", int64(math.Round(vcpus*fcCgroupCPUPerV)), fcCgroupPeriod)
	has, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if string(bytes.TrimSpace(has)) == want {
		return nil
	}
	return writeCgroup(path, want)
}
