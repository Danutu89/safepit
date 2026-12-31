package scripts

import (
	"os"
	"regexp"
	"testing"

	sprelease "github.com/Danutu89/safepit/internal/release"
)

// sp server upgrade installs the runtime that its release pins, and selfhost.sh
// the one it pins itself: they must be the same.
func TestPinsMatchSelfhost(t *testing.T) {
	b, err := os.ReadFile("selfhost.sh")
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
				t.Fatalf("selfhost.sh has no case for %s", machine)
			}
			text = "\n" + m[1]
		}
		m := regexp.MustCompile(`\n\s*` + name + `=(\S+)`).FindStringSubmatch(text)
		if m == nil {
			t.Fatalf("selfhost.sh has no %s for %q", name, machine)
		}
		return m[1]
	}
	p := sprelease.CurrentPins()
	if got, want := p.Firecracker.Version, pin("FC_VERSION", ""); got != want {
		t.Errorf("Firecracker: %s, selfhost.sh %s", got, want)
	}
	if got, want := p.GVisor.Version, pin("GV_VERSION", ""); got != want {
		t.Errorf("gVisor: %s, selfhost.sh %s", got, want)
	}
	if got, want := p.Kernel, pin("KERNEL_VERSION", ""); got != want {
		t.Errorf("kernel: %s, selfhost.sh %s", got, want)
	}
	fcURL, gvURL := pin("FC_URL", ""), pin("GV_URL", "")
	for _, m := range []string{"x86_64", "aarch64"} {
		fc, gv := p.Firecracker, p.GVisor
		if want := fcURL + "/" + fc.Version + "/firecracker-" + fc.Version + "-" + m + ".tgz"; fc.URL[m] != want {
			t.Errorf("Firecracker on %s: %s, selfhost.sh %s", m, fc.URL[m], want)
		}
		if want := "sha256:" + pin("FC_SHA256", m); fc.Digest[m] != want {
			t.Errorf("Firecracker on %s: %s, selfhost.sh %s", m, fc.Digest[m], want)
		}
		if want := gvURL + "/" + gv.Version + "/" + m + "/gvisor.tar.bz2"; gv.URL[m] != want {
			t.Errorf("gVisor on %s: %s, selfhost.sh %s", m, gv.URL[m], want)
		}
		if want := "sha512:" + pin("GV_SHA512_bz2", m); gv.Digest[m] != want {
			t.Errorf("gVisor on %s: %s, selfhost.sh %s", m, gv.Digest[m], want)
		}
	}
}
