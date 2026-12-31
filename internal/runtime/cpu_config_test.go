package runtime

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/Danutu89/safepit/internal/snapshot"
)

func TestCPUProfileName(t *testing.T) {
	x86 := func(vendor string, family, model, stepping int) string {
		return fmt.Sprintf("vendor_id\t: %s\ncpu family\t: %d\nmodel\t\t: %d\nstepping\t: %d\n", vendor, family, model, stepping)
	}
	const intel, amd = "GenuineIntel", "AuthenticAMD"
	for _, tc := range []struct{ name, arch, info, kernel, want string }{
		{"sapphire rapids", "amd64", x86(intel, 6, 143, 8), "6.8.0-60-generic\n", "SPR_TO_T2_6.1"},
		{"another stepping", "amd64", x86(intel, 6, 143, 6), "6.1.0-37-amd64\n", "SPR_TO_T2_6.1"},
		{"emerald rapids", "amd64", x86(intel, 6, 207, 2), "5.17.0", "SPR_TO_T2_6.1"},
		{"before amx in kvm", "amd64", x86(intel, 6, 143, 8), "5.16.9", "SPR_TO_T2_5.10"},
		{"granite rapids", "amd64", x86(intel, 6, 173, 1), "6.12.1", "GNR_TO_T2_6.1"},
		{"granite rapids, old kernel", "amd64", x86(intel, 6, 173, 1), "5.10.230", "GNR_TO_T2_5.10"},
		{"unknown kernel", "amd64", x86(intel, 6, 143, 8), "", ""},
		{"genoa", "amd64", x86(amd, 25, 17, 1), "6.1.0", "AMD_TO_ZEN3"},
		{"bergamo", "amd64", x86(amd, 25, 160, 2), "", "AMD_TO_ZEN3"},
		{"turin", "amd64", x86(amd, 26, 2, 1), "6.1.0", "AMD_TO_ZEN3"},
		{"turin dense", "amd64", x86(amd, 26, 17, 0), "6.1.0", "AMD_TO_ZEN3"},
		// Firecracker has templates for these, which stay.
		{"ice lake", "amd64", x86(intel, 6, 106, 6), "6.1.0", ""},
		{"milan", "amd64", x86(amd, 25, 1, 1), "6.1.0", ""},
		{"rome", "amd64", x86(amd, 23, 49, 0), "6.1.0", ""},
		{"another vendor", "amd64", x86(amd, 6, 143, 8), "6.1.0", ""},
		{"neoverse v1", "arm64", "CPU implementer\t: 0x41\nCPU variant\t: 0x1\nCPU part\t: 0xd40\nCPU revision\t: 1\n", "6.1.0", ""},
		{"unreadable", "amd64", "", "6.1.0", ""},
	} {
		got := cpuProfileName(tc.arch, tc.info, tc.kernel)
		if got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
		if got != "" && loadCPUProfile(got) == nil {
			t.Errorf("%s: there is no template %s", tc.name, got)
		}
	}
}

// What Firecracker would refuse, or worse, take in another sense.
func TestCPUTemplateFiles(t *testing.T) {
	files, err := cpuTemplates.ReadDir("cpu_templates")
	if err != nil || len(files) != 5 {
		t.Fatalf("%d templates, %v", len(files), err)
	}
	bits := regexp.MustCompile(`^0b[01x]{32}$`)
	for _, file := range files {
		var c struct {
			Capabilities []string `json:"kvm_capabilities"`
			CPUID        []struct {
				Leaf, Subleaf string
				Flags         int
				Modifiers     []struct{ Register, Bitmap string }
			} `json:"cpuid_modifiers"`
			MSRs []json.RawMessage `json:"msr_modifiers"`
		}
		b, _ := cpuTemplates.ReadFile("cpu_templates/" + file.Name())
		if err := json.Unmarshal(b, &c); err != nil {
			t.Fatalf("%s: %v", file.Name(), err)
		}
		if len(c.CPUID) == 0 || len(c.MSRs) != 0 || len(c.Capabilities) != 0 {
			t.Errorf("%s: %+v", file.Name(), c)
		}
		seen := map[string]bool{}
		for _, l := range c.CPUID {
			for _, m := range l.Modifiers {
				at := l.Leaf + "." + l.Subleaf + "." + m.Register
				if !slices.Contains([]string{"eax", "ebx", "ecx", "edx"}, m.Register) || !bits.MatchString(m.Bitmap) || seen[at] {
					t.Errorf("%s: %s: %q", file.Name(), at, m.Bitmap)
				}
				seen[at] = true
				// Ours takes features away and claims none.
				signature := at == "0x1.0x0.eax" || at == "0x80000001.0x0.eax"
				if file.Name() == "AMD_TO_ZEN3.json" && strings.Contains(m.Bitmap[2:], "1") != signature {
					t.Errorf("%s sets bits of %s: %s", file.Name(), at, m.Bitmap)
				}
			}
		}
	}
}

func portableFake(t *testing.T) (*Firecracker, *fakeVMMCtl) {
	f, ctl := fakeFirecracker(t)
	f.HostCPU, f.PortableCPU = "amd64-AuthenticAMD-25-17-1", loadCPUProfile("AMD_TO_ZEN3")
	return f, ctl
}

func paths(calls []apiCall) (out []string) {
	for _, c := range calls {
		out = append(out, c.Path)
	}
	return out
}

// The profile goes to the VMM before the VM starts and names its snapshots.
func TestFirecrackerPortableCPU(t *testing.T) {
	f, ctl := portableFake(t)
	f.Binary = f.KernelPath // the key looks at the file
	key, err := f.warmKey(Spec{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Create(t.Context(), Spec{ID: "a", DiskMiB: 1}); err != nil {
		t.Fatal(err)
	}
	calls := ctl.takeCalls()
	if got, want := paths(calls), []string{"/machine-config", "/cpu-config", "/boot-source", "/drives/rootfs", "/vsock", "/actions"}; !slices.Equal(got, want) {
		t.Fatalf("calls %q, want %q", got, want)
	}
	assertJSON(t, calls[1].Body, string(f.PortableCPU.config))
	if strings.Contains(calls[0].Body, "cpu_template") {
		t.Errorf("both kinds of template: %s", calls[0].Body)
	}
	store, err := snapshot.NewDisk(filepath.Join(t.TempDir(), "store"))
	if err != nil {
		t.Fatal(err)
	}
	m, err := f.Snapshot(t.Context(), "a", store, "x/")
	if err != nil {
		t.Fatal(err)
	}
	if m.CPUTemplate != "AMD_TO_ZEN3" || f.CPUTemplateName() != "AMD_TO_ZEN3" {
		t.Errorf("the snapshot is bound to %q and the node says %q", m.CPUTemplate, f.CPUTemplateName())
	}
	ctl.takeCalls()
	// Another model with the same profile runs it; the same one without it doesn't.
	f.HostCPU = "amd64-AuthenticAMD-26-2-1"
	if _, err := f.Restore(t.Context(), Spec{ID: "b", DiskMiB: 1}, store, m); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(paths(ctl.takeCalls()), "/cpu-config") {
		t.Error("a restore set the CPU, which is in the snapshot")
	}
	f.PortableCPU = nil
	if _, err := f.Restore(t.Context(), Spec{ID: "c", DiskMiB: 1}, store, m); err == nil || !strings.Contains(err.Error(), "cpu_template") {
		t.Errorf("restore without the profile: %v", err)
	}
	// What runs keeps the name of the CPU that it found.
	if m, err = f.Snapshot(t.Context(), "b", store, "y/"); err != nil || m.CPUTemplate != "AMD_TO_ZEN3" {
		t.Errorf("snapshot of a guest that has the profile: %v, %v", m, err)
	}
	f.HostCPU = "amd64-AuthenticAMD-25-17-1"
	if without, err := f.warmKey(Spec{}); err != nil || without == key {
		t.Errorf("the template snapshot has the same key with and without the profile: %v", err)
	}
}

// A profile that this machine doesn't take costs one VMM, once: the sandbox
// starts, and the node says which CPU its snapshots really need.
func TestFirecrackerRefusedCPUProfile(t *testing.T) {
	for path, answer := range map[string]string{
		"/cpu-config": `{"fault_message":"Invalid request method and/or path"}`,
		"/actions":    `{"fault_message":"Start microvm error: Template changes a CPUID entry not supported by KVM: Leaf: 1e, Subleaf: 0"}`,
	} {
		t.Run(path[1:], func(t *testing.T) {
			f, ctl := portableFake(t)
			ctl.refusal = answer
			first := true
			ctl.refuse = func(p string) bool {
				no := first && p == path
				first = first && !no
				return no
			}
			for _, id := range []string{"a", "b"} {
				if _, err := f.Create(t.Context(), Spec{ID: id, DiskMiB: 1}); err != nil {
					t.Fatal(err)
				}
			}
			vmms := ctl.vmmsCopy()
			if len(vmms) != 3 || !vmms[0].isDead() || vmms[1].isDead() || vmms[2].isDead() {
				t.Errorf("%d VMMs", len(vmms))
			}
			if n := strings.Count(strings.Join(paths(ctl.takeCalls()), " "), "/cpu-config"); n != 1 {
				t.Errorf("the profile was sent %d times", n)
			}
			in, err := f.get("a")
			if err != nil {
				t.Fatal(err)
			}
			if f.CPUTemplateName() != f.HostCPU || f.manifest(in, "x/").CPUTemplate != f.HostCPU {
				t.Errorf("the node says %q and the snapshot %q, want %q", f.CPUTemplateName(), f.manifest(in, "x/").CPUTemplate, f.HostCPU)
			}
		})
	}
}

// Another reason to refuse a start is no reason to change the CPU of a node.
func TestFirecrackerStartFailsWithCPUProfile(t *testing.T) {
	f, ctl := portableFake(t)
	ctl.refuse = func(p string) bool { return p == "/actions" }
	if _, err := f.Create(t.Context(), Spec{ID: "a", DiskMiB: 1}); err == nil {
		t.Fatal("it started")
	}
	if n := len(ctl.vmmsCopy()); n != 1 || f.CPUTemplateName() != "AMD_TO_ZEN3" {
		t.Errorf("%d VMMs, and the node is now %q", n, f.CPUTemplateName())
	}
	wantNoEntries(t, f.DataDir)
}

// The guest of an adopted VM keeps the CPU it found, whatever the node has now.
func TestFirecrackerAdoptKeepsTheCPUOfAGuest(t *testing.T) {
	const host = "amd64-AuthenticAMD-25-17-1"
	profile := loadCPUProfile("AMD_TO_ZEN3")
	for _, tc := range []struct {
		name          string
		before, after *cpuProfile
		want          string
	}{
		{"turned on", nil, profile, host},
		{"turned off", profile, nil, profile.name},
		{"stays on", profile, profile, profile.name},
		{"never", nil, nil, host},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, ctl, procs := jailedFake(t)
			f.HostCPU, f.PortableCPU = host, tc.before
			k := startKept(t, f, ctl)
			if (k.CPU != "") != (tc.before != nil) {
				t.Errorf("the record has the CPU %q", k.CPU)
			}
			g := nextLife(t, f, procs)
			g.HostCPU, g.PortableCPU = host, tc.after
			if _, err := g.Adopt(t.Context(), Spec{ID: "sb1", DiskMiB: 1, MemoryMiB: 256}, k); err != nil {
				t.Fatal(err)
			}
			in, err := g.get("sb1")
			if err != nil {
				t.Fatal(err)
			}
			if got := g.manifest(in, "x/").CPUTemplate; got != tc.want {
				t.Errorf("its snapshot would be bound to %q, want %q", got, tc.want)
			}
		})
	}
}

// A template snapshot is kept under the CPU that its guest found. One made while
// the profile turns out not to work is not kept: a later start of the node may
// take its key for that of a guest with the profile.
func TestFirecrackerRefusedCPUProfileKeepsNoTemplate(t *testing.T) {
	f, ctl := portableFake(t)
	f.Binary = f.KernelPath // the key looks at the file
	with, err := f.warmKey(Spec{})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(f.warmDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	sealed := 0
	seal := func(tmp, dir string) error { sealed++; return nil }
	f.warm.maxMemory = 1 << 30
	f.warm.room = func() (Room, error) { return Room{MemoryBytes: -1, DiskBytes: 1 << 50}, nil }
	if err := f.makeWarm(t.Context(), filepath.Join(f.warmDir(), with), Spec{}, seal); err != nil || sealed != 1 {
		t.Fatalf("a template with the profile: %v, %d kept", err, sealed)
	}
	ctl.refuse = func(p string) bool { return p == "/cpu-config" }
	for range 2 { // while it is refused, and after
		if err := f.makeWarm(t.Context(), filepath.Join(f.warmDir(), with), Spec{}, seal); !errors.Is(err, errCPUProfile) {
			t.Errorf("a template under the key of the profile: %v", err)
		}
	}
	if sealed != 1 {
		t.Errorf("%d templates were kept", sealed-1)
	}
	if now, err := f.warmKey(Spec{}); err != nil || now == with {
		t.Errorf("the key is still that of the profile: %v", err)
	}
}
