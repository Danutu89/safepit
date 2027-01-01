package runtime

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	goruntime "runtime"
	"time"
)

// DefaultKernelPath is where a node looks for the Firecracker kernel when
// none is configured explicitly: <data-dir>/vmlinux.
func DefaultKernelPath(dataDir string) string {
	return filepath.Join(dataDir, "vmlinux")
}

// DefaultTemplatesDir is where a node looks for template images:
// <data-dir>/templates/<template>/rootfs.ext4 (Firecracker) or
// <data-dir>/templates/<template>/rootfs/ (gVisor).
func DefaultTemplatesDir(dataDir string) string {
	return filepath.Join(dataDir, "templates")
}

// Options are the operator's choices for Open.
type Options struct {
	// NoJailer runs Firecracker directly, as the user of the node: no chroot,
	// no user per VM, no cgroup limits. Without it a node that can't use the
	// jailer refuses to start.
	NoJailer bool
	// BootTimeout limits the start of a guest; 0 is DefaultBootTimeout.
	BootTimeout time.Duration
	// NoTemplateSnapshots boots every microVM instead of restoring a snapshot
	// of its template.
	NoTemplateSnapshots bool
	// NoFreePageReporting keeps the memory that a guest frees with its microVM
	// instead of giving it back to the machine.
	NoFreePageReporting bool
	// DirectIO keeps the disks of Firecracker's guests out of the page cache of the
	// machine. Only Safepit's build of Firecracker can (see fc_fork.go).
	DirectIO bool
	// PortableCPU has the guests of Firecracker see the features that several
	// CPU models have, so that their snapshots run on all of them (see
	// cpu_config.go).
	PortableCPU bool
	// OneCPUPerVM keeps each VM of Firecracker on one CPU (see pinvmm.go).
	OneCPUPerVM bool
	// Restores is how many snapshots Firecracker loads at once; 0 is what is
	// safe on this machine: one where it is a VM or may be one, else a few.
	Restores int
	// ReadyVMs is how many VMs Firecracker keeps restored ahead of time (see
	// ready.go), and ReadyMemoryMiB what they may hold together; 0 is none, and
	// DefaultReadyMemoryMiB.
	ReadyVMs, ReadyMemoryMiB int
	// LiveMaxVCPUs and LiveMaxMemoryMiB are how far the sandboxes of Firecracker
	// can grow without a restart (see resize_live.go); 0 is not at all.
	LiveMaxVCPUs, LiveMaxMemoryMiB int
	// Share is where Firecracker's template snapshots are shared with other
	// nodes (see shared.go); nil shares nothing.
	Share *TemplateShare
	// KeepRunning leaves the jailed VMs of a previous process running, for
	// the node to adopt (Keeper) and then sweep what is left. Without it,
	// Open removes them all.
	KeepRunning bool
	// Lock is the lock on the runtime's directory from the process that has it
	// until now. Then Open deletes and starts nothing before Successor.Own.
	Lock *os.File
}

// Open returns the runtime named by pref: "firecracker", "gvisor", "local"
// or "auto" (Firecracker when /dev/kvm works, else gVisor when runsc exists).
// On Linux "auto" never picks the local runtime: it has no isolation, so
// untrusted code would run directly on the server, with the node's own
// privileges. There it must be asked for by name. Other systems have neither
// KVM nor runsc and only serve development, so "auto" keeps meaning local.
// A machine that has Firecracker but can't use it safely (no jailer) is an
// error for "auto" too, not a reason to run something else.
//
// dataDir is where per-sandbox state lives; the Firecracker kernel defaults to
// <dataDir>/vmlinux and templates to <dataDir>/templates. The runtime takes it
// for itself and removes what a node that died left there.
func Open(pref, dataDir string, opts Options) (Runtime, error) {
	mounts, _ := os.ReadFile("/proc/mounts")
	return open(pref, dataDir, opts, machine{
		goos: goruntime.GOOS, euid: os.Geteuid(), mounts: string(mounts), newFirecracker: NewFirecracker,
	})
}

// machine is what the choice of a runtime depends on, besides PATH.
type machine struct {
	goos           string
	euid           int
	mounts         string // /proc/mounts
	newFirecracker func(vms string) (*Firecracker, error)
}

func open(pref, dataDir string, opts Options, m machine) (Runtime, error) {
	rt, err := choose(pref, dataDir, opts, m)
	if err != nil {
		return nil, err
	}
	switch rt := rt.(type) {
	case *Firecracker:
		if rt.lock, err = takeLock(rt.DataDir, opts.Lock); err != nil {
			return nil, err
		}
		rt.waits = opts.Lock != nil
		sweep := rt.sweep
		if opts.KeepRunning && rt.Jailer != "" {
			sweep = rt.holdLeftovers
		}
		if err := sweep("/proc"); err != nil {
			rt.lock.Close()
			return nil, err
		}
		rt.stageExec()
		if !opts.NoTemplateSnapshots {
			if err := rt.openWarm(); err != nil {
				rt.lock.Close()
				return nil, err
			}
			if err := rt.sweepLater(func() error {
				rt.startWarm()
				if opts.ReadyVMs > 0 {
					rt.openReady(opts.ReadyVMs, opts.ReadyMemoryMiB)
				}
				return nil
			}); err != nil {
				return nil, err
			}
		}
	case *GVisor:
		if rt.lock, err = takeLock(rt.DataDir, opts.Lock); err != nil {
			return nil, err
		}
		if rt.waits = opts.Lock != nil; rt.waits {
			break // SweepLeftovers does it, once the containers are adopted
		}
		if err := rt.SweepLeftovers(); err != nil {
			rt.lock.Close()
			return nil, err
		}
	}
	return rt, nil
}

func choose(pref, dataDir string, opts Options, m machine) (Runtime, error) {
	// The VMM and runsc run in other directories than the node.
	dataDir, err := filepath.Abs(dataDir)
	if err != nil {
		return nil, fmt.Errorf("runtime: data directory: %w", err)
	}
	jailed := func(fc *Firecracker) (Runtime, error) {
		fc.KernelPath = DefaultKernelPath(dataDir)
		fc.TemplatesDir = DefaultTemplatesDir(dataDir)
		fc.BootTimeout = opts.BootTimeout
		fc.NoFreePageReporting = opts.NoFreePageReporting
		if fc.DirectIO = opts.DirectIO; fc.DirectIO && !fc.fork() {
			slog.Warn("--firecracker-direct-io does nothing on this machine: it needs Safepit's build of Firecracker", "version", fc.versionName())
		}
		if fc.fork() && fc.syncDisks {
			slog.Info("the disks of sandboxes don't use io_uring: this machine does not have it for the VMMs, or its kernel is older than 5.12")
		}
		if opts.PortableCPU && fc.CPUTemplate == "" {
			if fc.PortableCPU = hostCPUProfile(); fc.PortableCPU == nil {
				slog.Warn("--portable-cpu does nothing on this machine: there is no profile for its CPU", "cpu", fc.HostCPU)
			}
		}
		fc.Share = opts.Share
		fc.openRestores(opts.Restores)
		fc.openPins("/", opts.OneCPUPerVM)
		if opts.NoJailer {
			fc.openLive(opts.LiveMaxVCPUs, opts.LiveMaxMemoryMiB) // says why not
			return fc, nil
		}
		if err := fc.useJailer(m.euid, m.mounts); err != nil {
			return nil, err
		}
		fc.openLive(opts.LiveMaxVCPUs, opts.LiveMaxMemoryMiB)
		return fc, nil
	}
	vms, containers := filepath.Join(dataDir, "vms"), filepath.Join(dataDir, "containers")
	switch pref {
	case "firecracker":
		fc, err := m.newFirecracker(vms)
		if err != nil {
			return nil, err
		}
		return jailed(fc)
	case "gvisor":
		gv, err := NewGVisor(containers)
		if err != nil {
			return nil, err
		}
		gv.TemplatesDir = DefaultTemplatesDir(dataDir)
		gv.BootTimeout = opts.BootTimeout
		return gv, nil
	case "local":
		return NewLocal("")
	case "", "auto":
		fc, fcErr := m.newFirecracker(vms)
		if fcErr == nil {
			return jailed(fc)
		}
		gv, gvErr := NewGVisor(containers)
		if gvErr == nil {
			gv.TemplatesDir = DefaultTemplatesDir(dataDir)
			gv.BootTimeout = opts.BootTimeout
			return gv, nil
		}
		if m.goos != "linux" {
			return NewLocal("")
		}
		return nil, fmt.Errorf("runtime: auto found no isolated runtime on this machine:\n"+
			"  firecracker: %w\n  gvisor: %w\n"+
			"Enable KVM or install runsc. --runtime=local runs sandboxes directly on this machine, "+
			"WITHOUT ANY ISOLATION: choose it only for code you trust", fcErr, gvErr)
	}
	return nil, fmt.Errorf("runtime: unknown runtime %q (firecracker | gvisor | local | auto)", pref)
}
