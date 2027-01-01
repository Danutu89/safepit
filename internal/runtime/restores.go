package runtime

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"sync"
)

// How many snapshots a node loads at once.
//
// Where the host is a VM itself (nested KVM), loads that run together have
// stalled the hypervisor below it: a guest that starts on memory nobody filled
// takes a fault for every page, and each goes through both hypervisors. So
// there, and where the node can't tell, one snapshot loads at a time. What is
// not a load or such a guest does not wait in that queue: see loadSnapshot.

// bareMetalRestores load at once on a machine that is not a VM: half as many as it
// has CPUs, as each keeps about one busy for the node and one for its VMM.
func bareMetalRestores(cpus int) int { return min(16, max(4, cpus/2)) }

// restoreGate holds the two queues of a restore. The zero value lets one load
// and one fill through.
type restoreGate struct {
	once         sync.Once
	loads, fills chan struct{}
}

// open sets the sizes; only the first call, or the first use, does.
func (g *restoreGate) open(loads, fills int) {
	g.once.Do(func() {
		g.loads, g.fills = make(chan struct{}, max(1, loads)), make(chan struct{}, max(1, fills))
	})
}

// load waits for a turn to load a snapshot, fill for one to fill the memory of
// a VM. Whoever needs both takes fill first. leave may be called again.
func (g *restoreGate) load(ctx context.Context) (leave func(), err error) {
	g.open(1, 1)
	return enter(ctx, g.loads)
}

func (g *restoreGate) fill(ctx context.Context) (leave func(), err error) {
	g.open(1, 1)
	return enter(ctx, g.fills)
}

func enter(ctx context.Context, queue chan struct{}) (leave func(), err error) {
	if err := ctx.Err(); err != nil {
		return func() {}, err
	}
	select {
	case queue <- struct{}{}:
		return sync.OnceFunc(func() { <-queue }), nil
	case <-ctx.Done():
		return func() {}, ctx.Err()
	}
}

// memoryFills is how many VMs have their memory filled at once. Each fill has
// up to four threads that copy, so more of them than this only wait for a CPU,
// with a buffer each.
func memoryFills(cpus int) int { return min(8, max(2, cpus/4)) }

// openRestores sizes the gate: asked loads at once, or for 0 what is safe on
// this machine.
func (f *Firecracker) openRestores(asked int) {
	loads, why := asked, "asked for"
	if asked == 0 {
		loads, why = safeRestores(goruntime.GOARCH, "/", goruntime.NumCPU())
	}
	f.restores.open(loads, memoryFills(goruntime.NumCPU()))
	slog.Info("snapshot loads at once", "loads", loads, "why", why)
}

// virtualMachines are what the firmware of a VM calls its maker or its model,
// in lower case.
var virtualMachines = []string{
	"qemu", "kvm", "bochs", "seabios", "proxmox", "vmware", "virtualbox", "innotek", "xen", "virtual machine", "hyper-v",
	"google compute engine", "openstack", "parallels", "bhyve", "digitalocean", "vserver", "droplet", "alibaba cloud ecs",
	"nutanix", "ovirt", "rhev", "cloud hypervisor", "firecracker", "apple virtualization",
}

// safeRestores is more than one load only on a machine that shows in every way
// known here that it is not a VM: an x86 CPU without the flag that hypervisors
// set, and firmware that names a maker and a model, neither of a VM. A
// hypervisor can hide the flag, so the flag alone proves nothing. On arm64 nothing
// tells, and the operator has to (--restore-concurrency). root is "/", except in tests.
func safeRestores(goarch, root string, cpus int) (loads int, why string) {
	read := func(name string) string {
		b, _ := os.ReadFile(filepath.Join(root, name))
		return strings.TrimSpace(string(b))
	}
	if goarch != "amd64" {
		return 1, "this CPU does not tell whether the machine is a VM"
	}
	flags := cpuFlags(root)
	switch {
	case flags == "":
		return 1, "unknown whether the machine is a VM"
	case strings.Contains(flags, " hypervisor "), read("sys/hypervisor/type") != "":
		return 1, "the machine is a VM"
	}
	vendor, product := read("sys/class/dmi/id/sys_vendor"), read("sys/class/dmi/id/product_name")
	if vendor == "" || product == "" {
		return 1, "unknown whether the machine is a VM"
	}
	firmware := strings.ToLower(strings.Join([]string{vendor, product, read("sys/class/dmi/id/bios_vendor"), read("sys/class/dmi/id/board_vendor"), read("sys/class/dmi/id/chassis_vendor")}, "\n"))
	for _, vm := range virtualMachines {
		if strings.Contains(firmware, vm) {
			return 1, "the machine is a VM"
		}
	}
	return bareMetalRestores(cpus), "the machine is not a VM"
}

// cpuFlags are the flags of an x86 CPU, with a space around each, or "".
func cpuFlags(root string) string {
	b, _ := os.ReadFile(filepath.Join(root, "proc/cpuinfo"))
	for line := range strings.Lines(string(b)) {
		if k, v, ok := strings.Cut(line, ":"); ok && strings.TrimSpace(k) == "flags" {
			return " " + strings.TrimSpace(v) + " "
		}
	}
	return ""
}
