package runtime

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	goruntime "runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/Danutu89/safepit/internal/guest"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/snapshot"
)

const (
	fakeVMState = "VMSTATE-BYTES"
	fakeMem     = "MEMORY-BYTES"
	// Of a VM with 512 MiB.
	fakeMemMap = `[{"base_host_virt_addr":65536,"size":268435456,"offset":0,"page_size":4096},{"base_host_virt_addr":805306368,"size":268435456,"offset":268435456,"page_size":4096}]`
)

type apiCall struct {
	Method string
	Path   string
	Body   string
}

type fakeVMMCtl struct {
	mu    sync.Mutex
	calls []apiCall
	vmms  []*fakeVMM
	guest http.Handler
	// newGuest, when set, makes the guest of each VMM.
	newGuest func(*fakeVMM) http.Handler
	// refuse, when set, picks the API calls that fail, by path.
	refuse  func(path string) bool
	refusal string // what they answer, or a default
	onLoad  func() // during every /snapshot/load
	// front, when set, sees the API calls before the VMM.
	front   func(http.Handler) http.Handler
	lastPID int
	// oldDrives: the VMs say that their disks have no thread of their own.
	oldDrives bool
	// memMap is where they say that their memory is, instead of fakeMemMap.
	memMap string
}

func (c *fakeVMMCtl) start(ctx context.Context, apiSock, dir string, args []string) (Process, error) {
	if err := os.MkdirAll(filepath.Dir(apiSock), 0o755); err != nil {
		return nil, err
	}
	_ = os.Remove(apiSock)
	ln, err := net.Listen("unix", apiSock)
	if err != nil {
		return nil, err
	}
	v := &fakeVMM{ctl: c, apiSock: apiSock, dir: dir, args: append([]string(nil), args...), apiLn: ln}
	var api http.Handler = http.HandlerFunc(v.handleAPI)
	if c.front != nil {
		api = c.front(api)
	}
	v.srv = &http.Server{Handler: api, ConnState: func(c net.Conn, s http.ConnState) {
		if s == http.StateClosed {
			v.apiPeers.Delete(c)
		}
	}, ConnContext: func(ctx context.Context, c net.Conn) context.Context {
		v.apiConns.Add(1)
		return context.WithValue(ctx, apiConnKey{}, c)
	}}
	go v.srv.Serve(ln)
	c.mu.Lock()
	c.lastPID++
	v.pidNum = 4000 + c.lastPID
	c.vmms = append(c.vmms, v)
	c.mu.Unlock()
	return v, nil
}

func (c *fakeVMMCtl) takeCalls() []apiCall {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := append([]apiCall(nil), c.calls...)
	c.calls = nil
	return out
}

func (c *fakeVMMCtl) vmmsCopy() []*fakeVMM {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]*fakeVMM(nil), c.vmms...)
}

type apiConnKey struct{}

// peers is how many connections with calls are open.
func (v *fakeVMM) peers() (n int) {
	v.apiPeers.Range(func(any, any) bool { n++; return true })
	return n
}

type fakeVMM struct {
	ctl       *fakeVMMCtl
	apiSock   string
	dir       string
	args      []string
	apiLn     net.Listener
	apiConns  atomic.Int32 // connections to it, with those that only looked if it is there
	apiPeers  sync.Map     // open ones that a call came on
	srv       *http.Server
	vsockPath string
	locked    bool // it runs a template, or a copy of one
	mux       *fakeMuxer
	mu        sync.Mutex
	dead      bool
	paused    bool
	pidNum    int // what /proc would say, see fakeProcs
}

func (v *fakeVMM) pid() int           { return v.pidNum }
func (v *fakeVMM) consoleIno() uint64 { return uint64(7000 + v.pidNum) }
func (v *fakeVMM) isDead() bool       { v.mu.Lock(); defer v.mu.Unlock(); return v.dead }

// hostPath resolves a VMM path the way Firecracker does: relative paths are
// relative to the VMM's working directory, and a jailed one has its chroot for /.
func (v *fakeVMM) hostPath(p string) string {
	if p != "" && slices.Contains(v.args, "--chroot-base-dir") {
		return filepath.Join(filepath.Dir(v.apiSock), p)
	}
	if p == "" || filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(v.dir, p)
}

func (v *fakeVMM) handleAPI(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	v.apiPeers.Store(r.Context().Value(apiConnKey{}), true)
	v.ctl.mu.Lock()
	v.ctl.calls = append(v.ctl.calls, apiCall{Method: r.Method, Path: r.URL.Path, Body: string(b)})
	v.ctl.mu.Unlock()
	var body map[string]any
	if len(b) > 0 {
		_ = json.Unmarshal(b, &body)
	}
	if v.ctl.refuse != nil && v.ctl.refuse(r.URL.Path) {
		http.Error(w, cmp.Or(v.ctl.refusal, `{"fault_message":"refused by the test"}`), http.StatusBadRequest)
		return
	}
	switch {
	case r.Method == "GET" && r.URL.Path == "/":
		v.mu.Lock()
		state := "Running"
		if v.paused {
			state = "Paused"
		}
		v.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"id":"x","state":%q,"vmm_version":"1.15.0","app_name":"Firecracker"}`, state)
		return
	case r.Method == "GET" && r.URL.Path == "/vm/config":
		queues := `,"num_queues":1`
		if v.ctl.oldDrives {
			queues = ""
		}
		fmt.Fprintf(w, `{"drives":[{"drive_id":"rootfs","path_on_host":"rootfs.ext4"%s}],"machine-config":{}}`, queues)
		return
	case r.Method == "PATCH" && r.URL.Path == "/vm":
		v.mu.Lock()
		v.paused = body["state"] == "Paused"
		v.mu.Unlock()
	case r.Method == "PUT" && r.URL.Path == "/boot-source":
		args, _ := body["boot_args"].(string)
		v.mu.Lock()
		v.locked = strings.Contains(args, "safepit.template=1")
		v.mu.Unlock()
	case r.Method == "PUT" && r.URL.Path == "/vsock":
		uds, _ := body["uds_path"].(string)
		v.mu.Lock()
		v.vsockPath = uds
		v.mu.Unlock()
	case r.Method == "PUT" && r.URL.Path == "/actions":
		if body["action_type"] == "InstanceStart" {
			v.mu.Lock()
			uds := v.vsockPath
			v.mu.Unlock()
			v.startMuxer(uds)
		}
	case r.Method == "PUT" && r.URL.Path == "/snapshot/load":
		if v.ctl.onLoad != nil {
			v.ctl.onLoad()
		}
		v.mu.Lock()
		v.locked = true // for newGuest: the tests that use it restore only templates
		v.mu.Unlock()
		if ov, ok := body["vsock_override"].(map[string]any); ok {
			if uds, ok := ov["uds_path"].(string); ok {
				v.mu.Lock()
				v.vsockPath = uds
				v.mu.Unlock()
				v.startMuxer(uds)
			}
		}
	case r.Method == "PUT" && r.URL.Path == "/snapshot/create":
		sp, _ := body["snapshot_path"].(string)
		mp, _ := body["mem_file_path"].(string)
		_ = os.WriteFile(v.hostPath(sp), []byte(fakeVMState), 0o644)
		if mapPath, ok := body["mem_map_path"].(string); ok {
			_ = os.WriteFile(v.hostPath(mapPath), []byte(cmp.Or(v.ctl.memMap, fakeMemMap)), 0o644)
		} else {
			_ = os.WriteFile(v.hostPath(mp), []byte(fakeMem), 0o644)
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

func (v *fakeVMM) startMuxer(uds string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.mux != nil || uds == "" || v.dead { // a request may outlive Kill, not a VMM
		return
	}
	guest := v.ctl.guest
	if v.ctl.newGuest != nil {
		guest = v.ctl.newGuest(v)
	}
	v.mux = startFakeMuxer(v.ctl, v.hostPath(uds), guest)
}

func (v *fakeVMM) Kill() error {
	v.mu.Lock()
	if v.dead {
		v.mu.Unlock()
		return nil
	}
	v.dead = true
	m := v.mux
	v.mu.Unlock()
	v.srv.Close()
	v.apiLn.Close()
	if m != nil {
		m.Close()
	}
	return nil
}

func (v *fakeVMM) Wait() error { return nil }

type fakeMuxer struct {
	ln        net.Listener
	handler   http.Handler
	mu        sync.Mutex
	conns     []net.Conn
	listeners []*oneConnListener
	servers   []*http.Server
	closed    chan struct{}
	closeOnce sync.Once
	wg        sync.WaitGroup
}

func startFakeMuxer(ctl *fakeVMMCtl, uds string, handler http.Handler) *fakeMuxer {
	_ = os.Remove(uds)
	ln, err := net.Listen("unix", uds)
	if err != nil {
		panic(fmt.Sprintf("fake muxer listen %s: %v", uds, err))
	}
	m := &fakeMuxer{ln: ln, handler: handler, closed: make(chan struct{})}
	go m.serve()
	return m
}

func (m *fakeMuxer) serve() {
	for {
		c, err := m.ln.Accept()
		if err != nil {
			return
		}
		m.wg.Add(1)
		go m.handle(c)
	}
}

func (m *fakeMuxer) handle(raw net.Conn) {
	defer m.wg.Done()
	defer raw.Close()
	br := bufio.NewReader(raw)
	line, err := br.ReadString('\n')
	if err != nil {
		return
	}
	var port uint32
	if _, err := fmt.Sscanf(strings.TrimSpace(line), "CONNECT %d", &port); err != nil || port != proto.VsockControlPort {
		_, _ = raw.Write([]byte("NO\n"))
		return
	}
	if _, err := raw.Write([]byte("OK 1073741824\n")); err != nil {
		return
	}
	conn := &muxConn{Conn: raw, r: br}
	ol := newOneConnListener(conn)
	hs := &http.Server{Handler: m.handler}
	m.mu.Lock()
	select {
	case <-m.closed:
		m.mu.Unlock()
		return
	default:
	}
	m.conns = append(m.conns, raw)
	m.listeners = append(m.listeners, ol)
	m.servers = append(m.servers, hs)
	m.mu.Unlock()
	go hs.Serve(ol)
	<-m.closed
}

func (m *fakeMuxer) Close() {
	m.closeOnce.Do(func() {
		close(m.closed)
		m.ln.Close()
		m.mu.Lock()
		conns := append([]net.Conn(nil), m.conns...)
		ols := append([]*oneConnListener(nil), m.listeners...)
		servers := append([]*http.Server(nil), m.servers...)
		m.mu.Unlock()
		for _, ol := range ols {
			ol.Close()
		}
		for _, c := range conns {
			c.Close()
		}
		for _, hs := range servers {
			hs.Close()
		}
	})
	m.wg.Wait()
}

type muxConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *muxConn) Read(p []byte) (int, error) { return c.r.Read(p) }

type oneConnListener struct {
	mu        sync.Mutex
	conn      net.Conn
	done      chan struct{}
	closeOnce sync.Once
}

func newOneConnListener(c net.Conn) *oneConnListener {
	return &oneConnListener{conn: c, done: make(chan struct{})}
}

func (l *oneConnListener) Accept() (net.Conn, error) {
	l.mu.Lock()
	c := l.conn
	l.conn = nil
	l.mu.Unlock()
	if c != nil {
		return c, nil
	}
	<-l.done
	return nil, net.ErrClosed
}

func (l *oneConnListener) Close() error {
	l.closeOnce.Do(func() { close(l.done) })
	return nil
}

func (l *oneConnListener) Addr() net.Addr { return dummyAddr{} }

type dummyAddr struct{}

func (dummyAddr) Network() string { return "unix" }
func (dummyAddr) String() string  { return "fake" }

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func assertJSON(t *testing.T, got, want string) {
	t.Helper()
	var g, w any
	if err := json.Unmarshal([]byte(got), &g); err != nil {
		t.Fatalf("bad json %q: %v", got, err)
	}
	if err := json.Unmarshal([]byte(want), &w); err != nil {
		t.Fatalf("bad want json %q: %v", want, err)
	}
	if !reflect.DeepEqual(g, w) {
		t.Fatalf("body = %s, want %s", got, want)
	}
}

type wantCall struct {
	method, path string
	body         any
}

func assertCalls(t *testing.T, got []apiCall, want []wantCall) {
	t.Helper()
	if len(got) != len(want) {
		var lines []string
		for _, c := range got {
			lines = append(lines, c.Method+" "+c.Path+" "+c.Body)
		}
		t.Fatalf("got %d API calls, want %d:\n%s", len(got), len(want), strings.Join(lines, "\n"))
	}
	for i, w := range want {
		g := got[i]
		if g.Method != w.method || g.Path != w.path {
			t.Fatalf("call %d = %s %s, want %s %s", i, g.Method, g.Path, w.method, w.path)
		}
		if w.body != nil {
			assertJSON(t, g.Body, mustJSON(t, w.body))
		}
	}
}

// The path of a Unix socket has at most 103 bytes on macOS and 107 on Linux.
const maxSocketPath = 103

// longestSocket is the longest path of a socket that a test makes in a
// shortTempDir: a ready VM with the jailer.
const longestSocket = "/vms/firecracker/ready-0123456789abcdef/root/v.sock_10001"

// shortTempDir is a directory with room for the sockets of any VM. That is not
// always in $TMPDIR: on macOS it alone takes about 50 bytes.
func shortTempDir(t *testing.T, prefix string) string {
	t.Helper()
	parent := os.TempDir()
	const random = 10 // the most digits that MkdirTemp adds
	if len(filepath.Join(parent, prefix))+random+len(longestSocket) > maxSocketPath {
		parent = "/tmp"
	}
	d, err := os.MkdirTemp(parent, prefix)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(d) })
	return d
}

// However long $TMPDIR is, the sockets of every VM fit, by the shorter limit of
// macOS too.
func TestShortTempDirHasRoomForSockets(t *testing.T) {
	long := filepath.Join(t.TempDir(), strings.Repeat("d", maxSocketPath))
	if err := os.Mkdir(long, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", long)
	jailed, _, _ := jailedFake(t)
	plain, _ := fakeFirecracker(t)
	for _, f := range []*Firecracker{jailed, plain} {
		for _, vm := range []string{"ready-0123456789abcdef", "template-0123456789ab"} {
			l := f.layoutOf(vm)
			if err := os.MkdirAll(l.dir, 0o755); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"api.sock", "v.sock_10001"} {
				path := l.hostPath(name)
				if len(path) > maxSocketPath {
					t.Errorf("%s has %d bytes, more than %d", path, len(path), maxSocketPath)
				}
				if in := strings.TrimPrefix(path, filepath.Dir(f.DataDir)); len(in) > len(longestSocket) {
					t.Errorf("%s is longer than longestSocket", in)
				}
				ln, err := net.Listen("unix", path)
				if err != nil {
					t.Error(err)
					continue
				}
				ln.Close()
			}
		}
	}
}

func TestFirecrackerLifecycle(t *testing.T) {
	ctx := context.Background()
	base := shortTempDir(t, "spfc-")
	dataDir := filepath.Join(base, "vms")
	kernel := filepath.Join(base, "vmlinux")
	if err := os.WriteFile(kernel, []byte("KERNEL"), 0o644); err != nil {
		t.Fatal(err)
	}
	tmplDir := filepath.Join(base, "templates", "base")
	if err := os.MkdirAll(tmplDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmplDir, "rootfs.ext4"), []byte("ROOTFS-BASE"), 0o644); err != nil {
		t.Fatal(err)
	}

	guestRoot := filepath.Join(base, "guestroot")
	if err := os.MkdirAll(guestRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	gsrv, err := guest.New(guest.Config{Root: guestRoot, StateDir: filepath.Join(base, "gueststate")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { gsrv.Close() })

	ctl := &fakeVMMCtl{guest: gsrv.ControlHandler()}
	fc := &Firecracker{
		Binary:             "/usr/bin/firecracker",
		KernelPath:         kernel,
		TemplatesDir:       filepath.Join(base, "templates"),
		DataDir:            dataDir,
		CPUTemplate:        "T2",
		FirecrackerVersion: "Firecracker v1.16.0",
		StartVMM:           ctl.start,
	}

	sb1Dir := filepath.Join(dataDir, "sb1")
	rootfs1 := filepath.Join(sb1Dir, "rootfs.ext4")
	spec := Spec{ID: "sb1", Template: "", VCPUs: 2, MemoryMiB: 512, DiskMiB: 2}
	inst, err := fc.Create(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	if inst.ID != "sb1" || inst.Runtime != "firecracker" {
		t.Fatalf("instance %+v", inst)
	}
	wantBoot := "console=ttyS0 quiet reboot=k panic=1 init=/sbin/guest-agent safepit.hostname=sb1 safepit.resize=1"
	if goruntime.GOARCH == "amd64" {
		wantBoot += " pci=off i8042.noaux i8042.nomux i8042.dumbkbd swiotlb=noforce"
	}
	assertCalls(t, ctl.takeCalls(), []wantCall{
		{"PUT", "/machine-config", fcMachineConfig{VCPUCount: 2, MemSizeMiB: 512, CPUTemplate: "T2"}},
		{"PUT", "/boot-source", fcBootSource{KernelImagePath: kernel, BootArgs: wantBoot}},
		{"PUT", "/drives/rootfs", fcDrive{DriveID: "rootfs", PathOnHost: "rootfs.ext4", IsRootDevice: true, IsReadOnly: false}},
		{"PUT", "/vsock", fcVsock{GuestCID: 3, UDSPath: filepath.Join(sb1Dir, "v.sock")}},
		{"PUT", "/actions", fcAction{ActionType: "InstanceStart"}},
	})
	vmms := ctl.vmmsCopy()
	if len(vmms) != 1 {
		t.Fatalf("started %d VMMs, want 1", len(vmms))
	}
	if want := []string{"--api-sock", filepath.Join(sb1Dir, "api.sock")}; !reflect.DeepEqual(vmms[0].args, want) {
		t.Fatalf("VMM args = %v, want %v", vmms[0].args, want)
	}
	if vmms[0].dir != sb1Dir {
		t.Fatalf("VMM working dir = %q, want %q", vmms[0].dir, sb1Dir)
	}
	st, err := os.Stat(rootfs1)
	if err != nil {
		t.Fatal(err)
	}
	if st.Size() != 2<<20 {
		t.Fatalf("rootfs size = %d, want %d", st.Size(), 2<<20)
	}
	head, _ := os.ReadFile(rootfs1)
	if !strings.HasPrefix(string(head), "ROOTFS-BASE") {
		t.Fatalf("rootfs content prefix %q", head[:12])
	}
	res, err := client(fc, "sb1").Exec(ctx, proto.ExecRequest{Shell: "echo hi"})
	if err != nil || res.Stdout != "hi\n" {
		t.Fatalf("exec over vsock: %+v %v", res, err)
	}

	// Pause / Resume are PATCH /vm.
	if err := fc.Pause(ctx, "sb1"); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, ctl.takeCalls(), []wantCall{{"PATCH", "/vm", fcVMState{State: "Paused"}}})
	if err := fc.Resume(ctx, "sb1"); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, ctl.takeCalls(), []wantCall{{"PATCH", "/vm", fcVMState{State: "Resumed"}}})

	// Snapshot pauses, creates Full snapshot, uploads parts, resumes.
	snaps, err := snapshot.NewDisk(filepath.Join(base, "snaps"))
	if err != nil {
		t.Fatal(err)
	}
	m, err := fc.Snapshot(ctx, "sb1", snaps, "snap/1/")
	if err != nil {
		t.Fatal(err)
	}
	assertCalls(t, ctl.takeCalls(), []wantCall{
		{"PATCH", "/vm", fcVMState{State: "Paused"}},
		{"PUT", "/snapshot/create", fcSnapshotCreate{
			SnapshotType: "Full",
			SnapshotPath: "snap.state",
			MemFilePath:  "snap.mem",
		}},
		{"PATCH", "/vm", fcVMState{State: "Resumed"}},
	})
	if m.Runtime != "firecracker" || m.CPUTemplate != "T2" || m.FirecrackerVersion != "Firecracker v1.16.0" ||
		m.VCPUs != 2 || m.MemoryMiB != 512 || m.Template != "base" {
		t.Fatalf("manifest %+v", m)
	}
	if m.Parts["mem"] != "snap/1/mem" || m.Parts["vmstate"] != "snap/1/vmstate" || m.Parts["rootfs"] != "snap/1/rootfs" {
		t.Fatalf("manifest parts %+v", m.Parts)
	}
	readStore := func(key string) string {
		rc, err := snaps.Get(ctx, key)
		if err != nil {
			t.Fatalf("store %s: %v", key, err)
		}
		defer rc.Close()
		b, _ := io.ReadAll(rc)
		return string(b)
	}
	if got := readStore("snap/1/mem"); got != fakeMem {
		t.Fatalf("mem part %q", got)
	}
	if got := readStore("snap/1/vmstate"); got != fakeVMState {
		t.Fatalf("vmstate part %q", got)
	}
	if got := readStore("snap/1/rootfs"); len(got) != 2<<20 || !strings.HasPrefix(got, "ROOTFS-BASE") {
		t.Fatalf("rootfs part len=%d", len(got))
	}
	man, err := snapshot.GetManifest(ctx, snaps, "snap/1/")
	if err != nil || man.Runtime != "firecracker" || man.CPUTemplate != "T2" {
		t.Fatalf("stored manifest %+v %v", man, err)
	}
	if _, err := os.Stat(filepath.Join(sb1Dir, "snap.state")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("snap.state left behind: %v", err)
	}

	// Restore under a new id, from the local disk store (LocalPather): memory
	// and vmstate are the store's files, linked, rootfs is copied,
	// vsock_override points to the new sandbox's socket.
	sb2Dir := filepath.Join(dataDir, "sb2")
	memPath, _ := snaps.LocalPath("snap/1/mem")
	statePath, _ := snaps.LocalPath("snap/1/vmstate")
	if _, err := fc.Restore(ctx, Spec{ID: "sb2", VCPUs: 2, MemoryMiB: 512, DiskMiB: 2}, snaps, m); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, ctl.takeCalls(), []wantCall{
		{"PUT", "/snapshot/load", fcSnapshotLoad{
			SnapshotPath:  "snap.state",
			MemBackend:    fcMemBackend{BackendType: "File", BackendPath: "snap.mem"},
			ResumeVM:      true,
			VsockOverride: &fcVsock{UDSPath: filepath.Join(sb2Dir, "v.sock")},
		}},
	})
	for name, blob := range map[string]string{"snap.mem": memPath, "snap.state": statePath} {
		a, err := os.Stat(filepath.Join(sb2Dir, name))
		if err != nil {
			t.Fatal(err)
		}
		if b, err := os.Stat(blob); err != nil || !os.SameFile(a, b) {
			t.Errorf("%s is not the store's file (%v)", name, err)
		}
	}
	vmms = ctl.vmmsCopy()
	if len(vmms) != 2 {
		t.Fatalf("started %d VMMs after restore, want 2", len(vmms))
	}
	if want := []string{"--api-sock", filepath.Join(sb2Dir, "api.sock")}; !reflect.DeepEqual(vmms[1].args, want) {
		t.Fatalf("restored VMM args = %v, want %v", vmms[1].args, want)
	}
	if vmms[1].dir != sb2Dir {
		t.Fatalf("restored VMM working dir = %q, want %q", vmms[1].dir, sb2Dir)
	}
	fi, err := os.Stat(filepath.Join(sb2Dir, "rootfs.ext4"))
	if err != nil || fi.Size() != 2<<20 {
		t.Fatalf("restored rootfs stat %v %v", fi, err)
	}
	res, err = client(fc, "sb2").Exec(ctx, proto.ExecRequest{Shell: "echo restored"})
	if err != nil || res.Stdout != "restored\n" {
		t.Fatalf("restored exec: %+v %v", res, err)
	}

	// A manifest from a different cpu_template is refused.
	bad := *m
	bad.CPUTemplate = "T3S"
	nBefore := len(ctl.vmmsCopy())
	if _, err := fc.Restore(ctx, Spec{ID: "sb3"}, snaps, &bad); err == nil || !strings.Contains(err.Error(), "cpu_template") {
		t.Fatalf("want cpu_template refusal, got %v", err)
	}
	if len(ctl.vmmsCopy()) != nBefore {
		t.Fatal("refused restore started a VMM")
	}

	// Destroy kills the VMM and removes the sandbox dir.
	if err := fc.Destroy(ctx, "sb1"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(sb1Dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("sb1 dir left behind: %v", err)
	}
	if vmms[0].Kill() != nil { // idempotent fake
		t.Fatal("fake Kill not idempotent")
	}
	if err := fc.Destroy(ctx, "sb1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second destroy = %v, want ErrNotFound", err)
	}
	if err := fc.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(sb2Dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("sb2 dir left behind: %v", err)
	}
}

func TestFirecrackerResourceLimits(t *testing.T) {
	spec := Spec{ID: "sb1", VCPUs: 2, MemoryMiB: 512, DiskMiB: 4}
	f := &Firecracker{Binary: "/usr/bin/firecracker", Jailer: "/usr/bin/jailer", JailerChrootBase: "/srv/jailer"}
	l := f.layout("sb1")
	bin, _, args := f.vmmCommand(l, spec)
	if bin != "/usr/bin/jailer" {
		t.Fatalf("binary %q", bin)
	}
	wantCPU := "cpu.max=" + fmt.Sprintf("%d %d", 2*100000, 100000)
	wantMem := fmt.Sprintf("memory.max=%d", int64((512+64+64)<<20))
	found := map[string]bool{}
	for _, a := range args {
		if a == wantCPU {
			found["cpu"] = true
		}
		if a == wantMem {
			found["mem"] = true
		}
	}
	if !found["cpu"] || !found["mem"] {
		t.Fatalf("jailer args missing cgroup limits %q / %q: %q", wantCPU, wantMem, args)
	}
	if got := f.bootArgs(spec.ID, guestAgentPath, false); !strings.Contains(got, "safepit.resize=1") {
		t.Fatalf("boot args missing safepit.resize=1: %q", got)
	}
	if got := effectiveDiskMiB(spec); got != 4 {
		t.Fatalf("disk quota = %d, want 4", got)
	}
	// Zero values fall back to the defaults: 1 vCPU, 512 MiB RAM, 4 GiB disk.
	def := Spec{ID: "sb2"}
	if effectiveVCPUs(def) != 1 || effectiveMemoryMiB(def) != 512 || effectiveDiskMiB(def) != 4096 {
		t.Fatalf("defaults: vcpus=%d mem=%d disk=%d", effectiveVCPUs(def), effectiveMemoryMiB(def), effectiveDiskMiB(def))
	}
	if got, want := effectiveCPUQuota(def), int64(100000); got != want {
		t.Fatalf("default cpu quota %d, want %d", got, want)
	}
	if got, want := effectiveMemoryLimitBytes(def), int64((512+64)<<20); got != want {
		t.Fatalf("default memory limit %d, want %d", got, want)
	}
}

func TestFirecrackerJailerCommand(t *testing.T) {
	f := &Firecracker{
		Binary:           "/usr/bin/firecracker",
		Jailer:           "/usr/bin/jailer",
		JailerUID:        1000,
		JailerGID:        1000,
		JailerChrootBase: "/srv/jailer",
		CPUTemplate:      "T2",
	}
	spec := Spec{ID: "sb1", VCPUs: 2, MemoryMiB: 512}
	l := f.layout("sb1")
	if l.dir != "/srv/jailer/firecracker/sb1/root" || l.sandboxDir != "/srv/jailer/firecracker/sb1" {
		t.Fatalf("layout %+v", l)
	}
	if l.apiSock != "/srv/jailer/firecracker/sb1/root/api.sock" || l.apiArg != "/api.sock" || l.vsockArg != "/v.sock" {
		t.Fatalf("layout paths %+v", l)
	}
	if got := l.vmmPath("rootfs.ext4"); got != "/rootfs.ext4" {
		t.Fatalf("vmmPath = %q", got)
	}
	bin, dir, args := f.vmmCommand(l, spec)
	if bin != "/usr/bin/jailer" {
		t.Fatalf("binary = %q", bin)
	}
	if dir != "" {
		t.Fatalf("jailer VMM working dir = %q, want empty (jailer chroots)", dir)
	}
	memBytes := int64((512 + 64) << 20)
	want := []string{
		"--id", "sb1",
		"--exec-file", "/usr/bin/firecracker",
		"--uid", "1000", "--gid", "1000",
		"--chroot-base-dir", "/srv/jailer",
		"--cgroup-version", "2",
		"--cgroup", "cpu.max=200000 100000",
		"--cgroup", "cpu.weight=100",
		"--cgroup", fmt.Sprintf("memory.max=%d", memBytes+(64<<20)),
		"--cgroup", fmt.Sprintf("memory.high=%d", memBytes),
		"--", "--api-sock", "/api.sock",
	}
	if !reflect.DeepEqual(args, want) {
		t.Fatalf("jailer args:\n got %q\nwant %q", args, want)
	}
}
