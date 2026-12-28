package runtime

import (
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
)

// VMs that stay on one CPU.
//
// On an EC2 instance with nested virtualization, a vCPU that moves to another CPU
// can make that CPU refuse to enter any VM, for milliseconds up to a second.
// KVM_RUN then ends with KVM_EXIT_FAIL_ENTRY, reason 7 (VM entry with invalid
// control fields), Firecracker exits, and the sandbox is lost, as are others that
// run there. It is the hypervisor below the instance that enters the VM, so no
// configuration of the guest or of Firecracker avoids it
// (https://github.com/actions/runner-images/issues/15441).
//
// To keep each vCPU on a CPU of its own is not enough: the thread that starts a VM
// creates all of its vCPUs, and each then moves once, to its own thread. So the
// whole VMM gets one CPU, before it has vCPUs. The price is that a sandbox with
// several vCPUs has no more than one CPU to run them on, so this is done only on
// these machines.

type vmmPins struct {
	on   bool
	next atomic.Uint32 // the CPUs are handed out in turn
	// pin keeps all threads of a VMM on one CPU. Replaced in tests.
	pin func(pid int, turn func() uint32) error
}

// movedVCPUsDie reports whether this machine is an EC2 instance that runs on a
// hypervisor, and not on the bare metal. root is "/", except in tests.
func movedVCPUsDie(root string) bool {
	vendor, _ := os.ReadFile(filepath.Join(root, "sys/class/dmi/id/sys_vendor"))
	return strings.TrimSpace(string(vendor)) == "Amazon EC2" && strings.Contains(cpuFlags(root), " hypervisor ")
}

func (f *Firecracker) openPins() {
	f.pins.pin = pinProcess
	if f.pins.on = movedVCPUsDie("/"); f.pins.on {
		slog.Warn("each sandbox runs on one CPU, however many vCPUs it has: EC2 with nested virtualization can end a VM that moves to another; its bare metal instances do not")
	}
}

// pinVMM keeps a VMM, and so its vCPUs, on one CPU, where VMs that move die.
func (f *Firecracker) pinVMM(id string, proc Process) {
	p, ok := proc.(interface{ pid() int })
	if !ok || !f.pins.on {
		return
	}
	if err := f.pins.pin(p.pid(), func() uint32 { return f.pins.next.Add(1) - 1 }); err != nil {
		slog.Warn("a sandbox can move to another CPU: EC2 may end it", "sandbox", id, "err", err)
	}
}
