package runtime

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	goruntime "runtime"
	"strconv"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

// vCPUs and memory that change while a VM runs.
//
// Firecracker can't add a vCPU to a VM. So with Options.LiveMaxVCPUs a VM boots
// with more of them than its sandbox has: the guest's kernel leaves the others
// offline (maxcpus=), its agent brings them online or takes them offline later
// (POST /v1/system/cpus), and cpu.max of the VMM's cgroup is what the sandbox may
// use, whatever its guest does. Memory is in mem_hotplug.go.
//
// What a VM can be resized to is asked of its VMM each time: one that was
// restored, forked or adopted has what it booted with, on whatever node.
// Anything that can't be done like this needs a start from the disk, as before
// (Resizer.StartFrom).

// LiveResizer is implemented by runtimes that can change the vCPUs and the memory
// of a sandbox while it runs. An error leaves it in the size it had.
type LiveResizer interface {
	ResizeCPUs(ctx context.Context, id string, vcpus int) error
	ResizeMemory(ctx context.Context, id string, memMiB int) error
}

// CPUBurster is implemented by runtimes whose sandboxes can use more vCPUs than
// their size, for as long as LimitCPU lets them.
type CPUBurster interface {
	CPULimiter
	// BurstCPUs has the guest of a sandbox that runs count as many CPUs as it has,
	// most at the largest, and returns how many that are. Their time stays that of
	// its size. ErrNoLiveResize says that it has no more than that.
	BurstCPUs(ctx context.Context, id string, most int) (int, error)
}

// ErrNoLiveResize is a size that a sandbox can only have after a restart.
var ErrNoLiveResize = errors.New("runtime: this sandbox can't get that size while it runs")

const (
	// liveResizeWait is how long a guest may take to bring its CPUs or its memory
	// to a new size.
	liveResizeWait = 15 * time.Second
	liveResizePoll = 5 * time.Millisecond
)

// fcLive is how far sandboxes may grow while they run; 0 is not at all.
type fcLive struct {
	maxVCPUs, maxMemoryMiB int

	cpus int           // of this machine, or 0; set in tests
	wait time.Duration // liveResizeWait, or less in tests
}

func (l fcLive) limit() time.Duration {
	if l.wait > 0 {
		return l.wait
	}
	return liveResizeWait
}

// openLive sets how far sandboxes may grow while they run. Without the jailer
// nothing would hold a guest to fewer CPUs than its VM has.
func (f *Firecracker) openLive(maxVCPUs, maxMemoryMiB int) {
	if maxVCPUs <= 0 && maxMemoryMiB <= 0 {
		return
	}
	if f.Jailer == "" {
		slog.Warn("sandboxes are not resized while they run: that needs the jailer, whose cgroup holds them to their size")
		return
	}
	if maxMemoryMiB > 0 && !f.hasLiveDevices() {
		slog.Warn("the memory of sandboxes is not resized while they run: that needs Firecracker 1.19 or newer", "has", f.FirecrackerVersion)
		maxMemoryMiB = 0
	}
	f.live.maxVCPUs, f.live.maxMemoryMiB = max(maxVCPUs, 0), max(maxMemoryMiB, 0)
}

// hasLiveDevices: virtio-mem and virtio-pmem came with 1.14. Snapshots of VMs
// with virtio-mem are right from 1.17 on, and both work beside any size of memory
// from 1.19 on, which is what the installer has.
func (f *Firecracker) hasLiveDevices() bool { return f.versionAtLeast(1, 19) }

// bootVCPUs is how many vCPUs the VM of a sandbox has, online or not.
func (f *Firecracker) bootVCPUs(spec Spec) int {
	own := effectiveVCPUs(spec)
	if f.Jailer == "" {
		return own
	}
	cpus := f.live.cpus
	if cpus == 0 {
		cpus = goruntime.NumCPU()
	}
	return max(own, min(f.live.maxVCPUs, cpus, proto.MaxVCPUs))
}

// liveArgs are the kernel arguments of a VM that can grow.
func (f *Firecracker) liveArgs(spec Spec) (args string) {
	if own := effectiveVCPUs(spec); f.bootVCPUs(spec) > own {
		args = fmt.Sprintf(" maxcpus=%d", own)
	}
	if f.hotplugMemory(spec) != nil {
		// Movable, so that it can be taken away again.
		args += " memhp_default_state=online_movable"
	}
	return args
}

// liveShape is what a template snapshot has of all this: "" when nothing.
func (f *Firecracker) liveShape(spec Spec) string {
	args := f.liveArgs(spec)
	if args == "" {
		return ""
	}
	return fmt.Sprintf("%d %+v%s", f.bootVCPUs(spec), f.hotplugMemory(spec), args)
}

// specOf is the spec of a sandbox, whose size a live resize changes.
func (f *Firecracker) specOf(in *fcInst) Spec {
	f.mu.Lock()
	defer f.mu.Unlock()
	return in.spec
}

// resized notes the new size of a sandbox. roomForMemoryFile reads it with roomMu
// alone, when a fork of before is done with its file.
func (f *Firecracker) resized(in *fcInst, to func(*Spec)) {
	in.roomMu.Lock()
	defer in.roomMu.Unlock()
	f.mu.Lock()
	defer f.mu.Unlock()
	to(&in.spec)
}

// liveVM is a sandbox that runs and may be resized, with what its VM booted with.
func (f *Firecracker) liveVM(ctx context.Context, id string) (in *fcInst, api *fcClient, vm fcMachineConfig, err error) {
	if in, api, err = f.apiFor(id); err != nil {
		return nil, nil, vm, err
	}
	f.mu.Lock()
	runs := !in.paused && !in.stopped
	f.mu.Unlock()
	if !in.layout.jailed || !runs {
		return nil, nil, vm, ErrNoLiveResize
	}
	if err := api.do(ctx, "GET", "/machine-config", nil, &vm); err != nil {
		return nil, nil, vm, err
	}
	return in, api, vm, nil
}

// ResizeCPUs implements LiveResizer. The cgroup has the larger of the two sizes
// while the guest changes, so that no CPU is online that may not run.
func (f *Firecracker) ResizeCPUs(ctx context.Context, id string, vcpus int) error {
	if f.live.maxVCPUs == 0 {
		return ErrNoLiveResize
	}
	in, _, vm, err := f.liveVM(ctx, id)
	if err != nil {
		return err
	}
	was := effectiveVCPUs(f.specOf(in))
	if vcpus < 1 || vcpus > vm.VCPUCount {
		return ErrNoLiveResize
	}
	if vcpus == was {
		return nil
	}
	if vcpus > was {
		if err := f.LimitCPU(id, float64(vcpus)); err != nil {
			return fmt.Errorf("runtime/firecracker: more CPUs: %w", err)
		}
	}
	err = f.onlineCPUs(ctx, id, vcpus)
	if err == nil && vcpus < was {
		err = f.LimitCPU(id, float64(vcpus))
	}
	if err != nil {
		ctx, cancel := cleanupContext(ctx)
		defer cancel()
		back := errors.Join(f.onlineCPUs(ctx, id, was), f.LimitCPU(id, float64(was)))
		return fmt.Errorf("runtime/firecracker: %d CPUs instead of %d: %w", vcpus, was, errors.Join(err, back))
	}
	f.resized(in, func(s *Spec) { s.VCPUs = vcpus })
	if err := writeCgroup(filepath.Join(f.cgroup(id), "cpu.weight"), strconv.Itoa(cpuWeight(vcpus))); err != nil {
		slog.WarnContext(ctx, "a resized sandbox keeps its old share of a busy CPU", "sandbox", id, "err", err)
	}
	return nil
}

// BurstCPUs implements CPUBurster.
func (f *Firecracker) BurstCPUs(ctx context.Context, id string, most int) (int, error) {
	if f.live.maxVCPUs == 0 {
		return 0, ErrNoLiveResize
	}
	in, _, vm, err := f.liveVM(ctx, id)
	if err != nil {
		return 0, err
	}
	own := effectiveVCPUs(f.specOf(in))
	if most = min(most, vm.VCPUCount); most <= own {
		return 0, ErrNoLiveResize
	}
	if err := f.onlineCPUs(ctx, id, most); err != nil {
		ctx, cancel := cleanupContext(ctx)
		defer cancel()
		return 0, fmt.Errorf("runtime/firecracker: %d CPUs for a while instead of %d: %w", most, own, errors.Join(err, f.onlineCPUs(ctx, id, own)))
	}
	return most, nil
}

// onlineCPUs has the guest use this many CPUs.
func (f *Firecracker) onlineCPUs(ctx context.Context, id string, vcpus int) error {
	ctx, cancel := context.WithTimeout(ctx, f.live.limit())
	defer cancel()
	agent, done := f.agent(id)
	defer done()
	got, err := agent.SetCPUs(ctx, proto.CPUsRequest{VCPUs: vcpus})
	if err == nil && got.Online != vcpus {
		err = fmt.Errorf("the guest has %d of %d CPUs online", got.Online, vcpus)
	}
	return err
}

var (
	_ LiveResizer = (*Firecracker)(nil)
	_ CPUBurster  = (*Firecracker)(nil)
)
