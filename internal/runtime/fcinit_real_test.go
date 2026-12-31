//go:build linux

package runtime

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// A VM boots with the init of its template, and one of before there was any with the
// agent as its init. Both do the same for what runs in it. How much memory each
// takes is in the log of the test.
func TestRealFirecrackerInit(t *testing.T) {
	for name, want := range map[string]string{"template": guestInitPath, "template of before": guestAgentPath} {
		t.Run(name, func(t *testing.T) {
			f := realFirecracker(t, Options{NoTemplateSnapshots: true}) // each create boots
			if want == guestAgentPath {
				src, dir := f.templateRootfs(Spec{}), t.TempDir()
				f.TemplatesDir = dir
				if err := os.Mkdir(filepath.Join(dir, "base"), 0o755); err != nil {
					t.Fatal(err)
				}
				img := f.templateRootfs(Spec{})
				if err := cloneOrCopy(src, img); err != nil {
					t.Fatal(err)
				}
				for _, p := range []string{"/usr/sbin", "/sbin"} { // the second is a link to the first, or not
					if out, err := exec.Command("debugfs", "-w", "-R", "rm "+p+"/safepit-init", img).CombinedOutput(); err != nil {
						t.Fatalf("%v: %s", err, out)
					}
				}
			}
			const id = "fcinit"
			step(t, "create", func() error {
				_, err := f.Create(t.Context(), Spec{ID: id, MemoryMiB: 256, DiskMiB: 3000})
				return err
			})
			c := realFCGuest(t, f, id)
			for what, tc := range map[string][2]string{
				"init":     {"tr '\\0' '\\n' < /proc/1/cmdline | head -n 1; readlink /proc/1/exe | sed 's|^/usr||'; cat /proc/1/comm", want + "\n" + want + "\nguest-agent\n"},
				"name":     {"hostname; grep -c '^127.0.1.1 " + id + "$' /etc/hosts", id + "\n1\n"},
				"loopback": {"cat /sys/class/net/lo/flags", "0x9\n"},
				"disk":     {"df -m / | awk 'NR == 2 {print ($2 > 2700)}'", "1\n"},
				"orphans":  {"(sleep 0.1 &); sleep 1; grep -l '^State:.Z' /proc/[0-9]*/status; true", ""},
			} {
				if r := realShell(t, c, tc[0]); r.Stdout != tc[1] {
					t.Errorf("%s: %+v, want %q", what, r, tc[1])
				}
			}
			t.Logf("memory: %s", realShell(t, c, `for p in 1 $PPID; do echo "process $p:" $(grep -E '^(VmRSS|RssAnon|Threads)' /proc/$p/status); done; grep -E '^(MemFree|MemAvailable)' /proc/meminfo; uptime`).Stdout)

			// What ends PID 1 ends the agent, and then the VM.
			realShell(t, c, "(sleep 0.2; kill -TERM 1) >/dev/null 2>&1 &")
			for end := time.Now().Add(30 * time.Second); ; time.Sleep(50 * time.Millisecond) {
				if _, exited := f.Exited(id); exited {
					break
				}
				if time.Now().After(end) {
					t.Fatal("the VM still runs after SIGTERM")
				}
			}
			if err := f.Destroy(t.Context(), id); err != nil {
				t.Fatal(err)
			}
		})
	}
}
