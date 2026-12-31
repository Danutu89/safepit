package scripts

import (
	"os"
	"regexp"
	"testing"

	sprelease "github.com/Danutu89/safepit/internal/release"
)

// sp server upgrade installs the runtime that its release pins, and selfhost.sh and
// node-install.sh the one they pin themselves: they must be the same.
func TestPinsMatchInstallers(t *testing.T) {
	for _, name := range []string{"selfhost.sh", "node-install.sh"} {
		t.Run(name, func(t *testing.T) { checkPins(t, name) })
	}
}

func checkPins(t *testing.T, file string) {
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	script := string(b)
	// pin returns the value of NAME=value in the block of machine, or of the
	// whole script when machine is "".
	pin := func(name, machine string) string {
		t.Helper()
		text := script
		if machine != "" {
			m := regexp.MustCompile(`(?s)\n\s+` + machine + `\)\n(.*?);;`).FindStringSubmatch(script)
			if m == nil {
				t.Fatalf("%s has no case for %s", file, machine)
			}
			text = "\n" + m[1]
		}
		m := regexp.MustCompile(`\n\s*` + name + `=(\S+)`).FindStringSubmatch(text)
		if m == nil {
			t.Fatalf("%s has no %s for %q", file, name, machine)
		}
		return m[1]
	}
	p := sprelease.CurrentPins()
	if got, want := p.Firecracker.Version, pin("FC_VERSION", ""); got != want {
		t.Errorf("Firecracker: %s, %s %s", got, file, want)
	}
	if got, want := p.GVisor.Version, pin("GV_VERSION", ""); got != want {
		t.Errorf("gVisor: %s, %s %s", got, file, want)
	}
	if got, want := p.Kernel, pin("KERNEL_VERSION", ""); got != want {
		t.Errorf("kernel: %s, %s %s", got, file, want)
	}
	fcURL, gvURL := pin("FC_URL", ""), pin("GV_URL", "")
	for _, m := range []string{"x86_64", "aarch64"} {
		fc, gv := p.Firecracker, p.GVisor
		if want := fcURL + "/" + fc.Version + "/firecracker-" + fc.Version + "-" + m + ".tgz"; fc.URL[m] != want {
			t.Errorf("Firecracker on %s: %s, %s %s", m, fc.URL[m], file, want)
		}
		if want := "sha256:" + pin("FC_SHA256", m); fc.Digest[m] != want {
			t.Errorf("Firecracker on %s: %s, %s %s", m, fc.Digest[m], file, want)
		}
		if want := gvURL + "/" + gv.Version + "/" + m + "/gvisor.tar.bz2"; gv.URL[m] != want {
			t.Errorf("gVisor on %s: %s, %s %s", m, gv.URL[m], file, want)
		}
		if want := "sha512:" + pin("GV_SHA512_bz2", m); gv.Digest[m] != want {
			t.Errorf("gVisor on %s: %s, %s %s", m, gv.Digest[m], file, want)
		}
	}
}
