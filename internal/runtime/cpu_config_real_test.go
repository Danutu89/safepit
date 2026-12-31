//go:build linux

package runtime

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/snapshot"
)

// TestRealFirecrackerPortableCPU starts a guest with --portable-cpu on the CPU
// that this machine happens to have. With a profile for it the guest finds the
// older CPU, also after a restore; without one, or when KVM here doesn't take it
// (a cloud that hides leaves from its VMs), sandboxes start all the same. The log
// says which of these it was.
func TestRealFirecrackerPortableCPU(t *testing.T) {
	f := realFirecracker(t, Options{PortableCPU: true, NoTemplateSnapshots: true})
	spec := Spec{ID: "cpu", MemoryMiB: 128, DiskMiB: 100}
	if _, err := f.Create(t.Context(), spec); err != nil {
		t.Fatal(err)
	}
	cpu := func(id string) map[string]string {
		t.Helper()
		res, err := realFCGuest(t, f, id).Exec(t.Context(), proto.ExecRequest{Cmd: []string{"cat", "/proc/cpuinfo"}})
		if err != nil || res.ExitCode != 0 {
			t.Fatalf("%+v, %v", res, err)
		}
		out := map[string]string{}
		for line := range strings.Lines(res.Stdout) {
			k, v, _ := strings.Cut(line, ":")
			out[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
		return out
	}
	check := func(id string) {
		t.Helper()
		got := cpu(id)
		for _, flag := range strings.Fields(got["flags"]) {
			if strings.HasPrefix(flag, "avx512") || strings.HasPrefix(flag, "amx") {
				t.Errorf("the guest %s finds %s", id, flag)
			}
		}
		if f.CPUTemplateName() == "AMD_TO_ZEN3" && (got["cpu family"] != "25" || got["model"] != "1") {
			t.Errorf("the guest %s finds family %s, model %s", id, got["cpu family"], got["model"])
		}
	}
	name := f.CPUTemplateName()
	switch p := f.cpuProfile(); {
	case p != nil:
		t.Logf("%s: guests have the profile %s", f.HostCPU, name)
		check(spec.ID)
	case f.PortableCPU != nil:
		t.Logf("%s: KVM here refused the profile %s", f.HostCPU, f.PortableCPU.name)
	default:
		t.Logf("%s: there is no profile, or Firecracker has a template", f.HostCPU)
	}
	store, err := snapshot.NewDisk(filepath.Join(t.TempDir(), "store"))
	if err != nil {
		t.Fatal(err)
	}
	m, err := f.Snapshot(t.Context(), spec.ID, store, "x/")
	if err != nil || m.CPUTemplate != name {
		t.Fatalf("the snapshot is bound to %+v, want %q: %v", m, name, err)
	}
	copied := Spec{ID: "copy", MemoryMiB: 128, DiskMiB: 100}
	if _, err := f.Restore(t.Context(), copied, store, m); err != nil {
		t.Fatal(err)
	}
	if f.cpuProfile() != nil {
		check(copied.ID)
	}
}
