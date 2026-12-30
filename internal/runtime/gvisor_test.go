package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/Danutu89/safepit/internal/snapshot"
)

type fakeRunsc struct {
	mu    sync.Mutex
	calls [][]string
	onRun func(args ...string) error
}

func (r *fakeRunsc) run(ctx context.Context, args ...string) error {
	r.mu.Lock()
	r.calls = append(r.calls, append([]string(nil), args...))
	r.mu.Unlock()
	if r.onRun != nil {
		return r.onRun(args...)
	}
	return nil
}

func (r *fakeRunsc) take() [][]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := r.calls
	r.calls = nil
	return out
}

// startFakeAgent answers /healthz on the control socket of the container that
// a runsc command line starts; other commands are ignored.
func startFakeAgent(t *testing.T, args []string) {
	t.Helper()
	if len(args) < 5 || (args[3] != "start" && args[3] != "restore") {
		return
	}
	overlay := strings.TrimPrefix(args[2], "--overlay2=root:dir=")
	overlay, _, _ = strings.Cut(overlay, ",")
	serveFakeAgent(t, filepath.Join(filepath.Dir(overlay), "sock"))
}

func serveFakeAgent(t *testing.T, sockDir string) {
	t.Helper()
	ln, err := net.Listen("unix", filepath.Join(sockDir, gvAgentSock))
	if err != nil {
		t.Error(err)
		return
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
}

func TestGVisorLifecycle(t *testing.T) {
	ctx := context.Background()
	base := shortTempDir(t, "spgv-")
	dataDir := filepath.Join(base, "containers")
	tmplRoot := filepath.Join(base, "templates", "base", "rootfs")
	if err := os.MkdirAll(tmplRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmplRoot, "etc-marker"), []byte("rootfs"), 0o644); err != nil {
		t.Fatal(err)
	}

	restored := false
	runner := &fakeRunsc{}
	runner.onRun = func(args ...string) error {
		startFakeAgent(t, args)
		if len(args) > 4 && args[3] == "checkpoint" {
			img := argValue(args, "--image-path")
			if img == "" {
				return errors.New("no image-path in checkpoint args")
			}
			return os.WriteFile(filepath.Join(img, "state.bin"), []byte("CHECKPOINT-STATE"), 0o644)
		}
		if len(args) > 4 && args[3] == "restore" {
			state, err := os.ReadFile(filepath.Join(argValue(args, "--image-path"), "state.bin"))
			if err != nil || string(state) != "CHECKPOINT-STATE" {
				t.Errorf("restored checkpoint content: %q %v", state, err)
			}
			restored = true
		}
		return nil
	}
	g := &GVisor{
		Runsc:        "/usr/bin/runsc",
		DataDir:      dataDir,
		TemplatesDir: filepath.Join(base, "templates"),
		Run:          runner.run,
	}
	// The writable layer of each sandbox is in its own directory, never in the
	// template (root:self), and has the default disk size.
	globalsOf := func(id string) []string {
		return []string{"--network=none", "--host-uds=all",
			"--overlay2=root:dir=" + filepath.Join(dataDir, id, "overlay") + ",size=4096m"}
	}
	globals := globalsOf("sb1")

	// The node opens the egress listener before Create.
	ln, err := g.EgressListen("sb1")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	wantEgressSock := filepath.Join(dataDir, "sb1", "sock", "egress.sock")
	if got := ln.Addr().String(); got != wantEgressSock {
		t.Fatalf("egress listener at %q, want %q", got, wantEgressSock)
	}

	spec := Spec{ID: "sb1", Template: "base", VCPUs: 2, MemoryMiB: 256, Env: map[string]string{"FOO": "bar"}}
	if _, err := g.Create(ctx, spec); err != nil {
		t.Fatal(err)
	}
	dir1 := filepath.Join(dataDir, "sb1")
	bundle1 := filepath.Join(dir1, "bundle")
	wantCalls := [][]string{
		append(append([]string{}, globals...), "create", "--bundle", bundle1, "sb1"),
		append(append([]string{}, globals...), "start", "sb1"),
	}
	if got := runner.take(); !reflect.DeepEqual(got, wantCalls) {
		t.Fatalf("create calls:\n got %q\nwant %q", got, wantCalls)
	}

	// config.json: entrypoint, sockets in /run/safepit, bind mount, isolated
	// network, writable rootfs (the overlay takes the writes), resource limits.
	var cfg ociSpec
	b, err := os.ReadFile(filepath.Join(bundle1, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &cfg); err != nil {
		t.Fatal(err)
	}
	wantArgs := []string{
		"/sbin/guest-agent",
		"--control", "unix:/run/safepit/agent.sock",
		"--preview", "unix:/run/safepit/preview.sock",
		"--egress-listen", "tcp:127.0.0.1:3128",
		"--egress-upstream", "unix:/run/safepit/egress.sock",
	}
	if !reflect.DeepEqual(cfg.Process.Args, wantArgs) {
		t.Fatalf("process args = %q, want %q", cfg.Process.Args, wantArgs)
	}
	// Exactly this set: a capability added here is a right given to untrusted
	// code. In particular no SYS_ADMIN, NET_ADMIN, NET_RAW, SYS_PTRACE, MKNOD.
	wantCaps := []string{"CAP_CHOWN", "CAP_DAC_OVERRIDE", "CAP_FOWNER", "CAP_FSETID", "CAP_KILL", "CAP_SETGID", "CAP_SETUID"}
	if caps := cfg.Process.Capabilities; !reflect.DeepEqual(caps, ociCapabilities{Bounding: wantCaps, Effective: wantCaps, Permitted: wantCaps}) {
		t.Fatalf("capabilities = %+v, want %v", caps, wantCaps)
	}
	if cfg.Root.Path != tmplRoot || cfg.Root.Readonly {
		t.Fatalf("root = %+v, want path %s, writable", cfg.Root, tmplRoot)
	}
	env := map[string]string{}
	for _, kv := range cfg.Process.Env {
		k, v, _ := strings.Cut(kv, "=")
		env[k] = v
	}
	if env["FOO"] != "bar" || env["SAFEPIT_SANDBOX_ID"] != "sb1" || env["PATH"] == "" {
		t.Fatalf("env = %v", env)
	}
	var sockMount *ociMount
	for i := range cfg.Mounts {
		if cfg.Mounts[i].Destination == "/run/safepit" {
			sockMount = &cfg.Mounts[i]
		}
	}
	if sockMount == nil || sockMount.Type != "bind" || sockMount.Source != filepath.Join(dir1, "sock") {
		t.Fatalf("socket mount = %+v", sockMount)
	}
	if !reflect.DeepEqual(sockMount.Options, []string{"rbind", "rw"}) {
		t.Fatalf("socket mount options = %v", sockMount.Options)
	}
	hasProc := false
	for _, m := range cfg.Mounts {
		if m.Destination == "/proc" && m.Type == "proc" {
			hasProc = true
		}
	}
	if !hasProc {
		t.Fatalf("missing /proc mount: %+v", cfg.Mounts)
	}
	hasNet, hasPid := false, false
	for _, ns := range cfg.Linux.Namespaces {
		if ns.Type == "network" {
			hasNet = true
		}
		if ns.Type == "pid" {
			hasPid = true
		}
	}
	if !hasNet || !hasPid {
		t.Fatalf("namespaces = %+v", cfg.Linux.Namespaces)
	}
	if cfg.Linux.Resources.CPU == nil || cfg.Linux.Resources.CPU.Quota == nil ||
		*cfg.Linux.Resources.CPU.Quota != 200000 || cfg.Linux.Resources.CPU.Period == nil ||
		*cfg.Linux.Resources.CPU.Period != 100000 {
		t.Fatalf("cpu resources = %+v", cfg.Linux.Resources.CPU)
	}
	wantMem := int64((256 + 64) << 20)
	if cfg.Linux.Resources.Memory == nil || cfg.Linux.Resources.Memory.Limit == nil ||
		*cfg.Linux.Resources.Memory.Limit != wantMem {
		t.Fatalf("memory resources = %+v, want %d", cfg.Linux.Resources.Memory, wantMem)
	}

	// Dial maps vsock ports to the bind-mounted Unix sockets.
	previewSock := filepath.Join(dir1, "sock", "preview.sock")
	pln, err := net.Listen("unix", previewSock)
	if err != nil {
		t.Fatal(err)
	}
	defer pln.Close()
	go func() {
		c, err := pln.Accept()
		if err != nil {
			return
		}
		c.Write([]byte("pong"))
		c.Close()
	}()
	agent, err := g.Dial(ctx, "sb1", 10000)
	if err != nil {
		t.Fatal(err)
	}
	if !healthy(agent) {
		t.Fatal("dial 10000 did not reach the agent")
	}
	conn, err := g.Dial(ctx, "sb1", 10002)
	if err != nil {
		t.Fatal(err)
	}
	pong := make([]byte, 4)
	if _, err := io.ReadFull(conn, pong); err != nil || string(pong) != "pong" {
		t.Fatalf("dial 10002: %q %v", pong, err)
	}
	conn.Close()
	if _, err := g.Dial(ctx, "sb1", 10001); err == nil {
		t.Fatal("port 10001 is not a guest-dialled port")
	}

	// Pause / resume.
	if err := g.Pause(ctx, "sb1"); err != nil {
		t.Fatal(err)
	}
	if err := g.Resume(ctx, "sb1"); err != nil {
		t.Fatal(err)
	}
	wantCalls = [][]string{
		append(append([]string{}, globals...), "pause", "sb1"),
		append(append([]string{}, globals...), "resume", "sb1"),
	}
	if got := runner.take(); !reflect.DeepEqual(got, wantCalls) {
		t.Fatalf("pause/resume calls:\n got %q\nwant %q", got, wantCalls)
	}

	// Snapshot = checkpoint to a fresh dir + tar into the store.
	snaps, err := snapshot.NewDisk(filepath.Join(base, "snaps"))
	if err != nil {
		t.Fatal(err)
	}
	m, err := g.Snapshot(ctx, "sb1", snaps, "snap/1/")
	if err != nil {
		t.Fatal(err)
	}
	got := runner.take()
	if len(got) != 3 || got[0][3] != "pause" || got[2][3] != "resume" {
		t.Fatalf("snapshot calls = %q", got)
	}
	got = got[1:2]
	if len(got[0]) != 8 || !reflect.DeepEqual(got[0][:3], globals) ||
		!reflect.DeepEqual(got[0][3:6], []string{"checkpoint", "--leave-running", "--image-path"}) ||
		got[0][7] != "sb1" {
		t.Fatalf("checkpoint argv = %q", got[0])
	}
	ckptDir := got[0][6]
	if made := filepath.Dir(ckptDir); filepath.Dir(made) != dir1 || !strings.HasPrefix(filepath.Base(made), "checkpoint-") {
		t.Fatalf("checkpoint image path = %q", ckptDir)
	}
	if m.Runtime != "gvisor" || m.Template != "base" || m.Parts["checkpoint.tar"] != "snap/1/checkpoint.tar" {
		t.Fatalf("manifest = %+v", m)
	}
	rc, err := snaps.Get(ctx, "snap/1/checkpoint.tar")
	if err != nil {
		t.Fatal(err)
	}
	extracted := filepath.Join(base, "check-extract")
	if err := readTar(rc, extracted); err != nil {
		t.Fatal(err)
	}
	rc.Close()
	state, err := os.ReadFile(filepath.Join(extracted, "state.bin"))
	if err != nil || string(state) != "CHECKPOINT-STATE" {
		t.Fatalf("checkpoint tar content: %q %v", state, err)
	}

	// Restore untars the checkpoint under the new id and runs restore with
	// the new bundle.
	sb2Spec := Spec{ID: "sb2", Template: "base", VCPUs: 1, MemoryMiB: 128}
	if _, err := g.Restore(ctx, sb2Spec, snaps, m); err != nil {
		t.Fatal(err)
	}
	dir2 := filepath.Join(dataDir, "sb2")
	ckpt2 := filepath.Join(dir2, "checkpoint")
	bundle2 := filepath.Join(dir2, "bundle")
	wantRestore := append(globalsOf("sb2"), "restore", "--detach",
		"--image-path", ckpt2, "--bundle", bundle2, "sb2")
	if got := runner.take(); len(got) != 1 || !reflect.DeepEqual(got[0], wantRestore) {
		t.Fatalf("restore calls:\n got %q\nwant [%q]", got, wantRestore)
	}
	if !restored {
		t.Fatal("the checkpoint was not looked at")
	}
	// It holds the whole memory of the source: it goes away once it is loaded.
	if _, err := os.Stat(ckpt2); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the extracted checkpoint was left behind: %v", err)
	}
	if _, err := os.Stat(filepath.Join(bundle2, "config.json")); err != nil {
		t.Fatalf("restored bundle config: %v", err)
	}
	bad := *m
	bad.Runtime = "firecracker"
	if _, err := g.Restore(ctx, Spec{ID: "sb3"}, snaps, &bad); err == nil {
		t.Fatal("restore of a foreign runtime snapshot must fail")
	}

	// Destroy: kill + delete --force + remove dir; Close destroys the rest.
	if err := g.Destroy(ctx, "sb1"); err != nil {
		t.Fatal(err)
	}
	wantCalls = [][]string{
		append(append([]string{}, globals...), "kill", "--all", "sb1", "SIGKILL"),
		append(append([]string{}, globals...), "delete", "--force", "sb1"),
	}
	if got := runner.take(); !reflect.DeepEqual(got, wantCalls) {
		t.Fatalf("destroy calls:\n got %q\nwant %q", got, wantCalls)
	}
	if _, err := os.Stat(dir1); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("sb1 dir left behind: %v", err)
	}
	if err := g.Destroy(ctx, "sb1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second destroy = %v, want ErrNotFound", err)
	}
	if err := g.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir2); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("sb2 dir left behind: %v", err)
	}
}

// What is over the memory limit must not go to swap, where the host can say so.
func TestGVisorLimitsSwap(t *testing.T) {
	const v2, v1 = "sys/fs/cgroup/cgroup.controllers", "sys/fs/cgroup/memory/memory.memsw.limit_in_bytes"
	for _, tc := range []struct {
		name  string
		files []string
		want  bool
	}{
		{"cgroup v2", []string{v2, "proc/swaps"}, true},
		{"cgroup v2, kernel without swap", []string{v2}, false},
		{"cgroup v1", []string{v1}, true},
		{"cgroup v1 without swap accounting", []string{"proc/swaps"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := &GVisor{TemplatesDir: "/templates", hostRoot: t.TempDir()}
			for _, f := range tc.files {
				p := filepath.Join(g.hostRoot, f)
				if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(p, nil, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			m := g.bundleSpec(Spec{ID: "sb0", MemoryMiB: 256}, "/data/sb0/sock").Linux.Resources.Memory
			if got := m.Swap != nil && *m.Swap == *m.Limit; got != tc.want {
				t.Fatalf("swap limited = %v (%v), want %v", got, m.Swap, tc.want)
			}
		})
	}
}

func TestGVisorDefaultResources(t *testing.T) {
	g := &GVisor{TemplatesDir: "/templates"}
	cfg := g.bundleSpec(Spec{ID: "sb0"}, "/data/sb0/sock")
	if cfg.Linux.Resources.CPU == nil || cfg.Linux.Resources.CPU.Quota == nil ||
		*cfg.Linux.Resources.CPU.Quota != 100000 || cfg.Linux.Resources.CPU.Period == nil ||
		*cfg.Linux.Resources.CPU.Period != 100000 {
		t.Fatalf("default cpu = %+v", cfg.Linux.Resources.CPU)
	}
	wantMem := int64((512 + 64) << 20)
	if cfg.Linux.Resources.Memory == nil || cfg.Linux.Resources.Memory.Limit == nil ||
		*cfg.Linux.Resources.Memory.Limit != wantMem {
		t.Fatalf("default memory = %+v, want %d", cfg.Linux.Resources.Memory, wantMem)
	}
}

// The guest can write in the socket directory: the host must not follow a
// symlink left there to another socket.
func TestGVisorDialRefusesSymlink(t *testing.T) {
	base := shortTempDir(t, "spgv-")
	g := &GVisor{DataDir: base, Run: func(context.Context, ...string) error { return nil }}
	in := g.newInst(Spec{ID: "sb1"})
	g.register(in)
	if err := os.MkdirAll(in.sockDir, 0o755); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(base, "other.sock")
	ln, err := net.Listen("unix", other)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	for port, name := range map[uint32]string{10000: gvAgentSock, 10002: gvPreviewSock} {
		if err := os.Symlink(other, filepath.Join(in.sockDir, name)); err != nil {
			t.Fatal(err)
		}
		if c, err := g.Dial(t.Context(), "sb1", port); err == nil {
			c.Close()
			t.Errorf("port %d: the symlink was followed", port)
		}
	}
}

func TestGVisorDiskQuota(t *testing.T) {
	in := (&GVisor{DataDir: "/data"}).newInst(Spec{ID: "sb0", DiskMiB: 700})
	want := "--overlay2=root:dir=/data/sb0/overlay,size=700m"
	if got := in.args("create"); got[2] != want {
		t.Fatalf("overlay flag = %q, want %q", got[2], want)
	}
}

func argValue(args []string, name string) string {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == name {
			return args[i+1]
		}
	}
	return ""
}

// The mounts of the others stay as they were: a checkpoint is restored only
// with those it was made with.
func TestGVisorAgentAuthMount(t *testing.T) {
	g := &GVisor{TemplatesDir: "/templates"}
	plain := g.bundleSpec(Spec{ID: "sb0"}, "/s").Mounts
	with := g.bundleSpec(Spec{ID: "sb0", AgentAuth: true}, "/s").Mounts
	if len(plain) != 2 || len(with) != 3 || !reflect.DeepEqual(with[:2], plain) {
		t.Fatalf("mounts: %+v, with agent sessions %+v", plain, with)
	}
	m := with[2]
	if m.Type != "tmpfs" || m.Destination != "/run/safepit-auth" || !slices.Contains(m.Options, "mode=0700") || !slices.Contains(m.Options, "nosuid") {
		t.Errorf("mount: %+v", m)
	}
}
