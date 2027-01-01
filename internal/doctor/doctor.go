// Package doctor checks whether a host can run Safepit with a production
// runtime (Firecracker or gVisor). All host access goes through Probe, so
// tests can exercise every state (KVM missing vs. no permission, missing
// binaries, cgroup controllers, filesystems, templates) on any OS.
package doctor

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	sprt "github.com/Danutu89/safepit/internal/runtime"
)

// Status is the outcome of one check.
type Status string

const (
	StatusOK   Status = "ok"
	StatusWarn Status = "warn"
	StatusFail Status = "fail"
)

// Check is one read-only host check with its reason and how to fix it.
type Check struct {
	Name   string `json:"name"`
	Status Status `json:"status"`
	Detail string `json:"detail"`
	Fix    string `json:"fix,omitempty"`
}

// Report is the complete result of a doctor run.
type Report struct {
	Platform   string  `json:"platform"`
	Kernel     string  `json:"kernel"`
	Requested  string  `json:"requested"`
	Selected   string  `json:"selected"` // SelectedNone when auto finds nothing
	Production bool    `json:"production"`
	Usable     bool    `json:"usable"`
	Checks     []Check `json:"checks"`
}

// SelectedNone is Report.Selected when --runtime=auto finds neither
// Firecracker nor gVisor on Linux: Safepit refuses to start there instead of
// running sandboxes without isolation.
const SelectedNone = "none"

// Options selects what to check.
type Options struct {
	DataDir  string // state, templates and kernel live here
	Runtime  string // auto | firecracker | gvisor | local
	Template string // template name to look for (default "base")
	NoJailer bool   // the node runs Firecracker without its jailer
}

// MinFreeBytes is the minimum free space for a usable data directory.
const MinFreeBytes = 5 << 30 // one default 4 GiB sandbox rootfs plus slack

// Probe abstracts every host observation. The real implementation lives in
// probe_unix.go; tests provide a fake.
type Probe interface {
	Platform() PlatformInfo
	KVM() KVMState
	LookPath(name string) (string, error)
	Version(bin string) (string, error)
	Device(path string) DeviceState
	Stat(path string) FileState
	Dir(path string) DirState
	Reflink(dir string) ReflinkState
	Cgroups() CgroupState
	// CPUPressure is nil where the kernel says how long programs wait for a CPU.
	CPUPressure() error
	// Writeback is how much the host keeps to write, and the loop device that
	// dir is on, if it is on one.
	Writeback(dir string) WritebackState
	User() UserState
	// SelectRuntime is the runtime a node would use for pref ("auto" follows
	// /dev/kvm, firecracker, runsc, local) and why it could not.
	SelectRuntime(pref string) (string, error)
}

// PlatformInfo describes the host OS, arch and kernel release.
type PlatformInfo struct {
	GOOS   string
	GOARCH string
	Kernel string
}

// KVMState is /dev/kvm's presence and whether it opens read-write.
type KVMState struct {
	Present bool
	Err     error // nil when opened read-write successfully
}

// DeviceState is a device node's presence and whether it opens read-write.
type DeviceState struct {
	Present bool
	Err     error
}

// FileState is a stat result for a kernel or rootfs file.
type FileState struct {
	Exists bool
	IsDir  bool
	Size   int64
	Err    error
}

// DirState is a data directory's usability and free space.
type DirState struct {
	Exists     bool
	Writable   bool
	FreeBytes  int64
	Err        error
	Filesystem string
}

// ReflinkState reports whether the filesystem supports reflinks, only when
// it can be told without guessing.
type ReflinkState struct {
	Supported  bool
	Known      bool
	Filesystem string
}

// CgroupState is the cgroup v2 hierarchy's available controllers.
type CgroupState struct {
	V2          bool
	ReadOnly    bool // as in an unprivileged container
	Controllers []string
	Err         error
}

// WritebackState is how much the kernel lets programs have that is not on the
// disk yet, before it has them wait for it, and the loop device of the data
// directory.
type WritebackState struct {
	Known      bool
	LimitBytes int64  // about: vm.dirty_ratio is of the memory that may be cached
	Sysctl     string // the setting that it comes from
	// Loop is the loop device that the data directory is on, "" for none.
	Loop         string
	LoopKnown    bool // whether LoopDirectIO is known
	LoopDirectIO bool
}

// minDirtyBytes is the least that the host should keep to write: a snapshot, a
// fork or a hibernation writes the memory of a sandbox, 512 MiB by default, and
// the disk of another one may be writing meanwhile.
const minDirtyBytes = 1 << 30

// UserState is what the current user may do.
type UserState struct {
	Root  bool
	Mount bool // may mount filesystems (CAP_SYS_ADMIN)
}

var fcVersionRe = regexp.MustCompile(`v?(\d+)\.(\d+)`)

// Run performs the checks and returns the report. It never mutates the host.
func Run(p Probe, opts Options) Report {
	if opts.Runtime == "" {
		opts.Runtime = "auto"
	}
	if opts.Template == "" {
		opts.Template = "base"
	}
	rep := Report{Requested: opts.Runtime}
	plat := p.Platform()
	rep.Platform = plat.GOOS + "/" + plat.GOARCH
	rep.Kernel = plat.Kernel
	isLinux := plat.GOOS == "linux"

	selected, selErr := p.SelectRuntime(opts.Runtime)
	if opts.Runtime != "local" && opts.Runtime != "auto" {
		// Explicit runtime: report its prerequisites even when the runtime
		// package refuses to open it (e.g. gVisor on macOS).
		selected = opts.Runtime
	}
	if selected == "" {
		selected = SelectedNone
	}
	rep.Selected = selected
	rep.Production = selected == "firecracker" || selected == "gvisor"

	kvm := p.KVM()
	fcPath, fcErr := p.LookPath("firecracker")
	jailerPath, jailerErr := p.LookPath("jailer")
	runscPath, runscErr := p.LookPath("runsc")
	vsock := p.Device("/dev/vhost-vsock")
	cg := p.Cgroups()
	user := p.User()
	dd := p.Dir(opts.DataDir)
	rl := p.Reflink(opts.DataDir)
	kernelPath := sprt.DefaultKernelPath(opts.DataDir)
	fcRootfsPath := filepath.Join(sprt.DefaultTemplatesDir(opts.DataDir), opts.Template, "rootfs.ext4")
	gvRootfsPath := filepath.Join(sprt.DefaultTemplatesDir(opts.DataDir), opts.Template, "rootfs")
	kernel := p.Stat(kernelPath)
	fcRootfs := p.Stat(fcRootfsPath)
	gvRootfs := p.Stat(gvRootfsPath)

	add := func(c Check) { rep.Checks = append(rep.Checks, c) }
	// addOther reports a prerequisite of a runtime that is not selected. With
	// no runtime selected at all it is something to install, so keep the fix.
	addOther := func(name string, ok bool, detail, fix string) {
		c := Check{Name: name, Status: notNeededStatus(ok), Detail: notNeededDetail(selected, ok, detail)}
		if !ok && selected == SelectedNone {
			c.Fix = fix
		}
		add(c)
	}

	// platform
	if isLinux {
		add(Check{Name: "platform", Status: StatusOK,
			Detail: fmt.Sprintf("%s/%s, kernel %s", plat.GOOS, plat.GOARCH, plat.Kernel)})
	} else {
		detail := fmt.Sprintf("%s/%s, kernel %s: only the local runtime works on %s (no KVM, no runsc); production needs Linux", plat.GOOS, plat.GOARCH, plat.Kernel, plat.GOOS)
		fix := "run sp server/join on a Linux host with /dev/kvm (Firecracker) or runsc (gVisor)"
		if plat.GOOS == "darwin" {
			detail = fmt.Sprintf("darwin/%s, kernel %s: only the local runtime works on macOS (no KVM, no runsc); this is a development host", plat.GOARCH, plat.Kernel)
			fix = "run the server on a Linux VPS with /dev/kvm (Firecracker) or runsc (gVisor); keep macOS for local development"
		}
		add(Check{Name: "platform", Status: StatusFail, Detail: detail, Fix: fix})
	}

	// /dev/kvm
	fcNeeded := selected == "firecracker"
	kvmOK := kvm.Present && kvm.Err == nil
	kvmDetail, kvmFix := "/dev/kvm present and openable read-write", ""
	switch {
	case !kvm.Present:
		kvmDetail = "/dev/kvm is missing: this host has no KVM (virtualization is not exposed)"
		kvmFix = "enable virtualization (nested KVM: kvm_intel.nested=1 or kvm_amd.nested=1 in the hypervisor) and modprobe kvm; on Apple silicon/macOS use a Linux host"
	case kvm.Err != nil && isPermission(kvm.Err):
		kvmDetail = "/dev/kvm exists but cannot be opened read-write: permission denied"
		kvmFix = "run Safepit as root or add its user to the kvm group (chmod 660 /dev/kvm)"
	case kvm.Err != nil:
		kvmDetail = "/dev/kvm exists but cannot be opened read-write: " + kvm.Err.Error()
		kvmFix = "check that the kvm module is loaded and /dev/kvm is a character device (10:232)"
	}
	if fcNeeded {
		add(checkStatus("kvm", kvmOK, kvmDetail, kvmFix))
	} else {
		addOther("kvm", kvmOK, kvmDetail, kvmFix)
	}

	// firecracker binary
	fcFound := fcErr == nil && fcPath != ""
	var fcVersion string
	var fcVerErr error
	if fcFound {
		fcVersion, fcVerErr = p.Version(fcPath)
	}
	fcOK := fcFound
	fcDetail, fcFix := "", ""
	switch {
	case !fcFound:
		fcDetail = "firecracker binary not found in PATH"
		fcFix = "install Firecracker v1.16+ and put firecracker and jailer in PATH (e.g. /usr/local/bin)"
	case fcVerErr != nil:
		fcOK = false
		fcDetail = fmt.Sprintf("firecracker found at %s, but --version failed: %v", fcPath, fcVerErr)
		fcFix = "check the Firecracker installation; the node needs v1.16+"
	default:
		if ok, known := versionAtLeast(fcVersion, 1, 16); !known {
			fcOK = false
			fcDetail = fmt.Sprintf("firecracker found at %s, but its version cannot be read from %q", fcPath, firstLine(fcVersion))
			fcFix = "check the Firecracker installation; the node needs v1.16+"
		} else if !ok {
			fcOK = false
			fcDetail = fmt.Sprintf("firecracker %s is older than v1.16 (needed for vsock_override snapshots)", firstLine(fcVersion))
			fcFix = "upgrade Firecracker to v1.16 or newer"
		} else {
			fcDetail = fmt.Sprintf("firecracker %s (%s)", firstLine(fcVersion), fcPath)
		}
	}
	if fcNeeded {
		add(checkStatus("firecracker", fcOK, fcDetail, fcFix))
	} else {
		addOther("firecracker", fcOK, fcDetail, fcFix)
	}

	// jailer: the node refuses to start Firecracker without it, unless told so.
	// That it needs cgroup v2 is part of the cgroups check.
	const noJailerHint = "; or run Firecracker without the jailer (not for untrusted code) with --no-jailer, SAFEPIT_NO_JAILER=1"
	jailed := fcNeeded && !opts.NoJailer
	jailerOK := false
	jailerDetail, jailerFix := "", ""
	if jailerErr != nil || jailerPath == "" {
		jailerDetail = "jailer not found in PATH: the node refuses to start Firecracker without it"
		jailerFix = "put jailer from the same Firecracker release archive in PATH, next to firecracker" + noJailerHint
	} else if v, err := p.Version(jailerPath); err != nil {
		jailerDetail = fmt.Sprintf("jailer found at %s, but --version failed: %v", jailerPath, err)
		jailerFix = "check the Firecracker installation" + noJailerHint
	} else if !user.Root {
		jailerDetail = "the jailer needs the node to run as root, and this user is not"
		jailerFix = "run Safepit (and sp doctor) as root" + noJailerHint
	} else {
		jailerOK = true
		jailerDetail = fmt.Sprintf("%s (%s): each VM gets its own chroot, user and cgroup", firstLine(v), jailerPath)
	}
	switch {
	case jailed:
		add(checkStatus("jailer", jailerOK, jailerDetail, jailerFix))
	case fcNeeded:
		add(Check{Name: "jailer", Status: StatusWarn,
			Detail: "not used, because of --no-jailer (SAFEPIT_NO_JAILER): a guest that breaks out of its VM has the rights of the node, and nothing limits the CPU and memory of a VM's process",
			Fix:    "remove --no-jailer / SAFEPIT_NO_JAILER"})
	default:
		addOther("jailer", jailerOK, jailerDetail, jailerFix)
	}

	// vhost-vsock. Firecracker's docs list CONFIG_VHOST_VSOCK among the host
	// prerequisites, but its vsock device is emulated in the VMM and reaches
	// host processes over AF_UNIX sockets, without the vhost kernel code. So
	// a missing device is worth a warning, never a failure.
	vsockOK := vsock.Present && vsock.Err == nil
	vsockDetail, vsockFix := "/dev/vhost-vsock present and openable read-write", ""
	switch {
	case !vsock.Present:
		vsockDetail = "/dev/vhost-vsock is missing: Firecracker's docs list the module, but its vsock device does not open it"
		vsockFix = "nothing to do unless VMs fail to start with a vsock error; then modprobe vhost_vsock and load it at boot (modules-load.d)"
	case vsock.Err != nil:
		vsockDetail = "/dev/vhost-vsock cannot be opened read-write (Firecracker's vsock device does not open it): " + vsock.Err.Error()
		vsockFix = "nothing to do unless VMs fail to start with a vsock error"
	}
	if fcNeeded && !vsockOK {
		add(Check{Name: "vhost-vsock", Status: StatusWarn, Detail: vsockDetail, Fix: vsockFix})
	} else {
		addOther("vhost-vsock", vsockOK, vsockDetail, vsockFix)
	}

	// runsc (gVisor)
	gvNeeded := selected == "gvisor"
	runscFound := runscErr == nil && runscPath != ""
	runscOK := runscFound
	runscDetail, runscFix := "", ""
	if runscFound {
		v, verr := p.Version(runscPath)
		if verr != nil {
			runscOK = false
			runscDetail = fmt.Sprintf("runsc found at %s, but --version failed: %v", runscPath, verr)
			runscFix = "check the gVisor (runsc) installation"
		} else if !user.Mount {
			runscOK = false
			runscDetail = fmt.Sprintf("runsc %s (%s), but this user may not mount filesystems: the node mounts a small tmpfs for each sandbox", firstLine(v), runscPath)
			runscFix = "run Safepit (and sp doctor) as root; in a container, with CAP_SYS_ADMIN"
		} else {
			runscDetail = fmt.Sprintf("runsc %s (%s)", firstLine(v), runscPath)
		}
	} else {
		runscDetail = "runsc not found in PATH"
		runscFix = "install gVisor (gvisor.dev/docs/user_guide/install): runsc and the gvisor-bin directory of the same archive, side by side in PATH (e.g. /usr/local/bin)"
	}
	if gvNeeded {
		add(checkStatus("runsc", runscOK, runscDetail, runscFix))
	} else {
		addOther("runsc", runscOK, runscDetail, runscFix)
	}

	// cgroups v2 + controllers used by our limits (cpu.max, memory.max)
	cgOK := cg.V2 && hasController(cg, "cpu") && hasController(cg, "memory") && !(jailed && cg.ReadOnly)
	cgDetail, cgFix := "", ""
	switch {
	case cg.V2 && cgOK:
		cgDetail = "cgroup v2 mounted; controllers available: " + strings.Join(cg.Controllers, " ")
	case !cg.V2 && cg.Err != nil:
		cgDetail = "cgroup v2 not readable: " + cg.Err.Error()
		cgFix = "mount the cgroup v2 unified hierarchy at /sys/fs/cgroup"
	case !cg.V2:
		cgDetail = "cgroup v2 not found (/sys/fs/cgroup/cgroup.controllers missing): our cpu.max/memory.max limits need the unified hierarchy"
		cgFix = "boot with cgroup v2 (systemd.unified_cgroup_hierarchy=1) and mount cgroup2 at /sys/fs/cgroup"
	case jailed && cg.ReadOnly:
		cgDetail = "cgroup v2 is mounted read-only: the jailer cannot make a cgroup for each VM"
		cgFix = "mount /sys/fs/cgroup read-write (in a container: a privileged one)"
	default:
		var missing []string
		if !hasController(cg, "cpu") {
			missing = append(missing, "cpu")
		}
		if !hasController(cg, "memory") {
			missing = append(missing, "memory")
		}
		cgDetail = fmt.Sprintf("cgroup v2 controllers missing: %s (available: %s)", strings.Join(missing, " "), strings.Join(cg.Controllers, " "))
		cgFix = "enable cpu and memory in /sys/fs/cgroup/cgroup.subtree_control and the kernel config"
	}
	if jailed && !cgOK {
		cgFix += noJailerHint
	}
	cgNeeded := selected != "local" && (jailed || !fcNeeded)
	if fcNeeded && !cgNeeded {
		add(Check{Name: "cgroups", Status: notNeededStatus(cgOK), Detail: "not used with --no-jailer: " + cgDetail})
	} else if !cgNeeded {
		add(Check{Name: "cgroups", Status: notNeededStatus(cgOK), Detail: notNeededDetail(selected, cgOK, cgDetail)})
	} else {
		add(checkStatus("cgroups", cgOK, cgDetail, cgFix))
	}

	// Only owners who share the CPUs need it (node.CPUSettings).
	if selected == "firecracker" || selected == "gvisor" {
		c := Check{Name: "cpu-pressure", Status: StatusOK, Detail: "the kernel measures how long programs wait for a CPU (PSI)"}
		if err := p.CPUPressure(); err != nil {
			c.Status = StatusWarn
			c.Detail = fmt.Sprintf("the kernel doesn't say how long programs wait for a CPU (PSI): %v; when this machine is busy, sandboxes of owners with \"cpu\": \"shared\" keep all of their vCPUs", err)
			c.Fix = "start the machine with psi=1 on the kernel command line, or a kernel with CONFIG_PSI, if you use that limit"
		}
		add(c)
	}

	if selected == "firecracker" || selected == "gvisor" {
		add(writebackCheck(p.Writeback(opts.DataDir)))
	}

	// data directory
	ddOK := dd.Exists && dd.Writable && dd.FreeBytes >= MinFreeBytes
	ddDetail, ddFix := "", ""
	ddStatus := StatusOK
	switch {
	case !dd.Exists:
		ddStatus = StatusFail
		ddDetail = fmt.Sprintf("data directory %s does not exist", opts.DataDir)
		ddFix = fmt.Sprintf("mkdir -p %s (the installer creates it) and make it writable by the Safepit service user", opts.DataDir)
	case !dd.Writable || dd.Err != nil:
		ddStatus = StatusFail
		ddDetail = fmt.Sprintf("data directory %s is not writable", opts.DataDir)
		if dd.Err != nil {
			ddDetail += ": " + dd.Err.Error()
		}
		ddFix = fmt.Sprintf("chown/chmod %s so the Safepit service user can write to it", opts.DataDir)
	default:
		ddDetail = fmt.Sprintf("%s writable, %s free on %s", opts.DataDir, humanBytes(dd.FreeBytes), emptyOr(dd.Filesystem, "filesystem"))
		if dd.FreeBytes < MinFreeBytes {
			ddStatus = StatusFail
			ddDetail = fmt.Sprintf("%s writable, but only %s free (need at least %s: one sandbox rootfs is 4 GiB)", opts.DataDir, humanBytes(dd.FreeBytes), humanBytes(MinFreeBytes))
			ddFix = "free disk space or move the data directory to a larger filesystem"
		}
	}
	add(Check{Name: "data-dir", Status: ddStatus, Detail: ddDetail, Fix: ddFix})

	// reflink (performance only; never fails)
	rlCheck := Check{Name: "reflink"}
	switch {
	case rl.Known && rl.Supported:
		rlCheck.Status = StatusOK
		rlCheck.Detail = fmt.Sprintf("reflink supported on %s: rootfs copies and forks use CoW clones", emptyOr(rl.Filesystem, "the filesystem"))
	case rl.Known && !rl.Supported:
		rlCheck.Status = StatusWarn
		rlCheck.Detail = fmt.Sprintf("reflink not supported on %s: rootfs copies fall back to a full copy (slower forks and restores)", emptyOr(rl.Filesystem, "the filesystem"))
		rlCheck.Fix = "optional: use btrfs, XFS with reflink=1, bcachefs or APFS for fast clones"
	default:
		rlCheck.Status = StatusWarn
		rlCheck.Detail = fmt.Sprintf("could not tell whether %s supports reflink without guessing; rootfs copies will use a reflink when the kernel accepts it and otherwise fall back to a full copy", emptyOr(rl.Filesystem, "the filesystem"))
		rlCheck.Fix = "informational only; no action needed"
	}
	add(rlCheck)

	// kernel (Firecracker)
	kernelOK := kernel.Exists && !kernel.IsDir && kernel.Size > 0 && kernel.Err == nil
	kernelDetail, kernelFix := fmt.Sprintf("%s (%s)", kernelPath, humanBytes(kernel.Size)), ""
	switch {
	case kernelOK:
	case kernel.Err != nil:
		kernelDetail = fmt.Sprintf("cannot read kernel at %s: %v", kernelPath, kernel.Err)
		kernelFix = "place a readable Firecracker kernel (vmlinux) at the path above"
	case !kernel.Exists:
		kernelDetail = fmt.Sprintf("Firecracker kernel not found at %s", kernelPath)
		kernelFix = "place vmlinux from the Firecracker release (or built with templates/base/kernel.config) at " + kernelPath
	default:
		kernelDetail = fmt.Sprintf("%s is not a non-empty kernel file", kernelPath)
		kernelFix = "replace " + kernelPath + " with a Firecracker kernel image (vmlinux)"
	}
	if fcNeeded {
		add(checkStatus("kernel", kernelOK, kernelDetail, kernelFix))
	} else {
		addOther("kernel", kernelOK, kernelDetail, kernelFix)
	}

	// rootfs template for the selected runtime
	tmplOK := false
	tmplDetail, tmplFix := "", ""
	switch selected {
	case "firecracker":
		tmplOK = fcRootfs.Exists && !fcRootfs.IsDir && fcRootfs.Size > 0 && fcRootfs.Err == nil
		if tmplOK {
			tmplDetail = fmt.Sprintf("%s (%s)", fcRootfsPath, humanBytes(fcRootfs.Size))
		} else {
			tmplDetail = fmt.Sprintf("Firecracker rootfs template not found at %s", fcRootfsPath)
			tmplFix = fmt.Sprintf("copy the base rootfs image to %s (make rootfs builds bin/base-rootfs-<arch>.ext4)", fcRootfsPath)
		}
	case "gvisor":
		tmplOK = gvRootfs.Exists && gvRootfs.IsDir && gvRootfs.Err == nil
		if tmplOK {
			tmplDetail = fmt.Sprintf("%s", gvRootfsPath)
		} else {
			tmplDetail = fmt.Sprintf("gVisor rootfs template directory not found at %s", gvRootfsPath)
			tmplFix = fmt.Sprintf("unpack the base rootfs into %s (make rootfs FORMAT=tar builds bin/base-rootfs-<arch>.tar)", gvRootfsPath)
		}
	case SelectedNone:
		tmplDetail = fmt.Sprintf("templates under %s are checked once Firecracker or runsc is installed", sprt.DefaultTemplatesDir(opts.DataDir))
	default:
		tmplDetail = fmt.Sprintf("templates under %s are not needed by the local runtime", sprt.DefaultTemplatesDir(opts.DataDir))
	}
	if selected == "firecracker" || selected == "gvisor" {
		add(checkStatus("template", tmplOK, tmplDetail, tmplFix))
	} else {
		add(Check{Name: "template", Status: StatusWarn, Detail: tmplDetail})
	}

	// Firecracker/gVisor usability and the final runtime verdict
	fcUsable := isLinux && kvmOK && fcOK && (opts.NoJailer || jailerOK && cgOK) && ddOK && kernelOK && fcRootfsOK(fcRootfs)
	gvUsable := isLinux && runscOK && cgOK && ddOK && gvRootfsOK(gvRootfs)
	usable := false
	switch selected {
	case "firecracker":
		usable = fcUsable
	case "gvisor":
		usable = gvUsable
	}
	// The server makes the same choice: if that fails, the host is not ready
	// whatever the individual checks say.
	usable = usable && selErr == nil
	rep.Usable = usable

	var rt Check
	rt.Name = "runtime"
	if !rep.Production {
		rt.Status = StatusFail
		switch {
		case selected == SelectedNone:
			rt.Detail = fmt.Sprintf("auto finds no runtime with isolation, so sp server and sp join will not start on this host: %v", selErr)
		case opts.Runtime == "auto":
			rt.Detail = fmt.Sprintf("auto would pick %q: no isolation, development only (no usable production runtime on this host)", selected)
		default:
			rt.Detail = fmt.Sprintf("runtime %q: no isolation, development only", selected)
		}
		rt.Fix = "install Firecracker v1.16+ with its jailer on a Linux host with /dev/kvm, or gVisor (runsc) on any Linux host; then pin --runtime=firecracker or --runtime=gvisor"
	} else if usable {
		rt.Status = StatusOK
		rt.Detail = fmt.Sprintf("runtime %q is usable", selected)
	} else {
		rt.Status = StatusFail
		if reasons := failingReasons(rep.Checks); len(reasons) > 0 {
			rt.Detail = fmt.Sprintf("runtime %q is not usable yet: %s", selected, strings.Join(reasons, "; "))
			rt.Fix = "fix the failing checks above (fail)"
		} else {
			rt.Detail = fmt.Sprintf("runtime %q does not open: %v", selected, selErr)
			rt.Fix = "fix the error above; sp server and sp join stop with the same one"
		}
	}
	add(rt)
	return rep
}

// writebackCheck warns of what has snapshots wait for the disk. On the x86 VM
// of 1 January 2027, with vm.dirty_bytes at 64 MiB and the data on a loop on a
// loop, a snapshot took from 0.1 to 26 s, and the node's heartbeat stalled.
func writebackCheck(wb WritebackState) Check {
	c := Check{Name: "writeback", Status: StatusOK}
	var fixes []string
	switch {
	case !wb.Known:
		c.Detail = "how much the host keeps to write before programs wait for the disk is not known"
	case wb.LimitBytes < minDirtyBytes:
		c.Status = StatusWarn
		c.Detail = fmt.Sprintf("the host keeps only about %s to write (%s): a snapshot, a fork or a hibernation writes the memory of a sandbox, and past that it waits for the disk, as does everything else that writes", humanBytes(wb.LimitBytes), wb.Sysctl)
		fixes = append(fixes, "go back to the kernel's default (sysctl -w vm.dirty_ratio=20 vm.dirty_background_ratio=10, and remove what sets vm.dirty_bytes in /etc/sysctl.d), or set vm.dirty_bytes to at least "+humanBytes(minDirtyBytes))
	default:
		c.Detail = fmt.Sprintf("the host keeps up to about %s to write (%s)", humanBytes(wb.LimitBytes), wb.Sysctl)
	}
	switch {
	case wb.Loop == "":
	case !wb.LoopKnown:
		c.Detail += fmt.Sprintf("; the data directory is on %s", wb.Loop)
	case wb.LoopDirectIO:
		c.Detail += fmt.Sprintf("; the data directory is on %s, with direct I/O", wb.Loop)
	default:
		c.Status = StatusWarn
		c.Detail += fmt.Sprintf("; the data directory is on %s without direct I/O: what is written to it is cached twice and waits for two file systems", wb.Loop)
		fixes = append(fixes, fmt.Sprintf("losetup --direct-io=on /dev/%s (selfhost.sh and node-install.sh do it when the service starts)", wb.Loop))
	}
	c.Fix = strings.Join(fixes, "; ")
	return c
}

func checkStatus(name string, ok bool, detail, fix string) Check {
	if ok {
		return Check{Name: name, Status: StatusOK, Detail: detail}
	}
	return Check{Name: name, Status: StatusFail, Detail: detail, Fix: fix}
}

func notNeededStatus(ok bool) Status {
	if ok {
		return StatusOK
	}
	return StatusWarn
}

func notNeededDetail(selected string, ok bool, detail string) string {
	if ok {
		return detail
	}
	if selected == SelectedNone {
		return detail
	}
	return fmt.Sprintf("not needed by runtime %s: %s", selected, detail)
}

func isPermission(err error) bool {
	return errors.Is(err, os.ErrPermission)
}

func hasController(cg CgroupState, name string) bool {
	for _, c := range cg.Controllers {
		if c == name {
			return true
		}
	}
	return false
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	return strings.TrimSpace(s)
}

func versionAtLeast(v string, major, minor int) (ok bool, known bool) {
	m := fcVersionRe.FindStringSubmatch(v)
	if len(m) != 3 {
		return false, false
	}
	ma, err1 := strconv.Atoi(m[1])
	mi, err2 := strconv.Atoi(m[2])
	if err1 != nil || err2 != nil {
		return false, false
	}
	if ma != major {
		return ma > major, true
	}
	return mi >= minor, true
}

func fcRootfsOK(fs FileState) bool {
	return fs.Exists && !fs.IsDir && fs.Size > 0 && fs.Err == nil
}

func gvRootfsOK(fs FileState) bool {
	return fs.Exists && fs.IsDir && fs.Err == nil
}

func failingReasons(checks []Check) []string {
	var out []string
	for _, c := range checks {
		if c.Status == StatusFail {
			out = append(out, c.Name)
		}
	}
	return out
}

func humanBytes(n int64) string {
	if n < 1024 {
		return fmt.Sprintf("%d B", n)
	}
	const unit = 1024
	div, exp := int64(unit), 0
	for v := n / unit; v >= unit && exp < 4; v /= unit {
		exp++
		div *= unit
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTP"[exp])
}

func emptyOr(s, def string) string {
	if strings.TrimSpace(s) == "" {
		return def
	}
	return s
}
