//go:build linux || darwin

package runtime_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/Danutu89/safepit/internal/doctor"
	"github.com/Danutu89/safepit/internal/runtime"
)

// linuxServer is the real probe of doctor, which finds programs and files by
// itself, on a described Linux server with KVM.
type linuxServer struct {
	doctor.Probe
	root    bool
	cgroups doctor.CgroupState
}

func (linuxServer) Platform() doctor.PlatformInfo {
	return doctor.PlatformInfo{GOOS: "linux", GOARCH: "amd64", Kernel: "6.12.0"}
}
func (linuxServer) KVM() doctor.KVMState                 { return doctor.KVMState{Present: true} }
func (s linuxServer) User() doctor.UserState             { return doctor.UserState{Root: s.root, Mount: s.root} }
func (s linuxServer) Cgroups() doctor.CgroupState        { return s.cgroups }
func (linuxServer) SelectRuntime(string) (string, error) { return "firecracker", nil }
func (s linuxServer) Dir(string) doctor.DirState {
	return doctor.DirState{Exists: true, Writable: true, FreeBytes: 100 << 30}
}

// What sp doctor says about a server is what the server does when it starts.
func TestDoctorAndTheNodeAgree(t *testing.T) {
	program := func(dir, name string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\necho \""+name+" v1.16.0\"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// gVisor is there too: it must never be the way out of a missing jailer.
	both, noJailer := t.TempDir(), t.TempDir()
	for _, dir := range []string{both, noJailer} {
		program(dir, "firecracker")
		program(dir, "runsc")
	}
	program(both, "jailer")

	cg := t.TempDir()
	if err := os.WriteFile(filepath.Join(cg, "cgroup.controllers"), []byte("cpuset cpu io memory pids\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	v2 := doctor.CgroupState{V2: true, Controllers: []string{"cpuset", "cpu", "io", "memory", "pids"}}
	readOnly := v2
	readOnly.ReadOnly = true

	for _, tc := range []struct {
		name    string
		path    string
		euid    int
		mounts  string
		cgroups doctor.CgroupState
		jailed  bool // starts with the jailer
	}{
		{"ready", both, 0, "cgroup2 " + cg + " cgroup2 rw,nosuid 0 0\n", v2, true},
		{"jailer missing", noJailer, 0, "cgroup2 " + cg + " cgroup2 rw,nosuid 0 0\n", v2, false},
		{"not root", both, 1000, "cgroup2 " + cg + " cgroup2 rw,nosuid 0 0\n", v2, false},
		{"cgroups read-only", both, 0, "cgroup2 " + cg + " cgroup2 ro,nosuid 0 0\n", readOnly, false},
		{"no cgroup v2", both, 0, "", doctor.CgroupState{}, false},
	} {
		for _, pref := range []string{"firecracker", "auto"} {
			for _, optOut := range []bool{false, true} {
				t.Setenv("PATH", tc.path)
				data := t.TempDir()
				rootfs := filepath.Join(runtime.DefaultTemplatesDir(data), "base", "rootfs.ext4")
				if err := os.MkdirAll(filepath.Dir(rootfs), 0o755); err != nil {
					t.Fatal(err)
				}
				for _, f := range []string{rootfs, runtime.DefaultKernelPath(data)} {
					if err := os.WriteFile(f, []byte("x"), 0o644); err != nil {
						t.Fatal(err)
					}
				}

				rep := doctor.Run(linuxServer{doctor.NewProbe(), tc.euid == 0, tc.cgroups},
					doctor.Options{DataDir: data, Runtime: pref, NoJailer: optOut})
				rt, err := runtime.OpenOnLinux(pref, data, runtime.Options{NoJailer: optOut}, tc.euid, tc.mounts)
				if err == nil {
					if rt.Name() != rep.Selected {
						t.Errorf("%s, --runtime=%s: the node runs %s, doctor says %s", tc.name, pref, rt.Name(), rep.Selected)
					}
					rt.Close()
				}
				if want := tc.jailed || optOut; (err == nil) != want || rep.Usable != want {
					t.Errorf("%s, --runtime=%s, --no-jailer=%v: node: %v, doctor usable: %v; want both %v\n%+v",
						tc.name, pref, optOut, err, rep.Usable, want, rep.Checks)
				}
			}
		}
	}
}
