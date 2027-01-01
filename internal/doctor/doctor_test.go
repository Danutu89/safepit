package doctor

import (
	"errors"
	"os"
	"strings"
	"testing"
)

type fakeProbe struct {
	platform   PlatformInfo
	kvm        KVMState
	bins       map[string]string
	binaryErrs map[string]error
	versions   map[string]string
	versionErr map[string]error
	devices    map[string]DeviceState
	files      map[string]FileState
	dirs       map[string]DirState
	reflink    ReflinkState
	cgroups    CgroupState
	user       UserState
	pressure   error
	selectErr  error
	writeback  WritebackState
}

func (f *fakeProbe) Platform() PlatformInfo { return f.platform }

func (f *fakeProbe) KVM() KVMState { return f.kvm }

func (f *fakeProbe) LookPath(name string) (string, error) {
	if err, ok := f.binaryErrs[name]; ok {
		return "", err
	}
	if p, ok := f.bins[name]; ok && p != "" {
		return p, nil
	}
	return "", errors.New("executable file not found in $PATH")
}

func (f *fakeProbe) Version(bin string) (string, error) {
	if err, ok := f.versionErr[bin]; ok {
		return "", err
	}
	if v, ok := f.versions[bin]; ok {
		return v, nil
	}
	return "", errors.New("no version")
}

func (f *fakeProbe) Device(path string) DeviceState {
	if d, ok := f.devices[path]; ok {
		return d
	}
	return DeviceState{}
}

func (f *fakeProbe) Stat(path string) FileState {
	if st, ok := f.files[path]; ok {
		return st
	}
	return FileState{}
}

func (f *fakeProbe) Dir(path string) DirState {
	if d, ok := f.dirs[path]; ok {
		return d
	}
	return DirState{}
}

func (f *fakeProbe) Reflink(dir string) ReflinkState { return f.reflink }

func (f *fakeProbe) Cgroups() CgroupState { return f.cgroups }

func (f *fakeProbe) CPUPressure() error { return f.pressure }

func (f *fakeProbe) Writeback(dir string) WritebackState { return f.writeback }

func (f *fakeProbe) User() UserState { return f.user }

func (f *fakeProbe) SelectRuntime(pref string) (string, error) {
	if f.selectErr != nil {
		return "", f.selectErr
	}
	if pref != "auto" && pref != "" {
		return pref, nil
	}
	if f.platform.GOOS == "linux" && f.kvm.Present && f.kvm.Err == nil {
		if _, ok := f.bins["firecracker"]; ok {
			return "firecracker", nil
		}
	}
	if f.platform.GOOS == "linux" {
		if _, ok := f.bins["runsc"]; ok {
			return "gvisor", nil
		}
	}
	if f.platform.GOOS == "linux" {
		// Same contract as runtime.Open: on Linux auto never picks the
		// runtime without isolation.
		return "", errors.New("runtime: no isolated runtime on this host")
	}
	return "local", nil
}

const testDataDir = "/var/lib/safepit"

func baseFirecracker() *fakeProbe {
	return &fakeProbe{
		platform: PlatformInfo{GOOS: "linux", GOARCH: "amd64", Kernel: "6.8.0-45-generic"},
		kvm:      KVMState{Present: true},
		bins: map[string]string{
			"firecracker": "/usr/local/bin/firecracker",
			"jailer":      "/usr/local/bin/jailer",
		},
		versions: map[string]string{
			"/usr/local/bin/firecracker": "Firecracker v1.16.0",
			"/usr/local/bin/jailer":      "Firecracker jailer v1.16.0",
		},
		devices: map[string]DeviceState{
			"/dev/vhost-vsock": {Present: true},
		},
		files: map[string]FileState{
			"/var/lib/safepit/vmlinux":                    {Exists: true, Size: 20 << 20},
			"/var/lib/safepit/templates/base/rootfs.ext4": {Exists: true, Size: 2 << 30},
		},
		dirs: map[string]DirState{
			testDataDir: {Exists: true, Writable: true, FreeBytes: 50 << 30, Filesystem: "btrfs"},
		},
		reflink: ReflinkState{Known: true, Supported: true, Filesystem: "btrfs"},
		cgroups: CgroupState{V2: true, Controllers: []string{"cpuset", "cpu", "memory", "pids"}},
		user:    UserState{Root: true, Mount: true},
	}
}

func baseGVisor() *fakeProbe {
	p := baseFirecracker()
	p.kvm = KVMState{}
	p.bins = map[string]string{"runsc": "/usr/local/bin/runsc"}
	p.versions = map[string]string{"/usr/local/bin/runsc": "runsc version release-20240101.0"}
	p.devices = map[string]DeviceState{}
	p.files = map[string]FileState{
		"/var/lib/safepit/templates/base/rootfs": {Exists: true, IsDir: true},
	}
	return p
}

func checkByName(t *testing.T, rep Report, name string) Check {
	t.Helper()
	for _, c := range rep.Checks {
		if c.Name == name {
			return c
		}
	}
	t.Fatalf("check %q missing from report: %+v", name, rep.Checks)
	return Check{}
}

func TestMacOSOnlyLocalWorks(t *testing.T) {
	p := &fakeProbe{
		platform: PlatformInfo{GOOS: "darwin", GOARCH: "arm64", Kernel: "23.6.0"},
		dirs: map[string]DirState{
			testDataDir: {Exists: true, Writable: true, FreeBytes: 100 << 30, Filesystem: "apfs"},
		},
		reflink: ReflinkState{Known: true, Supported: true, Filesystem: "apfs"},
		cgroups: CgroupState{},
	}
	rep := Run(p, Options{DataDir: testDataDir, Runtime: "auto"})
	if rep.Selected != "local" || rep.Production || rep.Usable {
		t.Fatalf("selected=%q production=%v usable=%v, want local/false/false", rep.Selected, rep.Production, rep.Usable)
	}
	plat := checkByName(t, rep, "platform")
	if plat.Status != StatusFail || !strings.Contains(plat.Detail, "only the local runtime works on macOS") {
		t.Fatalf("platform check = %+v", plat)
	}
	rt := checkByName(t, rep, "runtime")
	if rt.Status != StatusFail || !strings.Contains(rt.Detail, "no isolation") {
		t.Fatalf("runtime check = %+v", rt)
	}
	kvm := checkByName(t, rep, "kvm")
	if kvm.Status != StatusWarn {
		t.Fatalf("kvm check on macOS = %+v, want warn", kvm)
	}
}

func TestFirecrackerReady(t *testing.T) {
	p := baseFirecracker()
	rep := Run(p, Options{DataDir: testDataDir, Runtime: "auto"})
	if rep.Selected != "firecracker" || !rep.Production || !rep.Usable {
		t.Fatalf("selected=%q production=%v usable=%v checks=%+v", rep.Selected, rep.Production, rep.Usable, rep.Checks)
	}
	for _, name := range []string{"platform", "kvm", "firecracker", "vhost-vsock", "cgroups", "data-dir", "reflink", "kernel", "template", "runtime"} {
		c := checkByName(t, rep, name)
		if c.Status != StatusOK {
			t.Errorf("%s = %q (%s), want ok", name, c.Status, c.Detail)
		}
	}
	if c := checkByName(t, rep, "runsc"); c.Status != StatusWarn {
		t.Errorf("runsc on firecracker host = %+v, want warn", c)
	}
	if c := checkByName(t, rep, "firecracker"); !strings.Contains(c.Detail, "v1.16.0") {
		t.Errorf("firecracker version missing: %q", c.Detail)
	}
}

func TestKVMIsStates(t *testing.T) {
	// missing
	p := baseFirecracker()
	p.kvm = KVMState{Present: false}
	rep := Run(p, Options{DataDir: testDataDir, Runtime: "firecracker"})
	if rep.Usable {
		t.Fatal("usable with missing /dev/kvm")
	}
	c := checkByName(t, rep, "kvm")
	if c.Status != StatusFail || !strings.Contains(c.Detail, "missing") || c.Fix == "" {
		t.Fatalf("missing kvm = %+v", c)
	}
	if strings.Contains(c.Detail, "permission") {
		t.Fatalf("missing kvm detail mentions permission: %q", c.Detail)
	}

	// exists, no permission
	p = baseFirecracker()
	p.kvm = KVMState{Present: true, Err: os.ErrPermission}
	rep = Run(p, Options{DataDir: testDataDir, Runtime: "firecracker"})
	c = checkByName(t, rep, "kvm")
	if c.Status != StatusFail || !strings.Contains(c.Detail, "permission denied") || !strings.Contains(c.Fix, "kvm group") {
		t.Fatalf("permission kvm = %+v", c)
	}
	if rep.Usable {
		t.Fatal("usable without /dev/kvm permission")
	}
}

func TestFirecrackerVersionTooOld(t *testing.T) {
	p := baseFirecracker()
	p.versions["/usr/local/bin/firecracker"] = "Firecracker v1.10.1"
	rep := Run(p, Options{DataDir: testDataDir, Runtime: "firecracker"})
	if rep.Usable {
		t.Fatal("usable with Firecracker v1.10")
	}
	c := checkByName(t, rep, "firecracker")
	if c.Status != StatusFail || !strings.Contains(c.Detail, "older than v1.16") {
		t.Fatalf("old firecracker = %+v", c)
	}
}

// The node refuses to start Firecracker when it cannot use the jailer, and
// auto does not fall back to gVisor then: doctor must say so before it does.
func TestJailerIsRequired(t *testing.T) {
	cases := []struct {
		name   string
		change func(*fakeProbe)
		check  string
		detail string
	}{
		{"not installed", func(p *fakeProbe) { delete(p.bins, "jailer") }, "jailer", "not found"},
		{"does not run", func(p *fakeProbe) {
			p.versionErr = map[string]error{"/usr/local/bin/jailer": errors.New("exec format error")}
		}, "jailer", "exec format error"},
		{"not root", func(p *fakeProbe) { p.user = UserState{} }, "jailer", "root"},
		{"read-only cgroups", func(p *fakeProbe) { p.cgroups.ReadOnly = true }, "cgroups", "read-only"},
		{"no cgroup v2", func(p *fakeProbe) { p.cgroups = CgroupState{} }, "cgroups", "cgroup v2 not found"},
	}
	for _, c := range cases {
		for _, runtime := range []string{"firecracker", "auto"} {
			t.Run(c.name+"/"+runtime, func(t *testing.T) {
				p := baseFirecracker()
				p.bins["runsc"] = "/usr/local/bin/runsc"
				c.change(p)
				rep := Run(p, Options{DataDir: testDataDir, Runtime: runtime})
				if rep.Selected != "firecracker" || rep.Usable {
					t.Errorf("selected=%q usable=%v, want firecracker, not usable", rep.Selected, rep.Usable)
				}
				ch := checkByName(t, rep, c.check)
				if ch.Status != StatusFail || !strings.Contains(ch.Detail, c.detail) || !strings.Contains(ch.Fix, "--no-jailer") {
					t.Errorf("%s = %+v, want fail mentioning %q and the way out", c.check, ch, c.detail)
				}

				rep = Run(p, Options{DataDir: testDataDir, Runtime: runtime, NoJailer: true})
				if !rep.Usable {
					t.Errorf("not usable with NoJailer: %+v", rep.Checks)
				}
				if ch := checkByName(t, rep, "jailer"); ch.Status != StatusWarn || !strings.Contains(ch.Detail, "--no-jailer") {
					t.Errorf("jailer with NoJailer = %+v, want a warning", ch)
				}
			})
		}
	}
}

func TestVhostVsockIsOnlyAWarning(t *testing.T) {
	for name, dev := range map[string]DeviceState{
		"missing":       {Present: false},
		"no permission": {Present: true, Err: os.ErrPermission},
	} {
		p := baseFirecracker()
		p.devices["/dev/vhost-vsock"] = dev
		rep := Run(p, Options{DataDir: testDataDir, Runtime: "firecracker"})
		c := checkByName(t, rep, "vhost-vsock")
		if c.Status != StatusWarn || !strings.Contains(c.Detail, "/dev/vhost-vsock") {
			t.Errorf("%s: check = %+v, want warn", name, c)
		}
		if !rep.Usable {
			t.Errorf("%s: usable = false, want true: %+v", name, rep.Checks)
		}
	}
}

func TestJailerReady(t *testing.T) {
	rep := Run(baseFirecracker(), Options{DataDir: testDataDir, Runtime: "firecracker"})
	if c := checkByName(t, rep, "jailer"); c.Status != StatusOK || !strings.Contains(c.Detail, "own chroot, user and cgroup") {
		t.Errorf("jailer = %+v", c)
	}
}

// The node mounts a tmpfs for each gVisor sandbox: without that right it
// starts, but every create fails.
func TestGVisorNeedsTheRightToMount(t *testing.T) {
	p := baseGVisor()
	p.user = UserState{Root: true}
	rep := Run(p, Options{DataDir: testDataDir, Runtime: "gvisor"})
	if c := checkByName(t, rep, "runsc"); rep.Usable || c.Status != StatusFail || !strings.Contains(c.Detail, "mount") || c.Fix == "" {
		t.Errorf("usable=%v runsc=%+v", rep.Usable, c)
	}
}

func TestAutoPicksGVisorWithoutKVM(t *testing.T) {
	p := baseGVisor()
	rep := Run(p, Options{DataDir: testDataDir, Runtime: "auto"})
	if rep.Selected != "gvisor" || !rep.Usable || !rep.Production {
		t.Fatalf("selected=%q usable=%v checks=%+v", rep.Selected, rep.Usable, rep.Checks)
	}
	if c := checkByName(t, rep, "kvm"); c.Status != StatusWarn || !strings.Contains(c.Detail, "not needed by runtime gvisor") {
		t.Fatalf("kvm check = %+v", c)
	}
	if c := checkByName(t, rep, "runsc"); c.Status != StatusOK || !strings.Contains(c.Detail, "release-20240101.0") {
		t.Fatalf("runsc check = %+v", c)
	}
	if c := checkByName(t, rep, "template"); c.Status != StatusOK || !strings.Contains(c.Detail, "/rootfs") {
		t.Fatalf("template check = %+v", c)
	}
}

func TestGVisorNeedsRunscAndTemplate(t *testing.T) {
	p := baseGVisor()
	delete(p.bins, "runsc")
	rep := Run(p, Options{DataDir: testDataDir, Runtime: "gvisor"})
	if rep.Usable {
		t.Fatal("usable without runsc")
	}
	c := checkByName(t, rep, "runsc")
	if c.Status != StatusFail || !strings.Contains(c.Detail, "not found") || c.Fix == "" {
		t.Fatalf("runsc missing = %+v", c)
	}

	p = baseGVisor()
	p.files["/var/lib/safepit/templates/base/rootfs"] = FileState{Exists: false}
	rep = Run(p, Options{DataDir: testDataDir, Runtime: "gvisor"})
	if rep.Usable {
		t.Fatal("usable without gvisor rootfs template")
	}
	c = checkByName(t, rep, "template")
	if c.Status != StatusFail || !strings.Contains(c.Detail, "/templates/base/rootfs") {
		t.Fatalf("template missing = %+v", c)
	}
}

func TestAutoWithoutProductionRuntimeSaysServerRefuses(t *testing.T) {
	p := &fakeProbe{
		platform: PlatformInfo{GOOS: "linux", GOARCH: "amd64", Kernel: "6.8.0"},
		dirs: map[string]DirState{
			testDataDir: {Exists: true, Writable: true, FreeBytes: 50 << 30, Filesystem: "ext4"},
		},
		reflink: ReflinkState{Known: true, Supported: false, Filesystem: "ext4"},
		cgroups: CgroupState{V2: true, Controllers: []string{"cpu", "memory"}},
	}
	rep := Run(p, Options{DataDir: testDataDir, Runtime: "auto"})
	if rep.Selected != "none" || rep.Usable || rep.Production {
		t.Fatalf("selected=%q usable=%v production=%v, want none/false/false", rep.Selected, rep.Usable, rep.Production)
	}
	rt := checkByName(t, rep, "runtime")
	if rt.Status != StatusFail {
		t.Fatalf("runtime check = %+v, want fail", rt)
	}
	for _, want := range []string{"will not start", "no isolated runtime on this host"} {
		if !strings.Contains(rt.Detail, want) {
			t.Errorf("runtime detail %q does not say %q", rt.Detail, want)
		}
	}
	for _, want := range []string{"Firecracker", "runsc"} {
		if !strings.Contains(rt.Fix, want) {
			t.Errorf("runtime fix %q does not mention %q", rt.Fix, want)
		}
	}
	// What is missing must be listed with its fix, not as "not needed".
	for _, name := range []string{"kvm", "firecracker", "runsc"} {
		c := checkByName(t, rep, name)
		if c.Fix == "" || strings.Contains(c.Detail, "not needed") {
			t.Errorf("%s = %+v, want a fix and no \"not needed\"", name, c)
		}
	}
	for _, c := range rep.Checks {
		if strings.Contains(c.Detail, "would pick") || strings.Contains(c.Detail, "runtime local") || strings.Contains(c.Detail, "local runtime") {
			t.Errorf("%s suggests the local runtime: %q", c.Name, c.Detail)
		}
	}
	if c := checkByName(t, rep, "cgroups"); c.Status != StatusOK {
		t.Fatalf("cgroups = %+v, want ok", c)
	}
}

func TestExplicitLocalIsNotProduction(t *testing.T) {
	p := baseFirecracker()
	rep := Run(p, Options{DataDir: testDataDir, Runtime: "local"})
	if rep.Selected != "local" || rep.Usable || !strings.Contains(checkByName(t, rep, "runtime").Detail, "no isolation") {
		t.Fatalf("explicit local = selected %q usable %v", rep.Selected, rep.Usable)
	}
}

func TestCgroupsV2AndControllers(t *testing.T) {
	p := baseFirecracker()
	p.cgroups = CgroupState{V2: false}
	rep := Run(p, Options{DataDir: testDataDir, Runtime: "firecracker"})
	c := checkByName(t, rep, "cgroups")
	if c.Status != StatusFail || rep.Usable || !strings.Contains(c.Detail, "cgroup v2 not found") {
		t.Fatalf("no cgroup v2: %+v", c)
	}

	p = baseFirecracker()
	p.cgroups = CgroupState{V2: true, Controllers: []string{"cpu", "pids"}}
	rep = Run(p, Options{DataDir: testDataDir, Runtime: "firecracker"})
	c = checkByName(t, rep, "cgroups")
	if c.Status != StatusFail || !strings.Contains(c.Detail, "missing: memory") {
		t.Fatalf("missing memory controller: %+v", c)
	}
}

func TestDataDirStates(t *testing.T) {
	p := baseFirecracker()
	delete(p.dirs, testDataDir)
	rep := Run(p, Options{DataDir: testDataDir, Runtime: "firecracker"})
	c := checkByName(t, rep, "data-dir")
	if c.Status != StatusFail || !strings.Contains(c.Detail, "does not exist") || rep.Usable {
		t.Fatalf("missing dir: %+v", c)
	}

	p = baseFirecracker()
	p.dirs[testDataDir] = DirState{Exists: true, Writable: false, FreeBytes: 50 << 30, Err: os.ErrPermission}
	rep = Run(p, Options{DataDir: testDataDir, Runtime: "firecracker"})
	c = checkByName(t, rep, "data-dir")
	if c.Status != StatusFail || !strings.Contains(c.Detail, "not writable") {
		t.Fatalf("readonly dir: %+v", c)
	}

	p = baseFirecracker()
	p.dirs[testDataDir] = DirState{Exists: true, Writable: true, FreeBytes: 2 << 30, Filesystem: "ext4"}
	rep = Run(p, Options{DataDir: testDataDir, Runtime: "firecracker"})
	c = checkByName(t, rep, "data-dir")
	if c.Status != StatusFail || !strings.Contains(c.Detail, "free") || rep.Usable {
		t.Fatalf("low space: %+v", c)
	}
}

// A snapshot, a fork and a hibernation write the memory of a sandbox. With a
// small limit on what the host keeps to write, or the data volume a file that a
// loop device without direct I/O caches a second time, each of them waits for
// the disk: on the x86 VM of 1 January 2027 (vm.dirty_bytes of 64 MiB, XFS on a
// loop on a loop) a snapshot took from 0.1 to 26 s. A warning, never a failure.
func TestWritebackThatSlowsSnapshots(t *testing.T) {
	for _, tc := range []struct {
		wb   WritebackState
		want Status
		says []string
	}{
		{WritebackState{Known: true, LimitBytes: 3 << 30, Sysctl: "vm.dirty_ratio = 20"}, StatusOK, []string{"3.0 GiB"}},
		{WritebackState{Known: true, LimitBytes: 64 << 20, Sysctl: "vm.dirty_bytes = 67108864"}, StatusWarn, []string{"vm.dirty_bytes = 67108864", "64.0 MiB", "snapshot"}},
		{WritebackState{Known: true, LimitBytes: 3 << 30, Sysctl: "vm.dirty_ratio = 20", Loop: "loop1", LoopKnown: true}, StatusWarn, []string{"loop1", "direct I/O", "--direct-io=on"}},
		{WritebackState{Known: true, LimitBytes: 3 << 30, Sysctl: "vm.dirty_ratio = 20", Loop: "loop0", LoopKnown: true, LoopDirectIO: true}, StatusOK, []string{"loop0"}},
		{WritebackState{}, StatusOK, []string{"not known"}},
	} {
		p := baseFirecracker()
		p.writeback = tc.wb
		rep := Run(p, Options{DataDir: testDataDir, Runtime: "firecracker"})
		c := checkByName(t, rep, "writeback")
		if c.Status != tc.want {
			t.Errorf("%+v: status %q, want %q: %s", tc.wb, c.Status, tc.want, c.Detail)
		}
		for _, s := range tc.says {
			if !strings.Contains(c.Detail+" "+c.Fix, s) {
				t.Errorf("%+v: %q doesn't say %q", tc.wb, c.Detail+" "+c.Fix, s)
			}
		}
		if !rep.Usable {
			t.Errorf("%+v must not block usability", tc.wb)
		}
	}
}

func TestReflinkNeverBlocks(t *testing.T) {
	for _, rl := range []ReflinkState{
		{Known: false, Filesystem: "xfs"},
		{Known: true, Supported: false, Filesystem: "ext4"},
	} {
		p := baseFirecracker()
		p.reflink = rl
		rep := Run(p, Options{DataDir: testDataDir, Runtime: "firecracker"})
		c := checkByName(t, rep, "reflink")
		if c.Status != StatusWarn {
			t.Fatalf("reflink %+v status = %q, want warn", rl, c.Status)
		}
		if !rep.Usable {
			t.Fatalf("reflink %+v must not block usability", rl)
		}
		if rl.Known && !strings.Contains(c.Detail, "full copy") {
			t.Fatalf("unsupported reflink detail = %q", c.Detail)
		}
		if !rl.Known && !strings.Contains(c.Detail, "without guessing") {
			t.Fatalf("unknown reflink detail = %q", c.Detail)
		}
	}
}

func TestKernelAndTemplateForFirecracker(t *testing.T) {
	p := baseFirecracker()
	p.files["/var/lib/safepit/vmlinux"] = FileState{Exists: false}
	rep := Run(p, Options{DataDir: testDataDir, Runtime: "firecracker"})
	c := checkByName(t, rep, "kernel")
	if c.Status != StatusFail || !strings.Contains(c.Detail, "/var/lib/safepit/vmlinux") || c.Fix == "" || rep.Usable {
		t.Fatalf("missing kernel: %+v", c)
	}

	p = baseFirecracker()
	p.files["/var/lib/safepit/templates/base/rootfs.ext4"] = FileState{Exists: false}
	rep = Run(p, Options{DataDir: testDataDir, Runtime: "firecracker"})
	c = checkByName(t, rep, "template")
	if c.Status != StatusFail || !strings.Contains(c.Detail, "rootfs.ext4") || rep.Usable {
		t.Fatalf("missing fc rootfs: %+v", c)
	}
}

func TestKernelCheckNotNeededForGVisor(t *testing.T) {
	p := baseGVisor()
	rep := Run(p, Options{DataDir: testDataDir, Runtime: "auto"})
	c := checkByName(t, rep, "kernel")
	if c.Status != StatusWarn || !strings.Contains(c.Detail, "not needed by runtime gvisor") {
		t.Fatalf("kernel for gvisor = %+v", c)
	}
	if !rep.Usable {
		t.Fatalf("gvisor should be usable without Firecracker kernel: %+v", rep.Checks)
	}
}

func TestVersionParsing(t *testing.T) {
	cases := []struct {
		v     string
		maj   int
		min   int
		ok    bool
		known bool
	}{
		{"Firecracker v1.16.0", 1, 16, true, true},
		{"Firecracker v1.15.1", 1, 16, false, true},
		{"Firecracker v2.0.0", 1, 16, true, true},
		{"nonsense", 1, 16, false, false},
	}
	for _, c := range cases {
		ok, known := versionAtLeast(c.v, c.maj, c.min)
		if ok != c.ok || known != c.known {
			t.Errorf("versionAtLeast(%q) = %v,%v want %v,%v", c.v, ok, known, c.ok, c.known)
		}
	}
}

func TestHumanBytes(t *testing.T) {
	if got := humanBytes(5 << 30); got != "5.0 GiB" {
		t.Errorf("humanBytes(5GiB) = %q", got)
	}
	if got := humanBytes(512); got != "512 B" {
		t.Errorf("humanBytes(512) = %q", got)
	}
}

// A host must not be reported ready when the runtime binary is broken, when
// its version cannot be read, or when the runtime package itself refuses it.
func TestNoFalseGreen(t *testing.T) {
	cases := []struct {
		name    string
		probe   func() *fakeProbe
		runtime string
		check   string
		detail  string
	}{
		{"runsc does not run", func() *fakeProbe {
			p := baseGVisor()
			p.versionErr = map[string]error{"/usr/local/bin/runsc": errors.New("exec format error")}
			return p
		}, "gvisor", "runsc", "exec format error"},
		{"firecracker version unreadable", func() *fakeProbe {
			p := baseFirecracker()
			p.versions["/usr/local/bin/firecracker"] = "hello"
			return p
		}, "firecracker", "firecracker", "hello"},
		{"runtime refuses to open", func() *fakeProbe {
			p := baseGVisor()
			p.selectErr = errors.New("runtime refused: boom")
			return p
		}, "gvisor", "runtime", "boom"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rep := Run(c.probe(), Options{DataDir: testDataDir, Runtime: c.runtime})
			if rep.Usable {
				t.Errorf("usable = true, want false")
			}
			if ch := checkByName(t, rep, c.check); ch.Status != StatusFail || !strings.Contains(ch.Detail, c.detail) || ch.Fix == "" {
				t.Errorf("%s = %+v, want fail mentioning %q with a fix", c.check, ch, c.detail)
			}
			if ch := checkByName(t, rep, "runtime"); ch.Status != StatusFail {
				t.Errorf("runtime = %+v, want fail", ch)
			}
		})
	}
}

// Only one limit needs it, which few servers have.
func TestNoCPUPressureIsOnlyAWarning(t *testing.T) {
	p := baseGVisor()
	if c := checkByName(t, Run(p, Options{DataDir: testDataDir, Runtime: "gvisor"}), "cpu-pressure"); c.Status != StatusOK {
		t.Errorf("%+v", c)
	}
	p.pressure = os.ErrNotExist
	rep := Run(p, Options{DataDir: testDataDir, Runtime: "gvisor"})
	if c := checkByName(t, rep, "cpu-pressure"); c.Status != StatusWarn || !rep.Usable || !strings.Contains(c.Fix, "psi=1") {
		t.Errorf("usable=%v %+v", rep.Usable, c)
	}
}
