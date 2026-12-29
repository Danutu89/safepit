//go:build linux || darwin

package doctor

import (
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"testing"
)

// The real probe, on files of the test and on what every machine has.

func TestProbeDir(t *testing.T) {
	p, d := NewProbe(), t.TempDir()
	st := p.Dir(d)
	if !st.Exists || !st.Writable || st.Err != nil || st.FreeBytes <= 0 || st.Filesystem == "" {
		t.Errorf("a directory: %+v", st)
	}
	// One that is not there yet has the room of where it would be made.
	missing := p.Dir(filepath.Join(d, "a", "b"))
	if missing.Exists || missing.Writable || missing.Err != nil || missing.FreeBytes <= 0 || missing.Filesystem != st.Filesystem {
		t.Errorf("a missing one: %+v", missing)
	}
	f := filepath.Join(d, "file")
	if err := os.WriteFile(f, []byte("abc"), 0o600); err != nil {
		t.Fatal(err)
	}
	if st := p.Dir(f); !st.Exists || st.Writable || st.Err == nil {
		t.Errorf("a file: %+v", st)
	}
	if st := p.Dir(filepath.Join(f, "x")); st.Exists || st.Err == nil {
		t.Errorf("below a file: %+v", st)
	}
	if st := p.Dir("none/of/this"); st.Exists || st.FreeBytes <= 0 {
		t.Errorf("a missing relative one: %+v", st)
	}
	if os.Geteuid() == 0 {
		return // root writes everywhere
	}
	if err := os.Chmod(d, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(d, 0o700) })
	if st := p.Dir(d); !st.Exists || st.Writable || st.Err == nil {
		t.Errorf("a read-only one: %+v", st)
	}
}

func TestProbeStatAndDevice(t *testing.T) {
	p, d := NewProbe(), t.TempDir()
	f := filepath.Join(d, "file")
	if err := os.WriteFile(f, []byte("abc"), 0o400); err != nil {
		t.Fatal(err)
	}
	if st := p.Stat(f); st != (FileState{Exists: true, Size: 3}) {
		t.Errorf("a file: %+v", st)
	}
	if st := p.Stat(d); !st.Exists || !st.IsDir {
		t.Errorf("a directory: %+v", st)
	}
	if st := p.Stat(filepath.Join(d, "none")); st != (FileState{}) {
		t.Errorf("nothing: %+v", st)
	}
	if st := p.Stat(filepath.Join(f, "x")); st.Exists || st.Err == nil {
		t.Errorf("below a file: %+v", st)
	}
	if st := p.Device("/dev/null"); st != (DeviceState{Present: true}) {
		t.Errorf("/dev/null: %+v", st)
	}
	if st := p.Device(filepath.Join(d, "none")); st != (DeviceState{}) {
		t.Errorf("no device: %+v", st)
	}
	if st := p.Device(d); !st.Present || st.Err == nil { // not even root opens a directory to write
		t.Errorf("one that does not open: %+v", st)
	}
}

func TestProbeVersion(t *testing.T) {
	d := t.TempDir()
	t.Setenv("PATH", d+":/usr/bin:/bin")
	for name, script := range map[string]string{
		"good":   "echo \"$1 v1.2\"",
		"broken": "echo no library >&2; exit 3",
		"silent": "exit 3",
	} {
		if err := os.WriteFile(filepath.Join(d, name), []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	p := NewProbe()
	bin, err := p.LookPath("good")
	if err != nil || bin != filepath.Join(d, "good") {
		t.Fatalf("found %q, %v", bin, err)
	}
	if v, err := p.Version(bin); err != nil || v != "--version v1.2" {
		t.Errorf("version %q, %v", v, err)
	}
	if _, err := p.Version(filepath.Join(d, "broken")); err == nil || !strings.Contains(err.Error(), "no library") {
		t.Errorf("one that fails: %v", err)
	}
	if _, err := p.Version(filepath.Join(d, "silent")); err == nil || !strings.Contains(err.Error(), "exit status 3") {
		t.Errorf("one that fails without a word: %v", err)
	}
	if bin, err := p.LookPath("no-such-program"); err == nil {
		t.Errorf("found %q", bin)
	}
}

func TestProbeHost(t *testing.T) {
	p := NewProbe()
	if i := p.Platform(); i.GOOS != goruntime.GOOS || i.GOARCH != goruntime.GOARCH || i.Kernel == "" || strings.Contains(i.Kernel, "\x00") {
		t.Errorf("platform %+v", i)
	}
	if u := p.User(); u.Root != (os.Geteuid() == 0) || goruntime.GOOS != "linux" && u.Mount {
		t.Errorf("user %+v", u)
	}
	_, err := os.Stat("/sys/fs/cgroup/cgroup.controllers")
	if c := p.Cgroups(); c.V2 != (err == nil) || c.V2 && c.Err != nil {
		t.Errorf("cgroups %+v, stat: %v", c, err)
	}
	_, err = os.Stat("/dev/kvm")
	if k := p.KVM(); k.Present != (err == nil) || !k.Present && k.Err != nil {
		t.Errorf("KVM %+v, stat: %v", k, err)
	}
	d := t.TempDir()
	fs := p.Dir(d).Filesystem
	if r := p.Reflink(filepath.Join(d, "none")); r.Filesystem != fs || goruntime.GOOS == "darwin" && fs == "apfs" && !r.Supported {
		t.Errorf("reflink %+v on %s", r, fs)
	}
	if r := p.Reflink(""); r != (ReflinkState{}) {
		t.Errorf("reflink of nothing: %+v", r)
	}
}

func TestReflinkForFS(t *testing.T) {
	for fs, want := range map[string][2]bool{"btrfs": {true, true}, "apfs": {true, true}, "ext4": {true, false}, "xfs": {false, false}, "fs-0x1": {false, false}} {
		if st := reflinkForFS(fs); st.Known != want[0] || st.Supported != want[1] || st.Filesystem != fs {
			t.Errorf("%s: %+v", fs, st)
		}
	}
	if got := fmtMagic(0xEF53); got != "fs-0xef53" {
		t.Error(got)
	}
}

// Without the binaries no runtime with isolation can be picked: Linux says so,
// a Mac is left with the local one.
func TestSelectRuntimeWithoutBinaries(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	p := NewProbe()
	if rt, err := p.SelectRuntime("local"); rt != "local" || err != nil {
		t.Errorf("local: %q, %v", rt, err)
	}
	for _, pref := range []string{"firecracker", "gvisor"} {
		if rt, err := p.SelectRuntime(pref); rt != pref || err == nil {
			t.Errorf("%s: %q, %v", pref, rt, err)
		}
	}
	rt, err := p.SelectRuntime("auto")
	if goruntime.GOOS == "linux" {
		if rt != "" || err == nil {
			t.Errorf("auto: %q, %v", rt, err)
		}
	} else if rt != "local" || err != nil {
		t.Errorf("auto: %q, %v", rt, err)
	}
	if rt, err := p.SelectRuntime("docker"); rt != "" || err == nil || !strings.Contains(err.Error(), `unknown runtime "docker"`) {
		t.Errorf("docker: %q, %v", rt, err)
	}
}
