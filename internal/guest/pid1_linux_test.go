package guest

import (
	"bytes"
	"debug/elf"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
)

const pid1Path = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"

// pid1Script starts an init as PID 1 of its own namespaces, on an ext4 that is
// smaller than its disk. As the kernel does, it gives it HOME=/ and TERM=linux. With
// a kernel command line of its own, all is mounted already (see testdata/pid1).
const pid1Script = `set -e
mount --make-rprivate /
mount -t ext4 -o loop "$DISK" "$ROOT"
cd "$ROOT"
if [ -e "$ASSETS/cmdline" ]; then
	mount -t proc proc proc
	mount --bind "$ASSETS/cmdline" proc/cmdline
	mount -t sysfs sysfs sys
	mount -t devtmpfs devtmpfs dev
	set -- "$AGENT" mounted "$CHROOT" "$ROOT" "$@"
else
	set -- "$CHROOT" "$ROOT" "$@"
fi
exec env -i "$FIRST" TERM=linux "$@"`

// TestPID1 runs the init in C (cmd/guest-init) and the one in Go (RunInit), and
// wants the same from both. It needs root, and the first built with make build-guest.
func TestPID1(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}
	program := os.Getenv("SAFEPIT_TEST_INIT")
	if program == "" {
		program = "../../bin/safepit-init-linux-" + runtime.GOARCH
	}
	bin, err := elf.Open(program)
	if errors.Is(err, os.ErrNotExist) {
		t.Skip("no init: make build-guest ARCH=" + runtime.GOARCH)
	}
	if err != nil {
		t.Fatal(err)
	}
	defer bin.Close()
	if slices.ContainsFunc(bin.Progs, func(p *elf.Prog) bool { return p.Type == elf.PT_INTERP || p.Type == elf.PT_DYNAMIC }) {
		t.Error("the init is not static")
	}
	agent := os.Getenv("SAFEPIT_TEST_PID1_AGENT")
	if agent == "" {
		agent = filepath.Join(t.TempDir(), "agent")
		cmd := exec.Command("go", "build", "-buildvcs=false", "-o", agent, "./testdata/pid1")
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}
	const hosts = "127.0.0.1 localhost\n"
	for name, tc := range map[string]struct {
		cmdline string // the machine's if empty, and then the init mounts all
		args    []string
		home    string // HOME=/ if empty
		hosts   string
		tmp     string // a link, and not a directory
		want    map[string]string
		small   bool // the file system keeps its size
	}{
		"a sandbox": {cmdline: "console=ttyS0 quiet init=/sbin/x safepit.hostname=sb1 safepit.resize=1\n", hosts: hosts,
			want: map[string]string{"hostname": "sb1", "/etc/hosts": hosts + "127.0.1.1 sb1\n<nil>", "args": "[guest-agent --init-child]"}},
		"a template": {cmdline: "safepit.hostname=template safepit.resize=1 safepit.template=1", hosts: hosts,
			want: map[string]string{"hostname": "template", "/etc/hosts": hosts + "<nil>"}},
		"no name, no resize": {cmdline: "safepit.hostname= safepit.resize=10 xsafepit.template=1", hosts: "::1 localhost", small: true,
			want: map[string]string{"hostname": "sandbox", "/etc/hosts": "::1 localhost\n127.0.1.1 sandbox\n<nil>"}},
		"its name is there": {cmdline: "safepit.hostname=a safepit.hostname=b", hosts: "x\n \t127.0.1.1 a \r\ny", small: true,
			want: map[string]string{"hostname": "a", "/etc/hosts": "x\n \t127.0.1.1 a \r\ny<nil>"}},
		"another line has its name": {cmdline: "safepit.hostname=a", hosts: "127.0.1.1 ab\n#127.0.1.1 a\n", small: true,
			want: map[string]string{"/etc/hosts": "127.0.1.1 ab\n#127.0.1.1 a\n127.0.1.1 a\n<nil>"}},
		"arguments": {args: []string{"--init", "-init=1", "--init-child=false", "-init-child", "--initial", "--root=/", "init", "-"}, hosts: hosts, small: true,
			want: map[string]string{"args": "[guest-agent --initial --root=/ init - --init-child]"}},
		"HOME is set": {home: "HOME=/home/x", small: true,
			want: map[string]string{"env": "[HOME=/home/x PATH=" + pid1Path + " TERM=linux]"}},
		"/tmp is a link": {tmp: "/etc", hosts: hosts, small: true,
			want: map[string]string{"hostname": "sandbox"}},
	} {
		t.Run(name, func(t *testing.T) {
			found := map[string]map[string]any{}
			for _, init := range []string{"Go", "C"} {
				dir := t.TempDir()
				tree := filepath.Join(dir, "tree")
				files := map[string]string{"etc/hosts": tc.hosts, "sbin/guest-agent": agent, "sbin/safepit-init": program}
				if tc.tmp == "" {
					files["tmp/.X1-lock"], files["tmp/a/b/c"], files["tmp/a/d"] = "1", "2", "3"
				}
				for f, text := range files {
					p, mode := filepath.Join(tree, f), os.FileMode(0o600)
					if strings.HasPrefix(f, "sbin/") {
						b, err := os.ReadFile(text)
						if err != nil {
							t.Fatal(err)
						}
						text, mode = string(b), 0o755
					}
					if err := errors.Join(os.MkdirAll(filepath.Dir(p), 0o755), os.WriteFile(p, []byte(text), mode)); err != nil {
						t.Fatal(err)
					}
				}
				if tc.tmp != "" {
					if err := os.Symlink(tc.tmp, filepath.Join(tree, "tmp")); err != nil {
						t.Fatal(err)
					}
				} else if err := os.Symlink("/etc", filepath.Join(tree, "tmp/a/link")); err != nil {
					t.Fatal(err)
				}
				disk, root := filepath.Join(dir, "disk"), filepath.Join(dir, "root")
				if err := errors.Join(os.Mkdir(filepath.Join(tree, "proc"), 0o755), os.Mkdir(filepath.Join(tree, "sys"), 0o755), os.Mkdir(filepath.Join(tree, "dev"), 0o755),
					os.Mkdir(root, 0o755), os.WriteFile(disk, nil, 0o600), os.Truncate(disk, 48<<20)); err != nil {
					t.Fatal(err)
				}
				if tc.cmdline != "" {
					if err := os.WriteFile(filepath.Join(dir, "cmdline"), []byte(tc.cmdline), 0o644); err != nil {
						t.Fatal(err)
					}
				}
				if out, err := exec.Command("mkfs.ext4", "-q", "-F", "-d", tree, disk).CombinedOutput(); err != nil {
					t.Fatalf("mkfs.ext4: %v: %s", err, out)
				}
				if err := os.Truncate(disk, 200<<20); err != nil {
					t.Fatal(err)
				}
				args := []string{"--mount", "--uts", "--net", "--ipc", "--pid", "--fork", "sh", "-c", pid1Script, "sh"}
				if init == "Go" {
					args = append(args, "/sbin/guest-agent", "--init")
				} else {
					args = append(args, "/sbin/safepit-init")
				}
				cmd := exec.Command("unshare", append(args, tc.args...)...)
				chroot, err := exec.LookPath("chroot")
				if err != nil {
					t.Fatal(err)
				}
				home := tc.home
				if home == "" {
					home = "HOME=/"
				}
				cmd.Env = append(os.Environ(), "DISK="+disk, "ROOT="+root, "ASSETS="+dir, "CHROOT="+chroot, "AGENT="+agent, "FIRST="+home)
				var stdout, stderr bytes.Buffer
				cmd.Stdout, cmd.Stderr = &stdout, &stderr
				err = cmd.Run()
				// Powering off a PID namespace ends its PID 1 with SIGINT.
				var ee *exec.ExitError
				if !errors.As(err, &ee) || ee.ExitCode() != 128+int(syscall.SIGINT) && ee.Sys().(syscall.WaitStatus).Signal() != syscall.SIGINT {
					t.Errorf("%s: it did not power off: %v", init, err)
				}
				var got map[string]any
				if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
					t.Fatalf("%s: %v\n%s%s", init, err, &stdout, &stderr)
				}
				if init == "C" && stderr.Len() > 0 {
					t.Errorf("the init in C has something to say:\n%s", &stderr)
				}
				found[init] = got
			}
			goes, c := found["Go"], found["C"]
			for _, k := range slices.Sorted(maps.Keys(goes)) {
				if !reflect.DeepEqual(goes[k], c[k]) {
					t.Errorf("%s:\n  in Go %v\n  in C  %v", k, goes[k], c[k])
				}
			}
			if len(goes) != len(c) {
				t.Errorf("in Go %v\nin C %v", goes, c)
			}
			want := map[string]string{"reaped": "true", "signals": "[terminated interrupt]", "parent": "1", "/proc/1/comm": "guest-agent\n<nil>",
				"/tmp": "dtrwxrwxrwx [] <nil>", "/tmp on /": "true", "/dev/fd": "/proc/self/fd", "/dev/stderr": "/proc/self/fd/2",
				"env": "[HOME=/root PATH=" + pid1Path + " TERM=linux]"}
			maps.Copy(want, tc.want)
			for k, v := range want {
				if got := fmt.Sprint(c[k]); got != v {
					t.Errorf("%s: %q, want %q", k, got, v)
				}
			}
			if flags := fmt.Sprint(c["/sys/class/net/lo/flags"]); flags != "0x9\n<nil>" { // up, and a loopback
				t.Errorf("lo has the flags %s", flags)
			}
			if mib := c["MiB"].(float64); tc.small && mib >= 48 || !tc.small && mib < 150 { // of 48 and 200, less the tables
				t.Errorf("the file system has %.0f MiB", mib)
			}
			// What programs leave in /tmp takes disk, not memory.
			if slices.ContainsFunc(c["mounts"].([]any), func(l any) bool { return strings.HasPrefix(l.(string), "/tmp ") }) {
				t.Errorf("/tmp is mounted: %v", c["mounts"])
			}
			for _, m := range []string{"/proc ", "/sys ", "/dev ", "/dev/pts ", "/dev/shm ", "/run "} {
				if tc.cmdline == "" && !slices.ContainsFunc(c["mounts"].([]any), func(l any) bool { return strings.HasPrefix(l.(string), m) }) {
					t.Errorf("no %s among %v", m, c["mounts"])
				}
			}
		})
	}
}
