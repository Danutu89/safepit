package runtime

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// A jailed VMM does not end with the node that started it: it lives in a
// cgroup of its own, outside the node's systemd unit, and the guest's console
// writes that nobody reads only fail. So a node that stops, crashes or is
// upgraded can leave its VMs running, and the next one takes them back (Adopt)
// instead of destroying them. The node keeps, encrypted, what tells it which
// process each VMM is (Kept); everything in the jail belongs to the VMM, which
// may have been broken into, so none of it is trusted for that.

// ErrNotKept is a sandbox that can't outlive the node's process: one without
// the jailer, one whose memory is still on its way (MemoryLoader), or one of
// another runtime.
var ErrNotKept = errors.New("runtime: this sandbox can't outlive the node's process")

// Kept is what the next process needs to take back a sandbox's VMM. The
// process is the one with this PID, start time and executable, since this
// boot of the machine, running as the sandbox's user in its cgroup.
type Kept struct {
	BootID    string `json:"boot_id"`
	PID       int    `json:"pid"`
	StartTime uint64 `json:"start_time"` // clock ticks after boot, /proc/PID/stat
	ExeDev    uint64 `json:"exe_dev"`
	ExeIno    uint64 `json:"exe_ino"`
	// Console is the inode of the pipe on the VMM's stdout and stderr.
	Console uint64 `json:"console"`
	Slot    int    `json:"slot"`
	// ExecName names the directory of its jail and its cgroup.
	ExecName           string `json:"exec_name"`
	FirecrackerVersion string `json:"firecracker_version,omitempty"`
	OwnMemory          bool   `json:"own_memory,omitempty"`
	// CPU is the profile that its guest was started with (cpu_config.go), empty
	// without one.
	CPU string `json:"cpu,omitempty"`
	// VM names its jail and its cgroup when the sandbox was made from a ready
	// VM; empty when that is the sandbox's own id.
	VM string `json:"vm,omitempty"`

	// Container is set for gVisor, in place of the above. Output is the pipe that
	// it writes to; it comes from the process that hands over.
	Container *KeptContainer `json:"container,omitempty"`
	Output    *os.File       `json:"-"`
}

// Keeper is implemented by runtimes whose sandboxes can outlive the node.
type Keeper interface {
	// Keep says what the next process needs to adopt the running or paused
	// sandbox id, or ErrNotKept.
	Keep(id string) (*Kept, error)
	// Adopt takes back a sandbox that a previous process kept, as spec, and
	// reports whether its VM is paused. When it fails the sandbox is a
	// leftover that SweepLeftovers removes. Several may be adopted at once, each
	// call for another sandbox, and all calls end before SweepLeftovers.
	Adopt(ctx context.Context, spec Spec, k *Kept) (paused bool, err error)
	// Spare leaves alone, also in SweepLeftovers, the VM of a sandbox that can't
	// be adopted because the node can't use its record. k is what the record
	// says about the VMM, nil when it can't be read at all; names are the ids
	// that the sandbox may have here. It returns false when no such VM runs. The
	// VM keeps all it has, for a later process to adopt. Here Destroy(id) ends it,
	// and nothing else knows it. It is called like Adopt.
	Spare(id string, k *Kept, names ...string) bool
	// Release forgets a sandbox without stopping it, for the next process.
	Release(id string)
	// SweepLeftovers removes what previous processes left that was neither
	// adopted nor spared. Runtimes opened with Options.KeepRunning wait for it.
	SweepLeftovers() error
}

// procInfo is what /proc says about a process.
type procInfo struct {
	StartTime      uint64
	UID            int
	Cgroup         string // in the cgroup v2 hierarchy: /<exec name>/<id>
	ExeDev, ExeIno uint64
	Console        uint64 // the pipe on its stdout; 0 when it is something else
}

// procSource looks at the processes of the machine. Tests replace it.
type procSource interface {
	bootID() (string, error)
	inspect(pid int) (procInfo, error)
	// attach returns a handle on a process that is not this one's child.
	attach(pid int) (Process, error)
	// openConsole opens for reading the pipe with this inode that the process
	// has on its stdout.
	openConsole(pid int, ino uint64) (*os.File, error)
	// peer is the process that listens on a Unix socket.
	peer(path string) (int, error)
	// inCgroup lists the processes in a cgroup.
	inCgroup(dir string) []int
}

func (f *Firecracker) procSrc() procSource {
	if f.procs != nil {
		return f.procs
	}
	return realProcs{}
}

// watchedVMM is a VMM whose process the node knows.
type watchedVMM interface {
	Process
	pid() int
	exited() <-chan struct{}
}

// leftover is the jail of a VMM of a previous process, until it is adopted or
// swept.
type leftover struct {
	cgroup, dir string
}

// fcInstanceInfo is Firecracker's GET /.
type fcInstanceInfo struct {
	State      string `json:"state"`
	VMMVersion string `json:"vmm_version"`
}

// Keep implements Keeper.
func (f *Firecracker) Keep(id string) (*Kept, error) {
	in, err := f.get(id)
	if err != nil {
		return nil, err
	}
	p, ok := in.proc.(interface{ pid() int })
	if !in.layout.jailed || !ok {
		return nil, ErrNotKept
	}
	if in.paging != nil && !in.ownsMemory() {
		// Without this process nobody brings the rest of its memory.
		return nil, ErrNotKept
	}
	if in.disk.pending() || in.disk.failed() || f.noVolumes(in) != nil {
		return nil, ErrNotKept
	}
	ps := f.procSrc()
	boot, err := ps.bootID()
	if err != nil {
		return nil, fmt.Errorf("runtime/firecracker: %w", err)
	}
	info, err := ps.inspect(p.pid())
	if err != nil {
		return nil, fmt.Errorf("runtime/firecracker: the VMM of %s: %w", id, err)
	}
	f.mu.Lock()
	slot := f.slots[id]
	f.mu.Unlock()
	k := &Kept{
		BootID: boot, PID: p.pid(), StartTime: info.StartTime, ExeDev: info.ExeDev, ExeIno: info.ExeIno,
		Console: in.console, Slot: slot, ExecName: filepath.Base(f.Binary),
		FirecrackerVersion: in.version(f), OwnMemory: in.ownsMemory(),
	}
	name := f.vmName(id)
	if name != id {
		k.VM = name
	}
	if in.cpu != f.CPUTemplate && in.cpu != f.HostCPU {
		k.CPU = in.cpu
	}
	if err := f.isVMM(name, k, info); err != nil {
		return nil, fmt.Errorf("runtime/firecracker: %w", err)
	}
	return k, nil
}

// isVMM checks that info is the process that k says, as the VMM with this name.
func (f *Firecracker) isVMM(name string, k *Kept, info procInfo) error {
	switch {
	case info.StartTime != k.StartTime:
		return errors.New("its process ended, and another one has its PID")
	case info.ExeDev != k.ExeDev || info.ExeIno != k.ExeIno:
		return errors.New("its process runs another program")
	case info.UID != f.JailerUID+k.Slot:
		return fmt.Errorf("its process runs as user %d, not %d", info.UID, f.JailerUID+k.Slot)
	case info.Cgroup != "/"+k.ExecName+"/"+name:
		return fmt.Errorf("its process is in the cgroup %q", info.Cgroup)
	case info.Console == 0 || info.Console != k.Console:
		return errors.New("its console is not the pipe the node gave it")
	}
	return nil
}

// Adopt implements Keeper.
func (f *Firecracker) Adopt(ctx context.Context, spec Spec, k *Kept) (paused bool, err error) {
	switch {
	case k == nil:
		return false, errors.New("runtime/firecracker: nothing says which process the VMM is")
	case f.Jailer == "":
		return false, fmt.Errorf("%w: this node runs Firecracker without its jailer", ErrNotKept)
	case k.ExecName != filepath.Base(f.Binary):
		return false, fmt.Errorf("runtime/firecracker: its VMM is %q, and this node runs %q", k.ExecName, filepath.Base(f.Binary))
	}
	name := cmp.Or(k.VM, spec.ID)
	if err := cmp.Or(checkID(spec.ID), checkID(name)); err != nil {
		return false, fmt.Errorf("runtime/firecracker: %w", err)
	}
	ps := f.procSrc()
	boot, err := ps.bootID()
	if err != nil {
		return false, fmt.Errorf("runtime/firecracker: %w", err)
	}
	if boot != k.BootID {
		return false, errors.New("runtime/firecracker: the machine restarted since: its VM is gone")
	}
	f.mu.Lock()
	left, ok := f.leftovers[name]
	if ok && f.slots[name] != k.Slot {
		ok = false
	}
	if _, taken := f.slots[spec.ID]; taken && name != spec.ID {
		ok = false
	}
	if ok {
		// From here on it is this call's, so no VM ever backs two sandboxes.
		delete(f.leftovers, name)
	}
	f.mu.Unlock()
	if !ok {
		return false, errors.New("runtime/firecracker: no VMM of a previous process is left for it")
	}
	defer func() {
		if err != nil {
			f.mu.Lock()
			f.leftovers[name] = left
			f.mu.Unlock()
		}
	}()

	// The handle first: once it is there the PID can't go to another process.
	proc, err := ps.attach(k.PID)
	if err != nil {
		return false, fmt.Errorf("runtime/firecracker: its VMM: %w", err)
	}
	// Not killed when something is wrong: it may be a process that only has
	// the PID now. A VMM that stays a leftover goes with its cgroup.
	fail := func(err error) (bool, error) {
		if c, ok := proc.(io.Closer); ok {
			c.Close()
		}
		return false, fmt.Errorf("runtime/firecracker: its VMM: %w", err)
	}
	info, err := ps.inspect(k.PID)
	if err != nil {
		return fail(err)
	}
	if err := f.isVMM(name, k, info); err != nil {
		return fail(err)
	}
	l := f.layoutOf(name)
	for _, sock := range []string{l.apiSock, l.hostPath("v.sock")} {
		pid, err := ps.peer(sock)
		if err != nil {
			return fail(err)
		}
		if pid != k.PID {
			return fail(fmt.Errorf("%s is not its socket", filepath.Base(sock)))
		}
	}
	console, err := ps.openConsole(k.PID, k.Console)
	if err != nil {
		return fail(fmt.Errorf("console: %w", err))
	}
	api := newFCClient(l.apiSock)
	defer func() {
		if err != nil {
			api.close()
		}
	}()
	actx, cancel := context.WithTimeout(ctx, fcAPITimeout)
	defer cancel()
	var vm fcInstanceInfo
	if err := api.do(actx, "GET", "/", nil, &vm); err != nil {
		console.Close()
		return fail(err)
	}
	switch vm.State {
	case "Paused":
		paused = true
	case "Running":
	default:
		console.Close()
		return fail(fmt.Errorf("its VM is %q", vm.State))
	}

	in := &fcInst{id: spec.ID, spec: spec, layout: l, proc: proc, started: time.Now(), paused: paused,
		ownMemory: k.OwnMemory, console: k.Console, api: api, cpu: cmp.Or(k.CPU, f.CPUTemplate, f.HostCPU)}
	in.vmmVersion = cmp.Or(k.FirecrackerVersion, f.FirecrackerVersion)
	if vm.VMMVersion != "" {
		in.vmmVersion = "Firecracker v" + strings.TrimPrefix(vm.VMMVersion, "v")
	}
	if p, ok := proc.(interface{ readConsole(*os.File) }); ok {
		p.readConsole(console)
	} else {
		console.Close()
	}
	// What a node killed in the middle of a snapshot left behind: the files,
	// and the room it made for them in the memory limit.
	removeSnapshot(l)
	_ = os.Remove(l.hostPath("mem.sock"))
	f.tools.prepare(l.hostPath(toolchainFile))
	if err := f.limitMemory(left.cgroup, spec, 0); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fail(fmt.Errorf("memory limit: %w", err))
	}
	f.mu.Lock()
	if name != spec.ID {
		f.slots[spec.ID] = f.slots[name]
		delete(f.slots, name)
		f.names.Store(spec.ID, name)
	}
	if f.insts == nil {
		f.insts = map[string]*fcInst{}
	}
	f.insts[spec.ID] = in
	f.mu.Unlock()
	if name != spec.ID {
		noteSandbox(l, spec.ID) // the version before may not have done it
	}
	f.pinVMM(spec.ID, proc) // the node before may not have done it
	return paused, nil
}

// writeLimit writes a cgroup file that the node made, through the jailer.
func writeLimit(path string, v int64) error { return writeCgroup(path, strconv.FormatInt(v, 10)) }

func writeCgroup(path, v string) error {
	fh, err := os.OpenFile(path, os.O_WRONLY|os.O_TRUNC, 0)
	if err != nil {
		return err
	}
	_, err = fh.WriteString(v)
	return errors.Join(err, fh.Close())
}

// sandboxNote is a file in the directory of a jail, outside what its VMM sees:
// the sandbox that a ready VM became. The name of such a VM says nothing, and
// the node's record of the sandbox may be unreadable.
const sandboxNote = "sandbox"

func noteSandbox(l fcLayout, id string) {
	if !l.jailed {
		return
	}
	if err := os.WriteFile(filepath.Join(l.sandboxDir, sandboxNote), []byte(id), 0o600); err != nil {
		slog.Warn("if the record of a sandbox can't be read after a restart of its node, its VM will not be found", "sandbox", id, "err", err)
	}
}

// Spare implements Keeper.
func (f *Firecracker) Spare(id string, k *Kept, names ...string) bool {
	if k != nil && k.VM != "" {
		names = []string{k.VM}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.spared[id]; ok {
		return false
	}
	var vms []string
	for name, left := range f.leftovers {
		mine := slices.Contains(names, name)
		if k == nil && !mine {
			note, err := os.ReadFile(filepath.Join(left.dir, sandboxNote))
			mine = err == nil && slices.Contains(names, string(note))
		}
		if mine && f.stillRuns(name, left, k) {
			vms = append(vms, name)
		}
	}
	if len(vms) == 0 {
		return false
	}
	if f.spared == nil {
		f.spared = map[string]map[string]leftover{}
	}
	f.spared[id] = map[string]leftover{}
	for _, name := range vms {
		f.spared[id][name] = f.leftovers[name]
		delete(f.leftovers, name) // its slot stays taken
	}
	return true
}

// stillRuns reports whether the VMM of k runs as the VM name, or without k
// whether anything runs there. Caller holds f.mu.
func (f *Firecracker) stillRuns(name string, left leftover, k *Kept) bool {
	ps := f.procSrc()
	if k == nil {
		return len(ps.inCgroup(left.cgroup)) > 0
	}
	if boot, err := ps.bootID(); err != nil || boot != k.BootID || f.slots[name] != k.Slot {
		return false
	}
	info, err := ps.inspect(k.PID)
	return err == nil && f.isVMM(name, k, info) == nil
}

// destroySpared is Destroy for a sandbox that was spared. What fails can be
// called again.
func (f *Firecracker) destroySpared(id string) error {
	f.mu.Lock()
	vms, ok := maps.Clone(f.spared[id]), f.spared[id] != nil
	f.mu.Unlock()
	if !ok {
		return ErrNotFound
	}
	for name, left := range vms {
		if err := removeJail(left); err != nil {
			return fmt.Errorf("runtime/firecracker: sandbox %s of a previous node: %w", id, err)
		}
		f.mu.Lock()
		delete(f.slots, name)
		delete(f.spared[id], name)
		f.mu.Unlock()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.spared, id)
	return nil
}

// Release implements Keeper.
func (f *Firecracker) Release(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if in := f.insts[id]; in != nil {
		in.api.close()
	}
	delete(f.insts, id)
	delete(f.slots, id)
	f.names.Delete(id)
}

// holdLeftovers is sweep for a node that may adopt what the one before left:
// the jails of the current Firecracker stay, with their slots, until Adopt
// or SweepLeftovers. A jail's root is its VMM's, which can't give it away.
func (f *Firecracker) holdLeftovers(proc string) error {
	names, err := leftovers(f.DataDir)
	if err != nil {
		return err
	}
	exec := filepath.Base(f.Binary)
	var sweep []string
	for _, name := range names {
		dir := filepath.Join(f.DataDir, name)
		jails, err := filepath.Glob(filepath.Join(dir, "*", "root"))
		if err != nil {
			return err
		}
		if name != exec || len(jails) == 0 {
			sweep = append(sweep, name)
			continue
		}
		for _, jail := range jails {
			id := filepath.Base(filepath.Dir(jail))
			left := leftover{cgroup: filepath.Join(f.cgroupRoot(), name, id), dir: filepath.Dir(jail)}
			st, err := os.Lstat(jail)
			slot := -1
			if sys, ok := st.Sys().(*syscall.Stat_t); err == nil && ok && st.IsDir() {
				slot = int(sys.Uid) - f.JailerUID
			}
			if !f.holdSlot(id, slot, left) {
				if err := f.sweepLater(func() error {
					if err := removeJail(left); err != nil {
						return fmt.Errorf("runtime/firecracker: sandbox %s of a previous node: %w", id, err)
					}
					return nil
				}); err != nil {
					return err
				}
			}
		}
	}
	return f.sweepLater(func() error { return f.sweepNames(proc, sweep) })
}

// sweepLater does it, or leaves it to Own while the process before this one
// still has the sandboxes.
func (f *Firecracker) sweepLater(do func() error) error {
	if f.waits {
		f.later = append(f.later, do)
		return nil
	}
	return do()
}

// holdSlot reserves id and its slot for a leftover; false when either is
// taken or not one.
func (f *Firecracker) holdSlot(id string, slot int, left leftover) bool {
	if checkID(id) != nil || slot < 0 || slot >= 1<<20 {
		return false
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.slots[id]; ok {
		return false
	}
	for _, n := range f.slots {
		if n == slot {
			return false
		}
	}
	if f.slots == nil {
		f.slots = map[string]int{}
	}
	if f.leftovers == nil {
		f.leftovers = map[string]leftover{}
	}
	f.slots[id], f.leftovers[id] = slot, left
	return true
}

// SweepLeftovers implements Keeper.
func (f *Firecracker) SweepLeftovers() error {
	f.mu.Lock()
	left := f.leftovers
	f.leftovers = nil
	f.mu.Unlock()
	var errs []error
	for id, l := range left {
		if err := removeJail(l); err != nil {
			errs = append(errs, fmt.Errorf("runtime/firecracker: sandbox %s of a previous node: %w", id, err))
			continue
		}
		f.mu.Lock()
		delete(f.slots, id)
		f.mu.Unlock()
	}
	return errors.Join(errs...)
}

// removeJail kills a jailed VMM and deletes its files.
func removeJail(l leftover) error {
	if err := removeCgroup(l.cgroup); err != nil {
		return err
	}
	return os.RemoveAll(l.dir)
}

var _ Keeper = (*Firecracker)(nil)
