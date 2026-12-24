package runtime

import (
	"fmt"
	"os"
	goruntime "runtime"
	"strings"
)

// hostCPUTemplate picks the Firecracker CPU template for this machine and the
// name snapshots are bound to. Firecracker refuses to start a VM with a static
// template on a CPU model the template was not made for, so there is one only
// where Firecracker supports it. Without a template the guest sees the host
// CPU as it is, and a snapshot only runs safely on the same CPU model: the
// name is then the model itself.
func hostCPUTemplate() (template, name string) {
	info, _ := os.ReadFile("/proc/cpuinfo")
	return cpuTemplate(goruntime.GOARCH, string(info))
}

func cpuTemplate(goarch, cpuinfo string) (template, name string) {
	// The first processor's block describes the machine.
	fields := map[string]string{}
	for line := range strings.Lines(cpuinfo) {
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			if len(fields) > 0 {
				break
			}
			continue
		}
		fields[strings.TrimSpace(k)] = strings.TrimSpace(v)
	}
	get := func(k string) string {
		if v := fields[k]; v != "" {
			return v
		}
		return "unknown"
	}
	if goarch == "arm64" {
		return "", fmt.Sprintf("arm64-%s-%s-%s-%s", get("CPU implementer"), get("CPU part"), get("CPU variant"), get("CPU revision"))
	}
	model := fmt.Sprintf("%s-%s-%s-%s", get("vendor_id"), get("cpu family"), get("model"), get("stepping"))
	switch model {
	case "GenuineIntel-6-85-4", // Skylake
		"GenuineIntel-6-85-7",  // Cascade Lake
		"GenuineIntel-6-106-6": // Ice Lake
		return "T2", "T2"
	case "AuthenticAMD-25-1-1": // Milan
		return "T2A", "T2A"
	}
	return "", goarch + "-" + model
}
