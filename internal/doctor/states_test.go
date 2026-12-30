package doctor

import (
	"errors"
	"os"
	"strings"
	"testing"
)

// Each thing that can be wrong says what it is, and how to fix it.
func TestFailuresSayWhatToFix(t *testing.T) {
	for name, tc := range map[string]struct {
		runtime string
		change  func(p *fakeProbe)
		check   string
		detail  string
		fix     string
	}{
		"KVM without permission": {"firecracker", func(p *fakeProbe) { p.kvm.Err = os.ErrPermission }, "kvm", "permission denied", "kvm group"},
		"KVM that is broken":     {"firecracker", func(p *fakeProbe) { p.kvm.Err = errors.New("no such device") }, "kvm", "no such device", "kvm module"},
		"a mute Firecracker": {"firecracker", func(p *fakeProbe) {
			p.versionErr = map[string]error{"/usr/local/bin/firecracker": errors.New("exec format error")}
		}, "firecracker", "exec format error", "v1.16+"},
		"a version of nothing": {"firecracker", func(p *fakeProbe) { p.versions["/usr/local/bin/firecracker"] = "hello\nworld" }, "firecracker", `"hello"`, "v1.16+"},
		"cgroups unreadable":   {"gvisor", func(p *fakeProbe) { p.cgroups = CgroupState{Err: errors.New("input/output error")} }, "cgroups", "input/output error", "/sys/fs/cgroup"},
		"no memory controller": {"gvisor", func(p *fakeProbe) { p.cgroups.Controllers = []string{"cpu"} }, "cgroups", "missing: memory", "subtree_control"},
		"no cpu controller":    {"gvisor", func(p *fakeProbe) { p.cgroups.Controllers = []string{"memory"} }, "cgroups", "missing: cpu", "subtree_control"},
		"a data dir with an error": {"gvisor", func(p *fakeProbe) {
			p.dirs[testDataDir] = DirState{Exists: true, Err: errors.New("not a directory")}
		}, "data-dir", "not a directory", "chown"},
		"a kernel that can't be read": {"firecracker", func(p *fakeProbe) {
			p.files["/var/lib/safepit/vmlinux"] = FileState{Err: os.ErrPermission}
		}, "kernel", "permission denied", "readable"},
		"an empty kernel": {"firecracker", func(p *fakeProbe) {
			p.files["/var/lib/safepit/vmlinux"] = FileState{Exists: true}
		}, "kernel", "not a non-empty kernel file", "replace"},
	} {
		t.Run(name, func(t *testing.T) {
			p := baseFirecracker()
			if tc.runtime == "gvisor" {
				p = baseGVisor()
			}
			if rep := Run(p, Options{DataDir: testDataDir, Runtime: tc.runtime}); !rep.Usable {
				t.Fatalf("not usable before the change: %+v", rep.Checks)
			}
			tc.change(p)
			rep := Run(p, Options{DataDir: testDataDir, Runtime: tc.runtime})
			c := checkByName(t, rep, tc.check)
			if c.Status != StatusFail || rep.Usable || !strings.Contains(c.Detail, tc.detail) || !strings.Contains(c.Fix, tc.fix) {
				t.Errorf("%+v, usable %v; want a failure with %q and the fix %q", c, rep.Usable, tc.detail, tc.fix)
			}
		})
	}
}

// Without options doctor looks at what a server would do by default.
func TestDefaultOptions(t *testing.T) {
	rep := Run(baseFirecracker(), Options{DataDir: testDataDir})
	if rep.Requested != "auto" || !rep.Usable {
		t.Errorf("asked for %q, usable %v", rep.Requested, rep.Usable)
	}
	if c := checkByName(t, rep, "template"); !strings.Contains(c.Detail, "templates/base/") {
		t.Errorf("template %+v", c)
	}
}
