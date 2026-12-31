package runtime

import (
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	goruntime "runtime"
	"strings"
)

// A snapshot only runs where the CPU has every feature that its guest found at
// boot. Without a CPU template that is the same CPU model (see cpuTemplate), so
// two machines of a provider with different steppings can't pass a sandbox to
// each other. Options.PortableCPU has the guest see a common set of features
// instead, on models that Firecracker has no static template for: a custom CPU
// template, PUT /cpu-config before the VM starts.
//
// It is only used when asked for. It takes features away from the guests (AVX-512
// and AMX), and it changes the name that snapshots are bound to: those from
// before need the node without it.
//
// The templates in cpu_templates are:
//
//   - SPR_TO_T2_*, GNR_TO_T2_*: Firecracker's own (tests/data/custom_cpu_templates,
//     v1.19.0, unchanged). There is one for host kernels with AMX (5.17) and one
//     for older ones: KVM refuses a leaf that it does not know. Firecracker tests
//     them on Sapphire and Granite Rapids; Emerald Rapids has the cores of
//     Sapphire Rapids and gets its template.
//   - AMD_TO_ZEN3: made here. Every feature that a guest does not have on Zen 3
//     (Milan), by the CPU fingerprints that Firecracker publishes, is taken away,
//     and the guest reads the signature of Milan, so that its kernel picks the
//     mitigations of Zen 3. A template only ever clears bits: it claims no
//     mitigation that the host doesn't have.
//
// There is none for ARM: the guest reads the model of the core itself
// (MIDR_EL1), picks its errata workarounds by it at boot, and KVM before Linux
// 6.15 can't show another. A snapshot stays on the same core there.

//go:embed cpu_templates/*.json
var cpuTemplates embed.FS

// cpuProfile is a custom CPU template, and the name snapshots are bound to.
type cpuProfile struct {
	name   string
	config json.RawMessage
}

// hostCPUProfile picks the profile for this machine, nil when there is none.
func hostCPUProfile() *cpuProfile {
	info, _ := os.ReadFile("/proc/cpuinfo")
	kernel, _ := os.ReadFile("/proc/sys/kernel/osrelease")
	return loadCPUProfile(cpuProfileName(goruntime.GOARCH, string(info), string(kernel)))
}

// cpuProfileName is the profile for a machine, "" when there is none for its
// CPU or Firecracker has a static template for it.
func cpuProfileName(goarch, cpuinfo, kernel string) string {
	template, host := cpuTemplate(goarch, cpuinfo)
	if goarch != "amd64" || template != "" {
		return ""
	}
	id := strings.Split(strings.TrimPrefix(host, goarch+"-"), "-")
	if len(id) != 4 {
		return ""
	}
	intel := func(name string) string {
		var major, minor int
		if n, _ := fmt.Sscanf(kernel, "%d.%d", &major, &minor); n != 2 {
			return ""
		}
		if major < 5 || major == 5 && minor < 17 {
			return name + "_5.10"
		}
		return name + "_6.1"
	}
	switch strings.Join(id[:3], "-") { // without the stepping
	case "GenuineIntel-6-143", // Sapphire Rapids
		"GenuineIntel-6-207": // Emerald Rapids
		return intel("SPR_TO_T2")
	case "GenuineIntel-6-173": // Granite Rapids
		return intel("GNR_TO_T2")
	case "AuthenticAMD-25-17", // Zen 4: Genoa
		"AuthenticAMD-25-160", // Bergamo, Siena
		"AuthenticAMD-26-2",   // Zen 5: Turin
		"AuthenticAMD-26-17":  // Turin Dense
		return "AMD_TO_ZEN3"
	}
	return ""
}

func loadCPUProfile(name string) *cpuProfile {
	if name == "" {
		return nil
	}
	b, err := cpuTemplates.ReadFile("cpu_templates/" + name + ".json")
	if err != nil {
		return nil
	}
	return &cpuProfile{name: name, config: b}
}

// cpuProfile is the profile that VMs start with, nil for none.
func (f *Firecracker) cpuProfile() *cpuProfile {
	if f.CPUTemplate != "" || f.noProfile.Load() {
		return nil
	}
	return f.PortableCPU
}

// errCPUProfile is a VM that did not start because Firecracker or KVM doesn't
// take the profile.
var errCPUProfile = errors.New("runtime/firecracker: the portable CPU profile was refused")

// profileRefused says whether err, of the call to path, is about the profile.
// Firecracker reads it when it gets it, and has KVM check it when the VM starts.
func profileRefused(path string, err error) bool {
	var refused *fcAPIError
	if !errors.As(err, &refused) {
		return false
	}
	return path == "/cpu-config" || path == "/actions" && strings.Contains(refused.msg, "Template changes a")
}

// dropProfile has VMs start without the profile from now on. The snapshots of
// this node are then bound to its CPU model, as without --portable-cpu.
func (f *Firecracker) dropProfile(err error) {
	if !f.noProfile.Swap(true) {
		slog.Warn("--portable-cpu does nothing on this machine: snapshots stay on the same CPU model", "cpu", f.HostCPU, "err", err)
	}
}
