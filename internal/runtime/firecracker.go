package runtime

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	goruntime "runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/snapshot"
	"github.com/Danutu89/safepit/internal/telemetry"
	"github.com/Danutu89/safepit/internal/transport"
)

const (
	fcGuestCID    = 3
	fcDefaultDisk = proto.DefaultDiskMiB

	fcAPITimeout     = 10 * time.Second
	fcPollInterval   = 2 * time.Millisecond
	fcDefaultChroot  = "/srv/jailer"
	fcCgroupCPUPerV  = 100000
	fcCgroupPeriod   = 100000
	fcCgroupMemExtra = 64 // MiB of VMM overhead above guest memory

	// First user and group of the jailed VMMs: above what distributions,
	// useradd and systemd (containers, dynamic users) give out.
	fcJailerFirstID = 0x70000000
)

// Process is a running VMM. The default starts firecracker or jailer via
// os/exec; tests inject StartVMM and return a fake Process.
type Process interface {
	Kill() error
	Wait() error
}

// Firecracker runs every sandbox as a NIC-less microVM (Firecracker v1.16+):
//
//   - one VM per sandbox, no network-interfaces at all;
//   - one vsock device {guest_cid: 3, uds_path: <dir>/v.sock}: the host dials
//     guest ports through it (CONNECT <port>, transport.DialFirecrackerVsock)
//     and listens on <uds_path>_10001 for the guest's egress connections;
//   - per-sandbox rootfs copied from <TemplatesDir>/<template>/rootfs.ext4
//     (template "" = "base") and extended to Spec.DiskMiB;
//   - snapshots: PATCH /vm Paused, PUT /snapshot/create {Full}, upload
//     mem/vmstate/rootfs, then resume; restore: PUT /snapshot/load with
//     vsock_override to the new sandbox's uds_path. The node fills the guest
//     memory itself (see fcmem_linux.go); where it can't, Firecracker maps
//     the file (mmap MAP_PRIVATE);
//   - cpu_template follows the node's CPU (see hostCPUTemplate) and snapshots
//     only restore on a host with the same template or, without one, the same
//     CPU model (Restore refuses a differing manifest);
//   - snapshots load one at a time on a node that is a VM itself, because
//     parallel loads on Proxmox nested KVM stall the L1 hypervisor, and a few
//     at once on bare metal (see restores.go).
//
// With Jailer set, each sandbox's chroot layout follows the jailer docs:
// <JailerChrootBase>/<exec_file_name>/<id>/root is the host directory that
// the jailed Firecracker sees as "/". Kernel, rootfs, snapshots, the API
// socket and the vsock socket all live there; paths sent to the Firecracker
// API are rooted at "/" and the host reaches the same files under the
// chroot directory.
type Firecracker struct {
	Binary           string
	Jailer           string
	JailerUID        int    // first of a range: every sandbox gets a user of its own
	JailerGID        int    // same, for the group
	JailerChrootBase string // default /srv/jailer
	// jailExec is the copy of Binary that the jailer copies into each jail, on
	// the data volume (see jail_exec.go); "" for Binary itself.
	jailExec           string
	CgroupRoot         string // cgroup v2 mount the jailer puts VMMs under; default /sys/fs/cgroup
	KernelPath         string
	TemplatesDir       string
	DataDir            string
	CPUTemplate        string        // sent to Firecracker; empty where it has none for this CPU
	HostCPU            string        // names the CPU snapshots are bound to when there is no template
	PortableCPU        *cpuProfile   // for a CPU without a template, when asked for (see cpu_config.go)
	FirecrackerVersion string        // set by NewFirecracker when `--version` works
	BootTimeout        time.Duration // for a guest to answer once its VMM is configured; 0 is DefaultBootTimeout
	TemplateSnapshots  bool          // Create restores the template's snapshot when there is one (see warm.go)

	// Share is where template snapshots are taken from and published to, nil
	// for nowhere (see shared.go).
	Share *TemplateShare

	// NoFreePageReporting keeps the memory that a guest frees with its VMM
	// (see balloon.go).
	NoFreePageReporting bool

	// DirectIO keeps the disks of new VMs out of the page cache of the host. Only
	// our build of Firecracker can (see fc_fork.go).
	DirectIO bool
	// VolumeSlots is how many volumes a new VM has room for (see fc_volumes.go).
	VolumeSlots int
	// syncDisks: the host has no io_uring for its VMMs.
	syncDisks bool

	live fcLive // resize_live.go

	// StartVMM launches the VMM for a sandbox. apiSock is the host-side path
	// of Firecracker's API socket, dir is the VMM's working directory (the
	// sandbox dir without the jailer; empty when the jailer chroots the VMM)
	// and args are the arguments for binary (or for Jailer when Jailer is
	// set). nil uses the real firecracker/jailer.
	StartVMM func(ctx context.Context, apiSock, dir string, args []string) (Process, error)

	// noProfile: PortableCPU does not work here.
	noProfile atomic.Bool

	warm     fcWarm
	restores restoreGate
	pins     vmmPins
	ready    fcReady
	inits    fcInits
	tools    toolchainSums
	// names has the VM of each sandbox that was made from a ready one (vmName).
	names sync.Map
	// launching counts the VMs that are starting.
	launching atomic.Int32
	// fillMemory is loadMemory, except in tests.
	fillMemory func(ctx context.Context, ln *net.UnixListener, mem *os.File, pid int) error
	// pageMemory is startPager, except in tests, and noPaging says that it
	// failed on this host (see fcpage.go).
	pageMemory func(ctx context.Context, ln *net.UnixListener, mem pagedMemory, pid int) (guestPager, error)
	noPaging   atomic.Bool
	// readMemory is captureMemory, except in tests, and capturing what it has
	// taken of the machine's memory (see fc_stream.go).
	readMemory func(ctx context.Context, pid int, regions []uffdRegion, size int64, room func(need int64) error) (*os.File, error)
	capturing  atomic.Int64

	mu    sync.Mutex
	insts map[string]*fcInst
	// slots holds every id in use, from before its VMM starts until nothing
	// of it is left, with a small number no other id has meanwhile.
	slots map[string]int
	lock  *os.File
	// While another process still has the sandboxes, this one waits with what
	// it deletes and starts: later is that, for Own. retired says that the next
	// process has them (see handover.go).
	waits   bool
	later   []func() error
	retired bool

	// leftovers are the jails of a previous process, held for Adopt (see
	// adopt.go); procs looks at processes, replaced in tests.
	leftovers map[string]leftover
	// spared are those that Spare leaves alone: by sandbox, then by the name of
	// the VM.
	spared map[string]map[string]leftover
	procs  procSource
}

type fcInst struct {
	id      string
	spec    Spec
	layout  fcLayout
	proc    Process
	started time.Time
	paused  bool      // guarded by Firecracker.mu
	api     *fcClient // of its VMM; it stays the same once the sandbox is known

	// ownMemory says that all of the guest's memory is the VMM's own: a page
	// that it does not have is zero, not still in a file. See ownsMemory.
	ownMemory bool
	// paging is its memory on the way from the store, nil when it was all there
	// before the guest ran. It does not change once the sandbox is known.
	paging *paging
	// disk is the same for its root disk (see fc_arriving.go). It is set before
	// the guest runs.
	disk *paging
	// volumes are the files in its slots, by drive. Guarded by Firecracker.mu.
	volumes map[string]string

	roomMu   sync.Mutex
	memFiles int // memory files that its limit has room for

	// cpu names what its guest found as its CPU, for its snapshots: that of the
	// node, unless it started before the node got another one.
	cpu string

	// console is the inode of the pipe on the VMM's stdout, and vmmVersion
	// its Firecracker when not the node's: an adopted one may be older.
	console    uint64
	vmmVersion string

	// stopped: Hibernate ended the VMM, whose files are the snapshot's from
	// then on. lost says why the sandbox is gone when what came after failed.
	// Both guarded by Firecracker.mu.
	stopped bool
	lost    string

	// wake: the guest is to run on the files of its snapshot (Wake). mayRun
	// turns true before it can run.
	wake, mayRun bool
}

// version is the Firecracker of the sandbox's VMM.
func (in *fcInst) version(f *Firecracker) string {
	if in.vmmVersion != "" {
		return in.vmmVersion
	}
	return f.FirecrackerVersion
}

// fcLayout maps a sandbox's files between host paths and the paths the VMM
// uses inside its (optional) chroot.
type fcLayout struct {
	sandboxDir string // host dir removed on Destroy
	dir        string // host dir the VMM sees as "/" (== sandboxDir without jailer)
	apiSock    string // host path of the API socket
	apiArg     string // --api-sock argument
	vsockArg   string // uds_path value for the vsock device
	jailed     bool
}

// vmmPath is the path as the VMM sees it in API requests. With the jailer
// every path is absolute inside the per-sandbox chroot. Without it, files
// inside the sandbox dir use a relative path: Firecracker resolves them
// against its working directory (the sandbox dir set by startVMM), and the
// rootfs drive path is stored in snapshot vmstate and reopened on restore,
// so relative "rootfs.ext4" lets every restore reopen its own copied rootfs
// instead of the absolute path of the source sandbox.
func (l fcLayout) vmmPath(name string) string {
	if l.jailed {
		return "/" + name
	}
	return name
}

func (l fcLayout) hostPath(name string) string { return filepath.Join(l.dir, name) }

// NewFirecracker returns the runtime if this host can run it.
func NewFirecracker(dataDir string) (*Firecracker, error) {
	if err := KVMAvailable(); err != nil {
		return nil, err
	}
	// The jailer names the chroot directory after the file behind a symlink.
	bin, err := resolveBinary("firecracker")
	if err != nil {
		return nil, fmt.Errorf("runtime/firecracker: %w", err)
	}
	f := &Firecracker{Binary: bin, DataDir: dataDir, syncDisks: !canUseIOUring()}
	f.CPUTemplate, f.HostCPU = hostCPUTemplate()
	if out, err := exec.Command(bin, "--version").Output(); err == nil {
		if line := strings.TrimSpace(strings.SplitN(string(out), "\n", 2)[0]); line != "" {
			f.FirecrackerVersion = line
		}
	}
	return f, nil
}

// resolveBinary is the real path of a program in PATH. A node keeps it: when
// an upgrade moves a link to another version, the node goes on with its own.
func resolveBinary(name string) (string, error) {
	p, err := exec.LookPath(name)
	if err != nil {
		return "", fmt.Errorf("binary not in PATH: %w", err)
	}
	return filepath.EvalSymlinks(p)
}

// findJailer is the jailer of the same release as the VMM bin: the one beside
// it, as each version has a directory of its own (/usr/local/lib/safepit/
// firecracker-v1.19.0), else the one in PATH. Both by their real path, so that
// links that an upgrade moves later don't change it.
func findJailer(bin string) (string, error) {
	if bin != "" {
		p := filepath.Join(filepath.Dir(bin), "jailer")
		if st, err := os.Stat(p); err == nil && st.Mode().IsRegular() && st.Mode()&0o111 != 0 {
			return filepath.EvalSymlinks(p)
		}
	}
	return resolveBinary("jailer")
}

// useJailer runs the VMMs under the jailer. A node that can't is refused: a
// guest that breaks out of an unjailed VMM is the user of the node, which is
// root on most servers.
func (f *Firecracker) useJailer(euid int, mounts string) error {
	refuse := func(why string) error {
		return fmt.Errorf("runtime/firecracker: %s. The jailer keeps every VM in its own chroot, user and cgroup; "+
			"--no-jailer (SAFEPIT_NO_JAILER=1) runs Firecracker without it, or choose another runtime with --runtime", why)
	}
	jailer, err := findJailer(f.Binary)
	if err != nil {
		return refuse("jailer is not in PATH (it comes in the same release archive as firecracker)")
	}
	if euid != 0 {
		return refuse("the jailer needs the node to run as root")
	}
	if f.CgroupRoot = writableCgroup2(mounts); f.CgroupRoot == "" {
		return refuse("the jailer needs cgroup v2, which is not mounted writable on this machine")
	}
	// On a host that mixes v1 and v2 the controllers may belong to v1.
	controllers, _ := os.ReadFile(filepath.Join(f.CgroupRoot, "cgroup.controllers"))
	for _, c := range []string{"cpu", "memory"} {
		if !slices.Contains(strings.Fields(string(controllers)), c) {
			return refuse("the jailer needs the " + c + " controller of cgroup v2, which " + f.CgroupRoot + " does not have")
		}
	}
	f.Jailer = jailer
	f.JailerUID, f.JailerGID = fcJailerFirstID, fcJailerFirstID
	f.JailerChrootBase = f.DataDir
	return nil
}

// mountEscape is how the kernel writes a space, a tab, a newline or a backslash.
var mountEscape = regexp.MustCompile(`\\[0-3][0-7][0-7]`)

// writableCgroup2 finds where /proc/mounts has a cgroup v2 that isn't read-only.
func writableCgroup2(mounts string) string {
	for line := range strings.Lines(mounts) {
		if m := strings.Split(line, " "); len(m) > 3 && m[2] == "cgroup2" && !slices.Contains(strings.Split(m[3], ","), "ro") {
			return mountEscape.ReplaceAllStringFunc(m[1], func(e string) string {
				c, _ := strconv.ParseUint(e[1:], 8, 8)
				return string([]byte{byte(c)})
			})
		}
	}
	return ""
}

// jailIDs are the user and group of a jailed sandbox.
func (f *Firecracker) jailIDs(id string) (uid, gid int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.JailerUID + f.slots[id], f.JailerGID + f.slots[id]
}

// giveToVMM lets the jailed VMM of a sandbox use a file in its jail.
func (f *Firecracker) giveToVMM(l fcLayout, id, name string) error {
	if !l.jailed {
		return nil
	}
	uid, gid := f.jailIDs(id)
	return os.Lchown(l.hostPath(name), uid, gid)
}

// cgroup is where the jailer puts the VMM of a sandbox.
func (f *Firecracker) cgroup(id string) string {
	return filepath.Join(f.cgroupRoot(), filepath.Base(f.Binary), f.vmName(id))
}

func (f *Firecracker) cgroupRoot() string {
	if f.CgroupRoot != "" {
		return f.CgroupRoot
	}
	return "/sys/fs/cgroup"
}

// KVMAvailable reports whether /dev/kvm can be opened read-write.
func KVMAvailable() error {
	f, err := os.OpenFile("/dev/kvm", os.O_RDWR, 0)
	if err != nil {
		return fmt.Errorf("runtime: /dev/kvm unavailable: %w", err)
	}
	return f.Close()
}

func (f *Firecracker) Name() string { return "firecracker" }

// CPUTemplateName reports the CPU template or profile snapshots are bound to, or
// the host CPU model without one (nodes report it so the gateway can schedule
// cross-node restores/fork).
func (f *Firecracker) CPUTemplateName() string {
	if f.CPUTemplate != "" {
		return f.CPUTemplate
	}
	if p := f.cpuProfile(); p != nil {
		return p.name
	}
	return f.HostCPU
}

func (f *Firecracker) chrootBase() string {
	if f.JailerChrootBase != "" {
		return f.JailerChrootBase
	}
	return fcDefaultChroot
}

// layout is where the files of a sandbox are.
func (f *Firecracker) layout(id string) fcLayout { return f.layoutOf(f.vmName(id)) }

// layoutOf is where the files of the VM with this name are.
func (f *Firecracker) layoutOf(name string) fcLayout {
	if f.Jailer != "" {
		sandboxDir := filepath.Join(f.chrootBase(), filepath.Base(f.Binary), name)
		root := filepath.Join(sandboxDir, "root")
		return fcLayout{
			sandboxDir: sandboxDir,
			dir:        root,
			apiSock:    filepath.Join(root, "api.sock"),
			apiArg:     "/api.sock",
			vsockArg:   "/v.sock",
			jailed:     true,
		}
	}
	dir := filepath.Join(f.DataDir, name)
	v := filepath.Join(dir, "v.sock")
	return fcLayout{
		sandboxDir: dir,
		dir:        dir,
		apiSock:    filepath.Join(dir, "api.sock"),
		apiArg:     filepath.Join(dir, "api.sock"),
		vsockArg:   v,
	}
}

func (f *Firecracker) vsockPath(id string) string {
	return f.layout(id).hostPath("v.sock")
}

// EgressListen implements EgressBinder: the guest's vsock connections to
// port 10001 arrive on the host socket <uds_path>_10001.
func (f *Firecracker) EgressListen(id string) (net.Listener, error) {
	if err := checkID(id); err != nil {
		return nil, fmt.Errorf("runtime/firecracker: %w", err)
	}
	l := f.layout(id)
	if err := os.MkdirAll(l.dir, 0o700); err != nil {
		return nil, fmt.Errorf("runtime/firecracker: egress dir: %w", err)
	}
	f.mu.Lock()
	_, reserved := f.slots[id]
	f.mu.Unlock()
	path := l.hostPath("v.sock") + "_10001"
	_ = os.Remove(path)
	ln, err := net.Listen("unix", path)
	if err != nil {
		if !reserved {
			_ = os.RemoveAll(l.sandboxDir)
		}
		return nil, fmt.Errorf("runtime/firecracker: egress listen: %w", err)
	}
	// Before Create the user is not known yet; launch does it then.
	if reserved {
		if err := f.giveToVMM(l, id, "v.sock_10001"); err != nil {
			ln.Close()
			return nil, fmt.Errorf("runtime/firecracker: egress listen: %w", err)
		}
	}
	return ln, nil
}

func effectiveVCPUs(spec Spec) int {
	if spec.VCPUs > 0 {
		return spec.VCPUs
	}
	return proto.DefaultVCPUs
}

func effectiveMemoryMiB(spec Spec) int {
	if spec.MemoryMiB > 0 {
		return spec.MemoryMiB
	}
	return proto.DefaultMemoryMiB
}

func effectiveDiskMiB(spec Spec) int {
	if spec.DiskMiB > 0 {
		return spec.DiskMiB
	}
	return fcDefaultDisk
}

func templateName(spec Spec) string {
	if spec.Template != "" {
		return spec.Template
	}
	return "base"
}

// bootArgs is the kernel command line. A template's VM has no name of its own:
// all the sandboxes made from it can read what it says. init is the program of
// the disk that becomes PID 1 (see imageInit).
func (f *Firecracker) bootArgs(name, init string, template bool) string {
	if template {
		name = "template"
	}
	// Every character on the serial port is an exit of the VM, so the guest
	// kernel writes only its errors there (quiet), and a panic.
	args := "console=ttyS0 quiet reboot=k panic=1 init=" + init + " safepit.hostname=" + name + " safepit.resize=1"
	if template {
		args += " safepit.template=1"
	}
	if goruntime.GOARCH == "amd64" {
		// Firecracker's keyboard controller is there for reboot=k, which writes to
		// its port without a driver. It answers no question about a keyboard, and
		// the kernel would wait half a second for that. Its virtio devices reach
		// all of memory, so a VM over 4 GiB needs no 64 MiB of bounce buffers.
		// These are Firecracker's own defaults, except 8250.nr_uarts=0: the serial
		// port has the kernel's errors.
		args += " pci=off i8042.noaux i8042.nomux i8042.dumbkbd swiotlb=noforce"
	}
	return args
}

// jailerCgroupLimits are the cgroup v2 values passed to the jailer: one full
// CPU period per vCPU, a share by the vCPUs of a CPU that several want, and guest
// memory plus VMM overhead.
func jailerCgroupLimits(spec Spec) [][2]string {
	return [][2]string{
		{"cpu.max", fmt.Sprintf("%d %d", effectiveCPUQuota(spec), fcCgroupPeriod)},
		{"cpu.weight", strconv.Itoa(cpuWeight(effectiveVCPUs(spec)))},
		{"memory.max", strconv.FormatInt(fcMemoryMaxBytes(spec), 10)},
		{"memory.high", strconv.FormatInt(effectiveMemoryLimitBytes(spec), 10)},
	}
}

// fcWriteRoomMiB is between memory.high and memory.max of a VMM. What the guest
// writes and the disk does not have yet is page cache of the VMM's cgroup, next
// to the guest's memory. At memory.max the kernel doesn't wait for the disk: it
// kills the VMM, and the sandbox is lost. Over memory.high it makes the VMM wait.
const fcWriteRoomMiB = 64

func fcMemoryMaxBytes(spec Spec) int64 {
	return effectiveMemoryLimitBytes(spec) + fcWriteRoomMiB<<20
}

// vmmCommand returns the binary, working directory and arguments that launch
// a sandbox's VMM. Without the jailer the VMM runs with its working
// directory set to the sandbox directory, so API file paths stay relative to
// the sandbox (notably the rootfs drive path stored in a snapshot). With the
// jailer the process enters its own chroot instead and the directory is "".
func (f *Firecracker) vmmCommand(l fcLayout, spec Spec) (string, string, []string) {
	dir := l.dir
	if l.jailed {
		dir = ""
	}
	if f.Jailer == "" {
		return f.Binary, dir, []string{"--api-sock", l.apiArg}
	}
	uid, gid := f.jailIDs(spec.ID)
	args := []string{
		"--id", spec.ID,
		"--exec-file", f.execFile(),
		"--uid", strconv.Itoa(uid),
		"--gid", strconv.Itoa(gid),
		"--chroot-base-dir", f.chrootBase(),
		"--cgroup-version", "2",
	}
	for _, c := range jailerCgroupLimits(spec) {
		args = append(args, "--cgroup", c[0]+"="+c[1])
	}
	if f.fork() {
		args = append(args, "--resource-limit", "no-file="+strconv.Itoa(fcVsockFiles))
	}
	// Extra arguments after "--" are forwarded to Firecracker. The jailer
	// passes --id itself.
	args = append(args, "--", "--api-sock", l.apiArg)
	return f.Jailer, dir, args
}

func (f *Firecracker) startVMM(ctx context.Context, apiSock, dir, bin string, args []string) (Process, error) {
	if f.StartVMM != nil {
		return f.StartVMM(ctx, apiSock, dir, args)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// The VMM outlives the Create call, so it is deliberately not tied to ctx.
	cmd := exec.Command(bin, args...)
	cmd.Dir = dir
	cmd.Env = []string{} // the node's may hold secrets
	p := &execProcess{cmd: cmd, done: make(chan struct{}), consoleRead: make(chan struct{})}
	// The guest's serial console comes out here, and Firecracker's log. The
	// pipe is the node's own, so that the next process can find it again on
	// a VMM it adopts (see adopt.go); while nobody reads it, the VMM's writes
	// fail and are lost. Its memory keeps the last few KiB, the disk nothing.
	r, w, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("runtime/firecracker: console: %w", err)
	}
	if st, err := r.Stat(); err == nil {
		if sys, ok := st.Sys().(*syscall.Stat_t); ok {
			p.consoleNo = uint64(sys.Ino)
		}
	}
	cmd.Stdout, cmd.Stderr = w, w
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	err = cmd.Start()
	w.Close()
	if err != nil {
		r.Close()
		return nil, fmt.Errorf("runtime/firecracker: start %s: %w", bin, err)
	}
	p.readConsole(r)
	go func() {
		p.err = cmd.Wait()
		close(p.done)
	}()
	return p, nil
}

type fcMachineConfig struct {
	VCPUCount   int    `json:"vcpu_count"`
	MemSizeMiB  int    `json:"mem_size_mib"`
	CPUTemplate string `json:"cpu_template,omitempty"`
	HugePages   string `json:"huge_pages,omitempty"`
}

type fcBootSource struct {
	KernelImagePath string `json:"kernel_image_path"`
	BootArgs        string `json:"boot_args"`
}

type fcDrive struct {
	DriveID      string `json:"drive_id"`
	PathOnHost   string `json:"path_on_host"`
	IsRootDevice bool   `json:"is_root_device"`
	IsReadOnly   bool   `json:"is_read_only"`
	IOEngine     string `json:"io_engine,omitempty"`
	Discard      bool   `json:"discard,omitempty"`
	// Of our build only (see fc_fork.go), but for the last two.
	WriteZeroes bool `json:"write_zeroes,omitempty"`
	DirectIO    bool `json:"direct_io,omitempty"`
	BlockSize   int  `json:"blk_size,omitempty"`
	NumQueues   int  `json:"num_queues,omitempty"`
}

type fcVsock struct {
	GuestCID uint32 `json:"guest_cid"`
	UDSPath  string `json:"uds_path"`
}

type fcAction struct {
	ActionType string `json:"action_type"`
}

type fcVMState struct {
	State string `json:"state"`
}

type fcSnapshotCreate struct {
	SnapshotType string `json:"snapshot_type"`
	SnapshotPath string `json:"snapshot_path"`
	MemFilePath  string `json:"mem_file_path,omitempty"`
	Sync         *bool  `json:"sync_snapshot_files,omitempty"`
	// Of our build only (see fc_fork.go): the file with where the memory is, in
	// place of the memory, and whether the connections of this VM go on.
	MemMapPath string `json:"mem_map_path,omitempty"`
	KeepVsock  bool   `json:"keep_vsock_connections,omitempty"`
}

type fcMemBackend struct {
	BackendType string `json:"backend_type"`
	BackendPath string `json:"backend_path"`
}

type fcSnapshotLoad struct {
	SnapshotPath  string       `json:"snapshot_path"`
	MemBackend    fcMemBackend `json:"mem_backend"`
	ResumeVM      bool         `json:"resume_vm"`
	HugePages     string       `json:"huge_pages,omitempty"`
	VsockOverride *fcVsock     `json:"vsock_override,omitempty"`
}

// reserve claims an id, with the lowest free slot.
func (f *Firecracker) reserve(id string) error {
	if err := checkID(id); err != nil {
		return fmt.Errorf("runtime/firecracker: %w", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.slots[id]; ok {
		return fmt.Errorf("runtime/firecracker: sandbox %s already exists", id)
	}
	used := make(map[int]bool, len(f.slots))
	for _, n := range f.slots {
		used[n] = true
	}
	n := 0
	for used[n] {
		n++
	}
	if f.slots == nil {
		f.slots = map[string]int{}
	}
	f.slots[id] = n
	return nil
}

// remove stops a sandbox's VMM and deletes what it had on the host. The id
// stays reserved when that fails: something may still be running or using the
// files.
func (f *Firecracker) remove(l fcLayout, id string, proc Process) error {
	if proc != nil {
		_ = proc.Kill()
		_ = proc.Wait()
	}
	if l.jailed {
		// The jailer never removes the cgroup it makes.
		if err := removeCgroup(f.cgroup(id)); err != nil {
			return fmt.Errorf("runtime/firecracker: %w", err)
		}
	}
	if err := os.RemoveAll(l.sandboxDir); err != nil {
		return fmt.Errorf("runtime/firecracker: remove sandbox %s: %w", id, err)
	}
	f.mu.Lock()
	in := f.insts[id]
	delete(f.insts, id)
	delete(f.slots, id)
	f.mu.Unlock()
	f.names.Delete(id)
	if in != nil {
		in.api.close()
	}
	return nil
}

// launch starts a VMM for a new sandbox: prepare puts its files in place,
// configure drives the API until the guest runs, answer waits until it is ready
// for the node. When any step fails nothing
// is left behind, including what EgressListen made for the id. When that can't
// be done either, the sandbox stays known, for Destroy and Close.
func (f *Firecracker) launch(ctx context.Context, spec Spec, prepare func(fcLayout) error, configure func(context.Context, *fcInst, *fcClient) error, answer func(context.Context) error) (*Instance, error) {
	f.launching.Add(1)
	defer f.launching.Add(-1)
	if err := f.reserve(spec.ID); err != nil {
		return nil, err
	}
	l := f.layout(spec.ID)
	var proc Process
	inst := &fcInst{id: spec.ID, spec: spec, layout: l, cpu: f.CPUTemplateName()}
	register := func() *fcInst {
		inst.proc, inst.started = proc, time.Now()
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.insts == nil {
			f.insts = map[string]*fcInst{}
		}
		f.insts[spec.ID] = inst
		return inst
	}
	fail := func(err error) (*Instance, error) {
		inst.paging.stop()
		inst.disk.stop()
		inst.api.close()
		rmErr := f.remove(l, spec.ID, proc)
		if rmErr != nil {
			register()
		}
		return nil, errors.Join(err, rmErr)
	}
	if err := os.MkdirAll(l.dir, 0o700); err != nil {
		return fail(err)
	}
	// The disk, the kernel and what the VMM needs in its directory.
	if err := tracedErr(ctx, "firecracker.prepare", func(context.Context) error { return prepare(l) }, telemetry.Bool("safepit.jailer", l.jailed)); err != nil {
		return fail(err)
	}
	if err := f.giveToVMM(l, spec.ID, "v.sock_10001"); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fail(fmt.Errorf("runtime/firecracker: egress socket: %w", err))
	}
	if err := f.stageSlots(l, spec.ID); err != nil {
		return fail(err)
	}
	files, err := os.ReadDir(l.dir)
	if err != nil {
		return fail(err)
	}
	// start returns neither when a new VMM may do better.
	start := func(ctx context.Context, fail func(error) (*Instance, error), try int) (*Instance, error) {
		_, vmm := telemetry.Start(ctx, "firecracker.vmm_start", telemetry.Int("safepit.try", try), telemetry.Bool("safepit.jailer", l.jailed))
		bin, dir, args := f.vmmCommand(l, spec)
		if proc, err = f.startVMM(ctx, l.apiSock, dir, bin, args); err != nil {
			proc = nil
			vmm.EndErr(&err)
			return fail(err)
		}
		// A VMM that exits, because of its configuration or of a guest that cannot
		// boot, ends every wait below.
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		if ep, ok := proc.(*execProcess); ok {
			boot := fail
			fail = func(err error) (*Instance, error) {
				select {
				case <-ep.done:
					err = fmt.Errorf("runtime/firecracker: the VMM of %s exited: %v", spec.ID, ep.err)
				default:
				}
				_, err = boot(err)
				// What it said last is on its way, once its VMM is gone.
				select {
				case <-ep.consoleRead:
				case <-time.After(time.Second):
				}
				if out := ep.console.String(); out != "" {
					err = fmt.Errorf("%w; the VM said: %s", err, out)
				}
				return nil, err
			}
			go func() {
				select {
				case <-ep.done:
					cancel()
				case <-ctx.Done():
				}
			}()
		}
		if err := waitAPIReady(ctx, l.apiSock, fcAPITimeout); err != nil {
			vmm.EndErr(&err)
			return fail(err)
		}
		vmm.End()
		f.pinVMM(spec.ID, proc) // before it has vCPUs
		inst.api, inst.proc = newFCClient(l.apiSock), proc
		if p, ok := proc.(interface{ consoleIno() uint64 }); ok {
			inst.console = p.consoleIno()
		}
		// The machine over the API and InstanceStart, or the load of a snapshot.
		cctx, configured := telemetry.Start(ctx, "firecracker.configure", telemetry.Int("safepit.try", try))
		err = configure(cctx, inst, inst.api)
		configured.EndErr(&err)
		if errors.Is(err, errForeignPage) && try < maxRestores && !inst.mayRun && inst.paging == nil && ctx.Err() == nil {
			inst.api.close()
			if cerr := f.clearVMM(l, spec.ID, proc, files); cerr != nil {
				return fail(errors.Join(err, cerr))
			}
			slog.InfoContext(ctx, "a VM is restored again: something else on this machine read its memory too early", "sandbox", spec.ID, "try", try, "err", err)
			proc = nil
			return nil, nil
		}
		if errors.Is(err, errCPUProfile) && ctx.Err() == nil {
			// The VMM keeps the profile it was given: another one starts without.
			inst.api.close()
			if cerr := f.clearVMM(l, spec.ID, proc, files); cerr != nil {
				return fail(errors.Join(err, cerr))
			}
			f.dropProfile(err)
			proc = nil
			return nil, nil
		}
		if err != nil {
			return fail(err)
		}
		// The first answer of the guest agent over vsock.
		if err := tracedErr(ctx, "firecracker.guest_ready", answer); err != nil {
			return fail(err)
		}
		return &Instance{ID: spec.ID, Runtime: f.Name(), StartedAt: register().started}, nil
	}
	for try := 1; ; try++ {
		if in, err := start(ctx, fail, try); in != nil || err != nil {
			return in, err
		}
	}
}

// maxRestores is how many VMMs are tried for one restore (see errForeignPage).
const maxRestores = 3

// clearVMM ends a VMM whose guest never ran, and removes what it and the jailer
// made, so that another can start on the files that were there before.
func (f *Firecracker) clearVMM(l fcLayout, id string, proc Process, files []os.DirEntry) error {
	_ = proc.Kill()
	_ = proc.Wait()
	if l.jailed {
		if err := removeCgroup(f.cgroup(id)); err != nil {
			return fmt.Errorf("runtime/firecracker: %w", err)
		}
	}
	now, err := os.ReadDir(l.dir)
	if err != nil {
		return err
	}
	for _, e := range now {
		if slices.ContainsFunc(files, func(was os.DirEntry) bool { return was.Name() == e.Name() }) {
			continue
		}
		if err := os.RemoveAll(filepath.Join(l.dir, e.Name())); err != nil {
			return err
		}
	}
	return nil
}

// Create makes a sandbox from a ready VM or its template's snapshot, or boots it.
func (f *Firecracker) createVM(ctx context.Context, spec Spec) (*Instance, error) {
	if dir, release := f.useWarm(spec); release != nil {
		if inst := f.createReady(ctx, spec, filepath.Base(dir)); inst != nil {
			release(false)
			inst.Path = "ready"
			return inst, nil
		}
		return f.createFromTemplate(ctx, spec, dir, release)
	}
	inst, err := f.boot(ctx, spec, false)
	if err == nil {
		f.wantWarm(spec)
	}
	return inst, err
}

// boot starts a sandbox, or the VM of a template snapshot: copy the template
// rootfs, start the VMM, configure it over the API (no network interface),
// start the instance and wait until the guest-agent answers /healthz.
func (f *Firecracker) boot(ctx context.Context, spec Spec, template bool) (*Instance, error) {
	return f.bootDisk(ctx, spec, template, func(l fcLayout) error { return f.templateDisk(spec, l.hostPath("rootfs.ext4")) })
}

// bootOn is boot with the disk that disk puts at the path it is given, instead
// of a copy of the template's.
func (f *Firecracker) bootOn(ctx context.Context, spec Spec, template bool, disk func(dst string) error) (*Instance, error) {
	if disk == nil {
		return f.boot(ctx, spec, template)
	}
	return f.bootDisk(ctx, spec, template, func(l fcLayout) error {
		if err := disk(l.hostPath("rootfs.ext4")); err != nil {
			return fmt.Errorf("runtime/firecracker: rootfs copy: %w", err)
		}
		return nil
	})
}

// bootDisk is boot with another root disk: disk makes rootfs.ext4 in the
// directory of the VM.
func (f *Firecracker) bootDisk(ctx context.Context, spec Spec, template bool, disk func(fcLayout) error) (*Instance, error) {
	var init string
	prepare := func(l fcLayout) error {
		if f.KernelPath == "" {
			return errors.New("runtime/firecracker: KernelPath is not configured")
		}
		if err := disk(l); err != nil {
			return err
		}
		rootfsDst := l.hostPath("rootfs.ext4")
		// Never cut the image: that would destroy its filesystem.
		st, err := os.Stat(rootfsDst)
		if err != nil {
			return fmt.Errorf("runtime/firecracker: rootfs: %w", err)
		}
		if init, err = diskInit(rootfsDst); err != nil {
			return fmt.Errorf("runtime/firecracker: rootfs: %w", err)
		}
		if size := int64(effectiveDiskMiB(spec)) << 20; size > st.Size() {
			if err := os.Truncate(rootfsDst, size); err != nil {
				return fmt.Errorf("runtime/firecracker: rootfs quota: %w", err)
			}
		}
		if err := os.Chmod(rootfsDst, 0o600); err != nil {
			return fmt.Errorf("runtime/firecracker: chmod rootfs: %w", err)
		}
		if l.jailed {
			if err := f.stageKernel(l, spec.ID); err != nil {
				return err
			}
		}
		if err := f.stageToolchain(l, spec); err != nil {
			return err
		}
		if err := f.giveToVMM(l, spec.ID, "rootfs.ext4"); err != nil {
			return fmt.Errorf("runtime/firecracker: chown rootfs: %w", err)
		}
		return nil
	}
	configure := func(ctx context.Context, in *fcInst, api *fcClient) error {
		l := in.layout
		in.ownMemory = true
		var cpu any
		profile := f.cpuProfile()
		in.cpu = f.CPUTemplateName()
		if profile != nil {
			in.cpu, cpu = profile.name, profile.config
		}
		type call struct {
			path string
			body any
		}
		calls := []call{
			{"/machine-config", fcMachineConfig{
				VCPUCount:   f.bootVCPUs(spec),
				MemSizeMiB:  effectiveMemoryMiB(spec),
				CPUTemplate: f.CPUTemplate,
				HugePages:   f.hugePages(effectiveMemoryMiB(spec)),
			}},
			{"/cpu-config", cpu},
			{"/boot-source", fcBootSource{KernelImagePath: f.kernelImagePath(l), BootArgs: f.bootArgs(spec.guestName(), init, template) + f.liveArgs(spec)}},
			{"/drives/rootfs", f.rootDrive(l)},
			{"/vsock", fcVsock{GuestCID: fcGuestCID, UDSPath: l.vsockArg}},
			{"/balloon", f.balloon()},
			{"/hotplug/memory", f.hotplugMemory(spec)},
			{"/pmem/toolchain", f.toolchainDevice(l)},
		}
		for _, d := range f.slotDrives(l) {
			calls = append(calls, call{"/drives/" + d.DriveID, d})
		}
		for _, c := range append(calls, call{"/actions", fcAction{ActionType: "InstanceStart"}}) {
			if c.body == nil {
				continue
			}
			if err := api.put(ctx, c.path, c.body); err != nil {
				if profile != nil && profileRefused(c.path, err) {
					return fmt.Errorf("%w: %w", errCPUProfile, err)
				}
				return err
			}
		}
		return nil
	}
	return f.launch(ctx, spec, prepare, configure, func(ctx context.Context) error { return f.waitGuest(ctx, spec.ID) })
}

// templateDisk copies the root disk image of the template.
func (f *Firecracker) templateDisk(spec Spec, dst string) error {
	if f.TemplatesDir == "" {
		return errors.New("runtime/firecracker: TemplatesDir is not configured")
	}
	rootfs := f.templateRootfs(spec)
	if _, err := os.Stat(rootfs); errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("runtime/firecracker: %w: %w", &NoTemplateError{templateName(spec)}, err)
	}
	if err := cloneOrCopy(rootfs, dst); err != nil {
		return fmt.Errorf("runtime/firecracker: rootfs copy: %w", err)
	}
	return nil
}

// kernelImagePath is the kernel path passed to /boot-source: absolute inside
// a jailer chroot (staged there), or the host KernelPath when not jailed.
func (f *Firecracker) kernelImagePath(l fcLayout) string {
	if l.jailed {
		return l.vmmPath("kernel")
	}
	return f.KernelPath
}

// stageKernel puts a copy (or hard link) of the kernel into the jail root so
// the jailed Firecracker can read it.
func (f *Firecracker) stageKernel(l fcLayout, id string) error {
	src := f.KernelPath
	dst := l.hostPath("kernel")
	if err := cloneOrCopy(src, dst); err != nil {
		return fmt.Errorf("runtime/firecracker: stage kernel: %w", err)
	}
	if err := os.Chmod(dst, 0o600); err != nil {
		return err
	}
	if err := f.giveToVMM(l, id, "kernel"); err != nil {
		return fmt.Errorf("runtime/firecracker: chown kernel: %w", err)
	}
	return nil
}

func (f *Firecracker) waitGuest(ctx context.Context, id string) error {
	err := waitStarted(ctx, f.BootTimeout, fcPollInterval, func(ctx context.Context) (net.Conn, error) {
		return f.Dial(ctx, id, proto.VsockControlPort)
	})
	if err != nil {
		return fmt.Errorf("runtime/firecracker: guest %s did not answer /healthz: %w", id, err)
	}
	return nil
}

// hugePages asks the host kernel for 2 MiB pages under the guest's memory. The
// first touch of a page leaves the VM, which costs microseconds on bare metal
// and over 100 µs where the host is a VM itself: 512 times fewer of them is
// most of a boot. Transparent needs no pool and falls back to small pages.
func (f *Firecracker) hugePages(memMiB int) string {
	if memMiB%2 == 0 && f.versionAtLeast(1, 17) {
		return "Transparent"
	}
	return ""
}

// rootDrive is the sandbox's disk. With discard, what the guest trims becomes a
// hole in the file (see Trimmer), which only the Sync engine of the official
// Firecracker can do. A snapshot keeps the drive it was made with, so this is part
// of warmKey.
func (f *Firecracker) rootDrive(l fcLayout) fcDrive {
	d := fcDrive{DriveID: "rootfs", PathOnHost: l.vmmPath("rootfs.ext4"), IsRootDevice: true}
	if f.fork() {
		return f.forkDrive(d)
	}
	if f.Trims() {
		d.IOEngine, d.Discard = "Sync", true
	}
	return d
}

// Trims implements Trimmer. A VM from a snapshot of before may still not.
func (f *Firecracker) Trims() bool { return f.versionAtLeast(1, 17) }

// versionAtLeast is false for a version that is not known.
func (f *Firecracker) versionAtLeast(major, minor int) bool {
	return versionAtLeast(f.FirecrackerVersion, major, minor)
}

// versionAtLeast says whether the line `firecracker --version` writes first is
// at least major.minor.
func versionAtLeast(version string, major, minor int) bool {
	_, v, _ := strings.Cut(version, " v")
	var ma, mi int
	if n, _ := fmt.Sscanf(v, "%d.%d", &ma, &mi); n != 2 {
		return false
	}
	return ma > major || ma == major && mi >= minor
}

func (f *Firecracker) get(id string) (*fcInst, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	in, ok := f.insts[id]
	if !ok {
		return nil, ErrNotFound
	}
	return in, nil
}

// Dial is real: it is just Firecracker's vsock handshake on a Unix socket.
func (f *Firecracker) Dial(ctx context.Context, id string, port uint32) (net.Conn, error) {
	c, err := dialGuestSocket(ctx, f.vsockPath(id))
	if err != nil {
		return nil, err
	}
	return transport.FirecrackerHandshake(ctx, c, port)
}

// apiFor returns a sandbox and the client of its VMM, which stays the sandbox's:
// remove closes it.
func (f *Firecracker) apiFor(id string) (*fcInst, *fcClient, error) {
	in, err := f.get(id)
	if err != nil {
		return nil, nil, err
	}
	return in, in.api, nil
}

func (f *Firecracker) setVMState(ctx context.Context, api *fcClient, state string) error {
	return api.patch(ctx, "/vm", fcVMState{State: state})
}

func (f *Firecracker) pauseVM(ctx context.Context, id string) error {
	return f.setPaused(ctx, id, true)
}

func (f *Firecracker) resumeVM(ctx context.Context, id string) error {
	return f.setPaused(ctx, id, false)
}

func (f *Firecracker) setPaused(ctx context.Context, id string, paused bool) error {
	in, api, err := f.apiFor(id)
	if err != nil {
		return err
	}
	f.mu.Lock()
	stopped := in.stopped
	f.mu.Unlock()
	if stopped {
		return fmt.Errorf("runtime/firecracker: the VMM of %s ended with its hibernation", id)
	}
	state := "Resumed"
	if paused {
		state = "Paused"
	}
	if err := f.setVMState(ctx, api, state); err != nil {
		return err
	}
	f.mu.Lock()
	in.paused = paused
	f.mu.Unlock()
	return nil
}

// roomForMemoryFile lets the VMM of a paused VM write its memory file. The page
// cache of that file counts for its cgroup next to the guest's memory, and on a
// disk that is slow to take it the kernel would kill the VMM. Call the result
// once the file is gone.
func (f *Firecracker) roomForMemoryFile(in *fcInst) (restore func()) {
	if !in.layout.jailed {
		return func() {}
	}
	// A fork reads its file while the source runs, and may be forked, again.
	add := func(n int) error {
		in.roomMu.Lock()
		defer in.roomMu.Unlock()
		in.memFiles += n
		return f.limitMemory(f.cgroup(in.id), in.spec, int64(in.memFiles*effectiveMemoryMiB(in.spec))<<20)
	}
	_ = add(1) // without it the snapshot may still succeed
	return sync.OnceFunc(func() {
		if err := add(-1); err != nil && !errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.ENODEV) {
			slog.Error("the memory limit of a sandbox is still raised", "sandbox", in.id, "err", err)
		}
	})
}

// limitMemory sets both memory limits of a VMM, with room for extra bytes. An
// older kernel or jail may have no memory.high; memory.max alone is the limit then.
func (f *Firecracker) limitMemory(cgroup string, spec Spec, extra int64) error {
	if err := writeLimit(filepath.Join(cgroup, "memory.max"), fcMemoryMaxBytes(spec)+extra); err != nil {
		return err
	}
	if err := writeLimit(filepath.Join(cgroup, "memory.high"), effectiveMemoryLimitBytes(spec)+extra); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// freeze pauses a VM and has its VMM write snap.state and snap.mem in its
// directory. thaw lets the VM run again, unless it was paused before; it is to
// be called even after an error. goesOn: this VM is still wanted afterwards, and
// so are its connections.
func (f *Firecracker) freeze(ctx context.Context, in *fcInst, api *fcClient, goesOn bool) (thaw func() error, err error) {
	if thaw, err = f.stop(ctx, in, api); err != nil {
		return thaw, err
	}
	// Restore left its own here; the VMM may still have them mapped, which the
	// removal does not disturb.
	removeSnapshot(in.layout)
	return thaw, f.writeSnapshot(ctx, in, api, goesOn)
}

// stop is the first half of freeze: the VM is paused, and its files stay as they
// are until thaw.
func (f *Firecracker) stop(ctx context.Context, in *fcInst, api *fcClient) (thaw func() error, err error) {
	thaw = func() error { return nil }
	if err := in.whole(ctx); err != nil {
		return thaw, err
	}
	if err := f.noVolumes(in); err != nil {
		return thaw, err
	}
	f.mu.Lock()
	paused := in.paused
	f.mu.Unlock()
	if !paused {
		thaw = func() error {
			ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), fcAPITimeout)
			defer cancel()
			return f.setVMState(ctx, api, "Resumed")
		}
		if err := f.setVMState(ctx, api, "Paused"); err != nil {
			return thaw, err
		}
	}
	return thaw, nil
}

// writeSnapshot has the VMM of a paused VM write snap.state and snap.mem in its
// directory. The files are only passed on: whoever keeps one syncs its own copy.
//
// A Diff snapshot of a VM that tracks no dirty pages has the pages that its VMM
// has in memory, and holes for the others. When those are all zero this is the
// whole memory, without writing out what the guest never touched: a few times
// less for a small guest. A page in swap is left out too. It stays there while
// the VM is paused, so it is enough to look afterwards and take a Full one then.
func (f *Firecracker) writeSnapshot(ctx context.Context, in *fcInst, api *fcClient, goesOn bool) error {
	req := f.snapshotRequest(in, goesOn)
	req.MemFilePath = in.layout.vmmPath("snap.mem")
	if vmm, ok := in.proc.(interface{ swapped() bool }); ok && in.ownsMemory() && versionAtLeast(in.version(f), 1, 16) {
		diff := req
		diff.SnapshotType = "Diff"
		if err := api.put(ctx, "/snapshot/create", diff); err != nil || !vmm.swapped() {
			return err
		}
	}
	return api.put(ctx, "/snapshot/create", req)
}

// snapshotRequest is a request for a snapshot that still has to say what becomes of
// the memory. A snapshot ends the vsock connections of its VM, except with our build
// when goesOn asks for them.
func (f *Firecracker) snapshotRequest(in *fcInst, goesOn bool) fcSnapshotCreate {
	req := fcSnapshotCreate{SnapshotType: "Full", SnapshotPath: in.layout.vmmPath("snap.state")}
	if versionAtLeast(in.version(f), 1, 17) {
		req.Sync = new(bool)
	}
	req.KeepVsock = goesOn && isSafepitFork(in.version(f))
	return req
}

// swapped reports whether a part of the process is in swap, or may be. The
// counters in /proc/PID/status are not exact; this walks the page tables.
func (p *execProcess) swapped() bool { return swappedPID(p.pid()) }

func swappedPID(pid int) bool {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/smaps_rollup", pid))
	return err != nil || swapInSmaps(string(b)) != 0
}

// swapInSmaps is the KiB in swap that smaps_rollup lists, or -1.
func swapInSmaps(s string) int {
	_, rest, _ := strings.Cut(s, "\nSwap:")
	var kib int
	if n, _ := fmt.Sscanf(rest, "%d kB", &kib); n != 1 {
		return -1
	}
	return kib
}

func removeSnapshot(l fcLayout) {
	_ = os.Remove(l.hostPath("snap.state"))
	_ = os.Remove(l.hostPath("snap.mem"))
	_ = os.Remove(l.hostPath(memoryMap))
}

func (f *Firecracker) snapshotVM(ctx context.Context, id string, store snapshot.SnapshotStore, prefix string) (*snapshot.Manifest, error) {
	return f.snapshot(ctx, id, store, prefix, true)
}

// snapshot is Snapshot. goesOn is as for freeze.
func (f *Firecracker) snapshot(ctx context.Context, id string, store snapshot.SnapshotStore, prefix string, goesOn bool) (_ *snapshot.Manifest, err error) {
	in, api, err := f.apiFor(id)
	if err != nil {
		return nil, err
	}
	l := in.layout
	// The VM stands still while its memory and state are written.
	_, frozen := telemetry.Start(ctx, "firecracker.write_snapshot", telemetry.Bool("safepit.goes_on", goesOn))
	mem, thaw, room, err := f.freezeFor(ctx, in, api, store, goesOn)
	frozen.EndErr(&err)
	defer room()
	defer removeSnapshot(l)
	defer func() { err = errors.Join(err, thaw()) }()
	if err != nil {
		return nil, err
	}
	parts, err := openParts(l, mem, false)
	defer closeParts(parts)
	if err != nil {
		return nil, fmt.Errorf("runtime/firecracker: %w", err)
	}
	m := f.manifest(in, prefix)
	// A store with blocks does not send what the template's image has.
	if err := tracedErr(ctx, "snapshot.store", func(ctx context.Context) error {
		if err := storeParts(ctx, store, m, prefix, parts, f.templateRootfs(in.spec)); err != nil {
			return err
		}
		return snapshot.PutManifest(ctx, store, prefix, m)
	}, telemetry.Int("safepit.snapshot.parts", len(parts))); err != nil {
		return nil, err
	}
	return m, nil
}

// manifest describes the snapshot of in under prefix.
func (f *Firecracker) manifest(in *fcInst, prefix string) *snapshot.Manifest {
	return &snapshot.Manifest{
		SandboxID: in.id,
		Runtime:   f.Name(),
		Template:  templateName(in.spec),
		CreatedAt: time.Now().UTC(),
		Parts: map[string]string{
			"mem":     prefix + "mem",
			"vmstate": prefix + "vmstate",
			"rootfs":  prefix + "rootfs",
		},
		CPUTemplate:        cmp.Or(in.cpu, f.CPUTemplateName()),
		FirecrackerVersion: f.withToolchain(in),
		VCPUs:              in.spec.VCPUs,
		MemoryMiB:          in.spec.MemoryMiB,
		NoTemplate:         in.spec.NoTemplate,
	}
}

// snapshotFiles are the files of a frozen VM that make its snapshot.
func snapshotFiles(l fcLayout) []struct{ part, path string } {
	return []struct{ part, path string }{
		{"mem", l.hostPath("snap.mem")},
		{"vmstate", l.hostPath("snap.state")},
		{"rootfs", l.hostPath("rootfs.ext4")},
	}
}

// Hibernate implements Hibernator. On a disk store on the file system of the
// VMs, the snapshot is the files that the VMM wrote and the sandbox's own disk,
// given to the store: nothing is copied, and the memory is written once. A VMM
// that was broken into could still write them through what it holds open, so
// they are the snapshot's only once it is gone: Hibernate ends it, then makes
// them the node's. A file that can't be linked is copied, as by Snapshot.
func (f *Firecracker) hibernateVM(ctx context.Context, id string, store snapshot.SnapshotStore, prefix string) (_ *snapshot.Manifest, err error) {
	lk, ok := store.(snapshot.Linker)
	if !ok {
		return f.snapshot(ctx, id, store, prefix, false)
	}
	in, api, err := f.apiFor(id)
	if err != nil {
		return nil, err
	}
	l := in.layout
	defer f.roomForMemoryFile(in)()
	defer removeSnapshot(l)
	thaw, err := f.freeze(ctx, in, api, false)
	var linked []string
	defer func() {
		if err != nil {
			// The VM may run again, and its disk with it.
			for _, key := range linked {
				_ = store.Delete(context.WithoutCancel(ctx), key)
			}
			err = errors.Join(err, thaw())
		}
	}()
	if err != nil {
		return nil, err
	}
	m := f.manifest(in, prefix)
	for _, u := range snapshotFiles(l) {
		key := m.Parts[u.part]
		err := handOver(lk, key, u.path)
		if err == nil {
			linked = append(linked, key)
		} else if errors.Is(err, syscall.EXDEV) {
			err = uploadFile(ctx, store, m, prefix, u.part, u.path, snapshot.BlockOptions{})
		}
		if err != nil {
			return nil, fmt.Errorf("runtime/firecracker: hibernate %s: %w", u.part, err)
		}
	}
	if err := snapshot.PutManifest(ctx, store, prefix, m); err != nil {
		return nil, err
	}
	if in.proc != nil {
		if err := in.proc.Kill(); err != nil {
			return nil, fmt.Errorf("runtime/firecracker: hibernate: stop the VMM: %w", err)
		}
		_ = in.proc.Wait()
	}
	f.mu.Lock()
	in.stopped = true
	f.mu.Unlock()
	for _, key := range linked {
		if err := ownBlob(lk, key); err != nil {
			f.mu.Lock()
			in.lost = "its hibernation failed: " + err.Error()
			f.mu.Unlock()
			return nil, fmt.Errorf("runtime/firecracker: hibernate: %w", err)
		}
	}
	return m, nil
}

// handOver gives the store a file of a sandbox's directory, the file itself.
// Only a regular file, as openRegular: a VMM that was broken into may put a
// symlink there, or another file between the check and the link.
func handOver(store snapshot.Linker, key, path string) error {
	fh, err := openRegular(path)
	if err != nil {
		return err
	}
	defer fh.Close()
	want, err := fh.Stat()
	if err != nil {
		return err
	}
	if err := store.Link(key, path); err != nil {
		return err
	}
	blob, err := store.LocalPath(key)
	if err != nil {
		return err
	}
	if got, err := os.Lstat(blob); err != nil || !os.SameFile(got, want) {
		_ = os.Remove(blob)
		return cmp.Or(err, fmt.Errorf("%s changed while it was handed over", path))
	}
	return nil
}

// ownBlob makes a blob that a VMM had the node's, which nobody else may write.
func ownBlob(store snapshot.LocalPather, key string) error {
	p, err := store.LocalPath(key)
	if err != nil {
		return err
	}
	return ownFile(p)
}

func ownFile(p string) error {
	if err := os.Lchown(p, os.Getuid(), os.Getgid()); err != nil {
		return err
	}
	return os.Chmod(p, 0o600)
}

// uploadFile stores a file from a sandbox's directory as the part of m
// under prefix: as blocks on a store that keeps them, else whole.
func uploadFile(ctx context.Context, store snapshot.SnapshotStore, m *snapshot.Manifest, prefix, part, path string, opt snapshot.BlockOptions) error {
	fh, err := openRegular(path)
	if err != nil {
		return err
	}
	defer fh.Close()
	_, err = snapshot.PutFile(ctx, store, m, prefix, part, fh, opt)
	return err
}

// templateRootfs is the root disk image of a sandbox's template.
func (f *Firecracker) templateRootfs(spec Spec) string {
	if f.TemplatesDir == "" {
		return ""
	}
	return filepath.Join(f.TemplatesDir, templateName(spec), "rootfs.ext4")
}

// openRegular opens a file from a sandbox's directory. A VMM that was broken
// into can put anything at that name in its jail, so only a regular file is
// read, never what a symlink points to.
func openRegular(path string) (*os.File, error) {
	fh, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	st, err := fh.Stat()
	if err == nil && !st.Mode().IsRegular() {
		err = fmt.Errorf("%s is not a regular file", path)
	}
	if err != nil {
		fh.Close()
		return nil, err
	}
	return fh, nil
}

func (f *Firecracker) restoreVM(ctx context.Context, spec Spec, store snapshot.SnapshotStore, m *snapshot.Manifest) (*Instance, error) {
	if m != nil && m.Runtime == f.Name() && m.RootOnly {
		return f.bootFrom(ctx, spec, store, m)
	}
	return f.restore(ctx, spec, store, m, false)
}

// Wake implements Hibernator. On a disk store on the file system of the VMs,
// the guest runs on the disk of its snapshot, without a copy; memory and
// vmstate are linked as by Restore. The guest runs only once the VM is whole:
// before that, a failure leaves the disk the node's again and the snapshot as
// it was.
func (f *Firecracker) wakeVM(ctx context.Context, spec Spec, store snapshot.SnapshotStore, m *snapshot.Manifest) (*Instance, error) {
	return f.restore(ctx, spec, store, m, true)
}

// restore is Restore, and Wake when wake is set.
func (f *Firecracker) restore(ctx context.Context, spec Spec, store snapshot.SnapshotStore, m *snapshot.Manifest, wake bool) (*Instance, error) {
	_, takes := store.(snapshot.Linker)
	takes = takes && wake
	taken := "" // the blob that is the sandbox's disk
	// What is read from blocks in the store without a copy in its cache: the
	// disk while the VMM starts, the memory even while the guest runs.
	var paged *pagedRestore
	var copied chan error
	// late is a disk that is still copied while the guest runs.
	var late *arrival
	copyCtx, stopCopy := context.WithCancel(ctx)
	defer func() {
		stopCopy()
		if copied != nil {
			<-copied
		}
	}()
	prepare := func(l fcLayout) (err error) {
		if m == nil {
			return errors.New("runtime/firecracker: nil manifest")
		}
		if m.Runtime != f.Name() {
			return fmt.Errorf("runtime/firecracker: cannot restore a %q snapshot", m.Runtime)
		}
		if m.CPUTemplate != f.CPUTemplateName() {
			return fmt.Errorf("runtime/firecracker: snapshot cpu_template %q differs from node %q", m.CPUTemplate, f.CPUTemplateName())
		}
		if err := f.checkMadeBy(m.FirecrackerVersion); err != nil {
			return err
		}
		memKey, stateKey, rootKey := m.Part("mem"), m.Part("vmstate"), m.Part("rootfs")
		if memKey == "" || stateKey == "" || rootKey == "" {
			return errors.New("runtime/firecracker: manifest is missing mem, vmstate or rootfs")
		}
		if err := f.restoreToolchain(ctx, l, spec, m); err != nil {
			return err
		}
		// Blocks of the template's image are read here when it has them.
		snapshot.HintBase(store, f.templateRootfs(spec))
		// Memory and vmstate go in the sandbox dir: hard links to the blobs
		// when the store keeps them on disk (LocalPather), copies when it is
		// on another filesystem or remote. The jailed VMM sees nothing else,
		// and no VMM can lose a file that the store evicts or deletes before
		// it is opened.
		lp, hasLocal := store.(snapshot.LocalPather)
		localPath := func(key string) (string, bool) {
			if !hasLocal {
				return "", false
			}
			p, err := lp.LocalPath(key)
			return p, err == nil && p != ""
		}
		// A blob that is gone by the time it is used was evicted for another
		// restore: it is read from the store.
		place := func(key, name string) error {
			if p, ok := localPath(key); ok {
				err := f.stageBlob(p, l, spec.ID, name)
				if !errors.Is(err, fs.ErrNotExist) {
					return err
				}
			}
			return f.fetchFile(ctx, store, key, l, spec.ID, name)
		}
		var disk *snapshot.Paged
		if spec.OwnSnapshot {
			if paged, disk, err = f.openPaged(ctx, store, m); err != nil {
				return fmt.Errorf("runtime/firecracker: fetch mem and rootfs: %w", err)
			}
		}
		if disk != nil && paged != nil && f.fork() {
			if late, err = f.startArrival(ctx, l, spec.ID, "rootfs.ext4", disk); err != nil {
				disk.Close()
				return fmt.Errorf("runtime/firecracker: restore rootfs: %w", err)
			}
		} else if disk != nil {
			out, err := f.newSized(l, spec.ID, "rootfs.ext4", disk.Size())
			if err != nil {
				disk.Close()
				return fmt.Errorf("runtime/firecracker: restore rootfs: %w", err)
			}
			copied = make(chan error, 1)
			go func() {
				defer close(copied)
				defer disk.Close()
				if err := errors.Join(disk.CopyTo(copyCtx, out), out.Close()); err != nil {
					copied <- fmt.Errorf("runtime/firecracker: restore rootfs: %w", err)
				}
			}()
		}
		if paged == nil {
			if err = place(memKey, "snap.mem"); err != nil {
				return fmt.Errorf("runtime/firecracker: fetch mem: %w", err)
			}
		}
		if disk != nil || paged != nil {
			err = f.fetchFile(ctx, store, stateKey, l, spec.ID, "snap.state")
		} else {
			err = place(stateKey, "snap.state")
		}
		if err != nil {
			return fmt.Errorf("runtime/firecracker: fetch vmstate: %w", err)
		}
		if disk != nil {
			return nil
		}
		// The rootfs is the sandbox's own copy, or after its own hibernation
		// the blob itself.
		p, ok := localPath(rootKey)
		if ok {
			if takes && os.Link(p, l.hostPath("rootfs.ext4")) == nil {
				taken = p
			} else {
				err = cloneOrCopy(p, l.hostPath("rootfs.ext4"))
				ok = !errors.Is(err, fs.ErrNotExist)
			}
		}
		if ok {
			if err == nil {
				// The blob may be read-only.
				err = os.Chmod(l.hostPath("rootfs.ext4"), 0o600)
			}
			if err == nil {
				err = f.giveToVMM(l, spec.ID, "rootfs.ext4")
			}
		} else {
			err = f.fetchFile(ctx, store, rootKey, l, spec.ID, "rootfs.ext4")
		}
		if err != nil {
			return fmt.Errorf("runtime/firecracker: restore rootfs: %w", err)
		}
		return nil
	}
	diskThere := func() error {
		if copied == nil {
			return nil
		}
		return <-copied // nil once it is closed
	}
	configure, loaded := f.restoring(nil, diskThere)
	leave := func() {}
	defer func() { loaded(); leave() }()
	mayRun := false
	var pg, pgDisk *paging
	inst, err := f.launch(ctx, spec, prepare, func(ctx context.Context, in *fcInst, api *fcClient) (err error) {
		in.wake, in.cpu = taken != "", m.CPUTemplate
		if paged != nil {
			leave() // the turn of a VMM that is gone (see maxRestores)
			disk := diskThere
			if late != nil {
				disk = func() error { return f.diskLater(ctx, in, api, late) }
			}
			err = f.loadPaged(ctx, in, api, paged, disk, func(l func()) { leave = l })
			pg, pgDisk = in.paging, in.disk
		} else {
			err = configure(ctx, in, api)
		}
		mayRun = in.mayRun
		return err
	}, func(ctx context.Context) error {
		for {
			// A store that is slow is not a guest that hangs.
			pending := pg.pending() || pgDisk.pending()
			err := f.waitGuest(ctx, spec.ID)
			var late *StartTimeoutError
			if !pending || !errors.As(err, &late) {
				return err
			}
		}
	})
	if paged != nil && pg == nil {
		paged.mem.Close()
	}
	if err != nil && late != nil {
		late.stop()
	}
	if err == nil || taken == "" {
		return inst, err
	}
	// The blob is whole only if no guest ran on it and no VMM is left to
	// write it.
	if _, gone := f.get(spec.ID); gone != nil && !mayRun {
		rerr := ownFile(taken)
		if rerr == nil {
			return nil, err
		}
		err = errors.Join(err, rerr)
	}
	return nil, fmt.Errorf("%w: %w", ErrSnapshotUsed, err)
}

// restoring is the configure step of a sandbox that has snap.state and snap.mem
// in its directory. mem, unless it is nil or returns nil, is the memory file
// instead: the node fills the memory from it and the VMM never sees it. disk
// returns once the root disk is complete. The caller says with done that the
// guest answers, or that its VMM is gone, more than once if it likes: a load may
// keep its turn until then.
func (f *Firecracker) restoring(mem func() *os.File, disk func() error) (configure func(context.Context, *fcInst, *fcClient) error, done func()) {
	leave := func() {}
	configure = func(ctx context.Context, in *fcInst, api *fcClient) error {
		leave() // the turn of a VMM that is gone (see maxRestores)
		var file *os.File
		if mem != nil {
			file = mem()
		}
		return f.loadSnapshot(ctx, in, api, file, disk, func(l func()) { leave = l })
	}
	return configure, func() { leave() }
}

// loadSnapshot restores a VM and lets it run once its disk is complete.
//
// The load takes a turn at f.restores. With its memory filled by the node, the
// turn ends when Firecracker has loaded the snapshot: the rest of the memory,
// the disk and the start of the guest, which finds all of its memory, hold up
// nobody. Else the guest faults its memory in while it starts, which is what
// must not happen many times at once on nested KVM, and the turn is kept until
// the caller of restoring ends it. So is that of a load that failed, whose VMM
// may still be at it. keep gets what ends the turn.
func (f *Firecracker) loadSnapshot(ctx context.Context, in *fcInst, api *fcClient, file *os.File, disk func() error, keep func(leave func())) (err error) {
	ctx, span := telemetry.Start(ctx, "firecracker.load_snapshot")
	defer span.EndErr(&err)
	l := in.layout
	load := fcSnapshotLoad{
		SnapshotPath:  l.vmmPath("snap.state"),
		MemBackend:    fcMemBackend{BackendType: "File", BackendPath: l.vmmPath("snap.mem")},
		ResumeVM:      true,
		VsockOverride: &fcVsock{UDSPath: l.vsockArg},
	}
	resume := func() error {
		in.mayRun = true
		return f.setVMState(ctx, api, "Resumed")
	}
	byVMM := func() error {
		if err := disk(); err != nil {
			return err
		}
		leave, err := f.restores.load(ctx)
		if err != nil {
			return err
		}
		keep(leave)
		if !in.wake {
			in.mayRun = true
			return api.put(ctx, "/snapshot/load", load)
		}
		// The guest runs on the disk of its snapshot: not before the load
		// went well, so that a failed one leaves the snapshot whole.
		load.ResumeVM = false
		if err := api.put(ctx, "/snapshot/load", load); err != nil {
			return err
		}
		return resume()
	}
	fill, pid := f.fillMemory, 0
	if vmm, ok := in.proc.(*execProcess); ok {
		pid = vmm.pid()
		if fill == nil {
			fill = loadMemory
		}
	}
	if fill == nil && file == nil {
		return byVMM()
	}
	given := file != nil
	if !given {
		var err error
		if file, err = openRegular(l.hostPath("snap.mem")); err != nil {
			return fmt.Errorf("runtime/firecracker: guest memory: %w", err)
		}
		defer file.Close()
	}
	huge := f.fillsMemory(file)
	switch {
	case huge == "" && given || fill == nil:
		return errors.New("runtime/firecracker: guest memory: the node cannot fill it")
	case huge == "":
		return byVMM()
	}

	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: l.hostPath("mem.sock"), Net: "unix"})
	if err != nil {
		return fmt.Errorf("runtime/firecracker: guest memory: %w", err)
	}
	defer ln.Close()
	if err := f.giveToVMM(l, in.id, "mem.sock"); err != nil {
		return fmt.Errorf("runtime/firecracker: guest memory: %w", err)
	}
	load.MemBackend = fcMemBackend{BackendType: "Uffd", BackendPath: l.vmmPath("mem.sock")}
	load.HugePages = huge
	// Not before all of its memory is there.
	load.ResumeVM = false
	filled, err := f.restores.fill(ctx)
	if err != nil {
		return err
	}
	defer filled()
	leave, err := f.restores.load(ctx)
	if err != nil {
		return err
	}
	keep(leave)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	loaded := make(chan error, 1)
	go func() {
		err := api.put(ctx, "/snapshot/load", load)
		if err != nil {
			cancel()
		} else {
			leave()
		}
		loaded <- err
	}()
	memErr := fill(ctx, ln, file, pid)
	if memErr != nil {
		memErr = fmt.Errorf("runtime/firecracker: guest memory: %w", memErr)
		cancel()
	}
	if err := errors.Join(<-loaded, memErr); err != nil {
		return err
	}
	filled()
	in.ownMemory = true
	// Nobody reads it again, and it may be the last name of a large file.
	_ = os.Remove(l.hostPath("snap.mem"))
	if err := disk(); err != nil {
		return err
	}
	return resume()
}

// fillsMemory says with which pages the node fills the memory of a VM from this
// file, before the VM runs; none when the VMM maps the file itself.
func (f *Firecracker) fillsMemory(mem *os.File) (pages string) {
	st, err := mem.Stat()
	if err == nil && f.fillMemory != nil {
		return "Transparent"
	}
	if err != nil || !canLoadMemory() || !eagerMemory(mem) {
		return ""
	}
	return f.hugePages(int(st.Size() >> 20))
}

// fetchFile streams a blob from the store into a file of the sandbox and
// prepares it for the jailed VMM when needed.
func (f *Firecracker) fetchFile(ctx context.Context, store snapshot.SnapshotStore, key string, l fcLayout, id, name string) error {
	rc, err := store.Get(ctx, key)
	if err != nil {
		return err
	}
	defer rc.Close()
	out, err := os.OpenFile(l.hostPath(name), os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, rc); err != nil {
		out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	return f.giveToVMM(l, id, name)
}

// stageBlob puts a snapshot blob in the sandbox dir. The VMM only reads it, so
// it is the same file, which stays the node's: a jailed VMM can neither write
// it nor change its mode. The store's own directory keeps other users away from it.
func (f *Firecracker) stageBlob(blob string, l fcLayout, id, name string) error {
	dst := l.hostPath(name)
	if os.Link(blob, dst) == nil {
		return os.Chmod(dst, 0o444)
	}
	if err := cloneOrCopy(blob, dst); err != nil {
		return err
	}
	return f.giveToVMM(l, id, name)
}

// Destroy forgets the sandbox only once it is really gone, so that a failed
// Destroy can be called again.
func (f *Firecracker) destroyVM(_ context.Context, id string) error {
	in, err := f.get(id)
	if err != nil {
		return f.destroySpared(id)
	}
	in.paging.stop()
	in.disk.stop()
	return f.remove(in.layout, id, in.proc)
}

func (f *Firecracker) Close() error {
	f.closeReady()
	f.closeWarm()
	f.mu.Lock()
	if f.retired {
		f.mu.Unlock()
		return nil
	}
	ids := make([]string, 0, len(f.insts))
	for id := range f.insts {
		ids = append(ids, id)
	}
	f.mu.Unlock()
	var firstErr error
	for _, id := range ids {
		if err := f.Destroy(context.Background(), id); err != nil && !errors.Is(err, ErrNotFound) && firstErr == nil {
			firstErr = err
		}
	}
	if f.lock != nil {
		f.lock.Close()
	}
	return firstErr
}

// execProcess is a VMM started by os/exec. It is reaped as soon as it exits.
type execProcess struct {
	cmd       *exec.Cmd
	console   console
	consoleNo uint64 // the inode of its pipe
	// consoleRead is closed once everything its pipe had is in console.
	consoleRead chan struct{}
	done        chan struct{}
	err         error // valid once done is closed
}

func (p *execProcess) pid() int                { return p.cmd.Process.Pid }
func (p *execProcess) consoleIno() uint64      { return p.consoleNo }
func (p *execProcess) exited() <-chan struct{} { return p.done }

// readConsole keeps the end of what comes out of r, until it is closed.
func (p *execProcess) readConsole(r *os.File) {
	go func() {
		defer close(p.consoleRead)
		readConsole(&p.console, r)
	}()
}

func readConsole(c *console, r *os.File) {
	defer r.Close()
	c.mu.Lock()
	c.from = r
	c.mu.Unlock()
	_, _ = io.Copy(c, r)
}

func (p *execProcess) stopConsole() { p.console.stop() }

func (p *execProcess) Kill() error {
	err := p.cmd.Process.Kill()
	if errors.Is(err, os.ErrProcessDone) {
		return nil
	}
	return err
}

func (p *execProcess) Wait() error {
	<-p.done
	return p.err
}

var _ Runtime = (*Firecracker)(nil)
var _ EgressBinder = (*Firecracker)(nil)
var _ Trimmer = (*Firecracker)(nil)
