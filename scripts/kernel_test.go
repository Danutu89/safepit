package scripts

import (
	"bufio"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// kernelFragment is templates/base/kernel.config by option: "y", or "n" for one
// that "is not set".
func kernelFragment(t *testing.T) map[string]string {
	t.Helper()
	f, err := os.Open("../templates/base/kernel.config")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	on, off := regexp.MustCompile(`^CONFIG_([A-Z0-9_]+)=y$`), regexp.MustCompile(`^# CONFIG_([A-Z0-9_]+) is not set$`)
	has := map[string]string{}
	lines := bufio.NewScanner(f)
	for n := 1; lines.Scan(); n++ {
		line := lines.Text()
		name, value := "", "y"
		if m := on.FindStringSubmatch(line); m != nil {
			name = m[1]
		} else if m := off.FindStringSubmatch(line); m != nil {
			name, value = m[1], "n"
		} else if line == "" || strings.HasPrefix(line, "#") && !strings.HasPrefix(line, "# CONFIG_") {
			continue
		} else {
			// No modules: the image has none. And scripts/build-kernel.sh only checks these two.
			t.Errorf("line %d is neither an option that is on, nor one that is not set, nor a comment: %q", n, line)
			continue
		}
		if _, twice := has[name]; twice {
			t.Errorf("line %d: %s is there twice", n, name)
		}
		has[name] = value
	}
	if err := lines.Err(); err != nil {
		t.Fatal(err)
	}
	return has
}

func TestKernelFragment(t *testing.T) {
	has := kernelFragment(t)
	for want, names := range map[string]string{
		"y": `LRU_GEN LRU_GEN_ENABLED PSI
			HOTPLUG_CPU SMP VIRTIO_MEM MEMORY_HOTPLUG MEMORY_HOTREMOVE COMPACTION
			VIRTIO_PMEM BLK_DEV_PMEM LIBNVDIMM ZONE_DEVICE SPARSEMEM_VMEMMAP DAX FS_DAX ARM64_PMEM
			VIRTIO_MMIO VIRTIO_BLK VIRTIO_VSOCKETS VIRTIO_BALLOON PAGE_REPORTING EXT4_FS ACPI PCI
			BPF_SYSCALL CGROUP_BPF OVERLAY_FS NF_TABLES NFT_COMPAT IP_NF_IPTABLES MEMCG SECCOMP_FILTER`,
		// A sandbox has no network card, whatever its guest does.
		"n": "VIRTIO_NET PSI_DEFAULT_DISABLED",
	} {
		for _, name := range strings.Fields(names) {
			if has[name] != want {
				t.Errorf("%s is %q, want %q", name, has[name], want)
			}
		}
	}
	if len(has) > 250 {
		t.Errorf("%d options: this is a fragment, and the rest is for the defaults of the kernel", len(has))
	}
}

// buildKernel runs the script with a docker that keeps what it is given in dir and
// answers with a tar of the files kernel and config.
func buildKernel(t *testing.T, dir string, env []string, args ...string) (string, error) {
	t.Helper()
	bin := t.TempDir()
	docker := `#!/bin/sh
printf '%s\n' "$*" > "$KEEP/args"
cat > "$KEEP/script"
[ -z "${FAIL:-}" ] || exit 1
cd "$KEEP" && printf KERNEL > kernel && printf CONFIG > config && tar -cf - kernel config
`
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(docker), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", append([]string{"build-kernel.sh"}, args...)...)
	cmd.Env = append(append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "KEEP="+dir,
		"KERNEL_VERSION=", "KERNEL_SHA256=", "CPUS="), env...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func TestBuildKernel(t *testing.T) {
	sum := strings.Repeat("0123456789abcdef", 4)
	fragment, err := os.ReadFile("../templates/base/kernel.config")
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		arch, args string
		env        []string
		want       []string // in what runs in the container
	}{
		"amd64": {"amd64", "run --rm -i debian:bookworm-slim sh", nil,
			[]string{"karch=x86_64 cross=x86_64-linux-gnu- ", "image=vmlinux", "version=6.12.", "jobs=$(nproc)"}},
		"arm64": {"arm64", "run --rm -i --cpus 2 debian:bookworm-slim sh", []string{"CPUS=2"},
			[]string{"karch=arm64 cross=aarch64-linux-gnu- ", "image=arch/arm64/boot/Image", "jobs=2\n"}},
		"another version": {"arm64", "run --rm -i debian:bookworm-slim sh", []string{"KERNEL_VERSION=6.12.7", "KERNEL_SHA256=" + sum},
			[]string{"version=6.12.7 sha256=" + sum}},
	} {
		t.Run(name, func(t *testing.T) {
			keep, out := t.TempDir(), filepath.Join(t.TempDir(), "vmlinux")
			if said, err := buildKernel(t, keep, tc.env, tc.arch, out); err != nil {
				t.Fatalf("%v: %s", err, said)
			}
			read := func(p string) string {
				b, err := os.ReadFile(p)
				if err != nil {
					t.Fatal(err)
				}
				return string(b)
			}
			if got := strings.TrimSpace(read(filepath.Join(keep, "args"))); got != tc.args {
				t.Errorf("docker %s, want %s", got, tc.args)
			}
			script := read(filepath.Join(keep, "script"))
			for _, want := range append(tc.want, string(fragment)) {
				if !strings.Contains(script, want) {
					t.Errorf("the container is not told %.60q", want)
				}
			}
			if said, err := exec.Command("sh", "-n", filepath.Join(keep, "script")).CombinedOutput(); err != nil {
				t.Errorf("what runs in the container is no shell script: %s", said)
			}
			if read(out) != "KERNEL" || read(out+".config") != "CONFIG" {
				t.Error("the outputs are not those of the build")
			}
			if left, _ := os.ReadDir(filepath.Dir(out)); len(left) != 2 {
				t.Errorf("left behind: %v", left)
			}
		})
	}
}

func TestBuildKernelRefuses(t *testing.T) {
	sum := strings.Repeat("a", 64)
	for name, tc := range map[string]struct {
		env  []string
		args []string
		want string
	}{
		"nothing":            {nil, nil, "usage:"},
		"no output":          {nil, []string{"amd64"}, "usage:"},
		"an empty output":    {nil, []string{"amd64", ""}, "usage:"},
		"another machine":    {nil, []string{"riscv64", "OUT"}, "unsupported arch"},
		"no checksum":        {[]string{"KERNEL_VERSION=6.12.7"}, []string{"amd64", "OUT"}, "needs its KERNEL_SHA256"},
		"another series":     {[]string{"KERNEL_VERSION=6.18.1", "KERNEL_SHA256=" + sum}, []string{"amd64", "OUT"}, "for Linux 6.12"},
		"code for a version": {[]string{"KERNEL_VERSION=6.12.1;id", "KERNEL_SHA256=" + sum}, []string{"amd64", "OUT"}, "not a version"},
		"a short checksum":   {[]string{"KERNEL_VERSION=6.12.7", "KERNEL_SHA256=abc"}, []string{"amd64", "OUT"}, "not a SHA-256"},
		"no number":          {[]string{"CPUS=two"}, []string{"amd64", "OUT"}, "must be a number"},
		"a failed build":     {[]string{"FAIL=1"}, []string{"amd64", "OUT"}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			keep, dir := t.TempDir(), t.TempDir()
			for i := range tc.args {
				tc.args[i] = strings.Replace(tc.args[i], "OUT", filepath.Join(dir, "vmlinux"), 1)
			}
			said, err := buildKernel(t, keep, tc.env, tc.args...)
			if err == nil || !strings.Contains(said, tc.want) {
				t.Fatalf("%v: %q, want %q", err, said, tc.want)
			}
			if left, _ := os.ReadDir(dir); len(left) != 0 {
				t.Errorf("left behind: %v", left)
			}
			if _, err := os.Stat(filepath.Join(keep, "script")); err == nil && tc.want != "" {
				t.Error("a container was started")
			}
		})
	}
}
