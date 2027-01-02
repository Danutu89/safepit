package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	goruntime "runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Danutu89/safepit/internal/guest"
	"github.com/Danutu89/safepit/internal/oci"
	"github.com/Danutu89/safepit/internal/snapshot"
)

const (
	gvAgentBinary = "/sbin/guest-agent"
	gvSockDir     = "/run/safepit"
	gvAgentSock   = "agent.sock"
	gvPreviewSock = "preview.sock"
	gvEgressSock  = "egress.sock"
	gvAgentPath   = gvSockDir + "/" + gvAgentSock
	gvPreviewPath = gvSockDir + "/" + gvPreviewSock
	gvEgressPath  = gvSockDir + "/" + gvEgressSock
	// gvWaitDelay bounds the wait for runsc's output after it exits.
	gvWaitDelay    = 2 * time.Second
	gvPollInterval = 10 * time.Millisecond
	gvDefaultPATH  = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
)

// GVisor runs sandboxes as runsc containers on hosts without KVM (most cheap
// VPS). Each sandbox is an OCI bundle under <DataDir>/<id>:
//
//   - root: the shared template directory <TemplatesDir>/<template>/rootfs
//     under a writable overlay (--overlay2) kept in <DataDir>/<id>/overlay and
//     limited to Spec.DiskMiB, so the template itself is never written;
//   - the guest-agent is the container entrypoint. As PID 1 it only reaps
//     orphans, passes signals on and runs itself again as a child
//     (guest.RunContainerInit; not the init mode of a VM, where it also
//     prepares the system). The child serves control and preview on Unix
//     sockets in /run/safepit, bind-mounted from the host's <DataDir>/<id>/sock,
//     a small tmpfs, since the guest can write there;
//   - the guest's egress forwarder connects to /run/safepit/egress.sock (the
//     same bind mount), where the node's per-sandbox proxy listens;
//   - global flags: --network=none (no network namespace shared with the
//     host; only loopback inside), --host-uds=all (the agent must create and
//     connect Unix sockets on the bind-mounted host directory, which runsc
//     blocks by default), --overlay2 as above;
//   - snapshot: runsc checkpoint --leave-running --image-path <dir> then tar
//     the image dir into the SnapshotStore as checkpoint.tar + manifest;
//   - restore: untar the checkpoint and runsc restore --detach with a fresh
//     bundle under the new id.
type GVisor struct {
	Runsc        string
	DataDir      string
	TemplatesDir string
	BootTimeout  time.Duration // for a started container to answer; 0 is DefaultBootTimeout
	// Run runs runsc with the given arguments (global flags first, then the
	// subcommand). Tests inject a fake; nil execs Runsc.
	Run func(ctx context.Context, args ...string) error
	// noMount leaves the socket directory on the host's disk: for tests
	// without the privilege to mount.
	noMount  bool
	hostRoot string // "/", or a test's directory

	mu    sync.Mutex
	insts map[string]*gvInst
	// claimed holds every id in use, from the start of Create or Restore
	// until nothing of the sandbox is left.
	claimed map[string]bool
	lock    *os.File
	// See Successor: waits until this process owns what it opened, settled for
	// the process that takes over, retired once that one has it all.
	waits, settled, retired bool

	roomOnce sync.Once
	room     chan struct{} // see saveRoom
}

type gvInst struct {
	id      string
	spec    Spec
	dir     string
	bundle  string
	sockDir string
	overlay string // backing store of the writable layer
	// onFiles: the container was started on the files of an archive, or is a
	// checkpoint of one that was, see gvUpperNote.
	onFiles bool
	started time.Time
	saving  saveRoom
	console console
	output  chan struct{} // closed when nothing can write to console any more
	pipe    *os.File      // where console comes from
}

// NewGVisor returns the runtime if runsc is installed (Linux only).
func NewGVisor(dataDir string) (*GVisor, error) {
	if goruntime.GOOS != "linux" {
		return nil, fmt.Errorf("runtime/gvisor: needs linux, this is %s", goruntime.GOOS)
	}
	// By its real path: gvisor-bin is beside the file.
	bin, err := resolveBinary("runsc")
	if err != nil {
		return nil, fmt.Errorf("runtime/gvisor: runsc: %w", err)
	}
	return &GVisor{Runsc: bin, DataDir: dataDir}, nil
}

func (g *GVisor) Name() string { return "gvisor" }

// args returns the runsc arguments for a subcommand of this sandbox, with the
// global flags that must precede it.
func (in *gvInst) args(cmd ...string) []string {
	flags := []string{
		"--network=none", // isolated netns with only loopback; egress goes over bind-mounted UDS
		"--host-uds=all", // allow creating/connecting the agent and egress sockets in /run/safepit
		// Not root:self: that keeps the written data in a file inside the
		// template directory, which every other sandbox of the template can read.
		fmt.Sprintf("--overlay2=root:dir=%s,size=%dm", in.overlay, effectiveDiskMiB(in.spec)),
	}
	if in.onFiles {
		flags = append(flags, "--allow-rootfs-tar-annotation")
	}
	return append(flags, cmd...)
}

func (g *GVisor) run(ctx context.Context, args ...string) error {
	if g.Run != nil {
		return g.Run(ctx, args...)
	}
	cmd := exec.CommandContext(ctx, g.Runsc, args...)
	cmd.WaitDelay = gvWaitDelay
	out, err := cmd.CombinedOutput()
	if err != nil {
		return runscErr(args, err, string(out))
	}
	return nil
}

// runSandbox runs a subcommand that starts the sandbox processes (create,
// restore). They inherit runsc's stdout and stderr and keep them for the
// container's whole life, so waiting for EOF would hang until the sandbox
// dies. The output goes on to in.console, a bounded buffer: the guest's own
// writes land there too. Its end, in.output, tells Exited that they are gone.
func (g *GVisor) runSandbox(ctx context.Context, in *gvInst, args ...string) error {
	if g.Run != nil {
		return g.Run(ctx, args...)
	}
	pr, pw, err := os.Pipe()
	if err != nil {
		return fmt.Errorf("runtime/gvisor: %w", err)
	}
	cmd := exec.CommandContext(ctx, g.Runsc, args...)
	cmd.Dir = in.dir                // for gvUpperPath
	cmd.Stdout, cmd.Stderr = pw, pw // an *os.File: Run waits only for the process
	err = cmd.Run()
	pw.Close()
	drained := in.readOutput(pr)
	if err != nil {
		select {
		case <-drained:
		case <-time.After(gvWaitDelay):
		}
		return runscErr(args, err, in.console.String())
	}
	return nil
}

func runscErr(args []string, err error, out string) error {
	return fmt.Errorf("runtime/gvisor: runsc %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(out))
}

// ---- OCI spec ----

type ociSpec struct {
	OCIVersion string     `json:"ociVersion"`
	Process    ociProcess `json:"process"`
	Root       ociRoot    `json:"root"`
	Mounts     []ociMount `json:"mounts"`
	Linux      ociLinux   `json:"linux"`

	Annotations map[string]string `json:"annotations,omitempty"`
}

type ociProcess struct {
	Terminal bool     `json:"terminal"`
	User     ociUser  `json:"user"`
	Args     []string `json:"args"`
	Env      []string `json:"env"`
	Cwd      string   `json:"cwd"`

	Capabilities ociCapabilities `json:"capabilities"`
}

// gvCapabilities are the rights of root in a sandbox: what apt and dpkg need to
// install files of any owner and mode, and what su and useradd need, measured
// on a real runsc by leaving them out one by one (without FSETID the setgid
// bits of the installed files are lost silently, without any other the install
// fails). KILL lets the agent, which is root in there, end what an exec
// started as another user (su, a postinst); a signal reaches only the
// processes of the same sandbox, the only ones it has numbers for. They all act
// on the sandbox's own files, users and processes: the sentry enforces them,
// the host never sees them.
//
// SETFCAP is left out on purpose: with it ping is installed with a file
// capability that this set doesn't have, and then can't even start.
// noNewPrivileges isn't set either: a setuid program can't get past the
// bounding set (and runsc ignores the setuid bit without --allow-suid).
var gvCapabilities = []string{
	"CAP_CHOWN",
	"CAP_DAC_OVERRIDE",
	"CAP_FOWNER",
	"CAP_FSETID",
	"CAP_KILL",
	"CAP_SETGID",
	"CAP_SETUID",
}

// ociCapabilities leaves out the inheritable and ambient sets: a program root
// starts gets the bounding set anyway, one another user starts gets nothing.
type ociCapabilities struct {
	Bounding  []string `json:"bounding"`
	Effective []string `json:"effective"`
	Permitted []string `json:"permitted"`
}

type ociUser struct {
	UID uint32 `json:"uid"`
	GID uint32 `json:"gid"`
}

type ociRoot struct {
	Path     string `json:"path"`
	Readonly bool   `json:"readonly"`
}

type ociMount struct {
	Destination string   `json:"destination"`
	Type        string   `json:"type"`
	Source      string   `json:"source"`
	Options     []string `json:"options,omitempty"`
}

type ociLinux struct {
	Namespaces []ociNamespace `json:"namespaces"`
	Resources  ociResources   `json:"resources"`
}

type ociNamespace struct {
	Type string `json:"type"`
}

type ociResources struct {
	Memory *ociMemory `json:"memory,omitempty"`
	CPU    *ociCPU    `json:"cpu,omitempty"`
}

type ociMemory struct {
	Limit *int64 `json:"limit,omitempty"`
	Swap  *int64 `json:"swap,omitempty"` // memory and swap together
}

type ociCPU struct {
	Quota  *int64  `json:"quota,omitempty"`
	Period *uint64 `json:"period,omitempty"`
}

func gvEnv(spec Spec) []string {
	env := map[string]string{}
	for k, v := range spec.Env {
		env[k] = v
	}
	if _, ok := env["PATH"]; !ok {
		env["PATH"] = gvDefaultPATH
	}
	if _, ok := env["SAFEPIT_SANDBOX_ID"]; !ok {
		env["SAFEPIT_SANDBOX_ID"] = spec.guestName()
	}
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, k+"="+env[k])
	}
	return out
}

// canLimitSwap reports whether the host's cgroups can limit swap: runsc fails
// when asked for a limit they don't have.
func (g *GVisor) canLimitSwap() bool {
	has := func(name string) bool {
		_, err := os.Stat(filepath.Join("/", g.hostRoot, name))
		return err == nil
	}
	if has("sys/fs/cgroup/cgroup.controllers") { // cgroup v2
		return has("proc/swaps")
	}
	return has("sys/fs/cgroup/memory/memory.memsw.limit_in_bytes")
}

func (g *GVisor) bundleSpec(spec Spec, sockDir string) ociSpec {
	memLimit := effectiveMemoryLimitBytes(spec)
	cpuQuota := effectiveCPUQuota(spec)
	period := uint64(fcCgroupPeriod)
	memory := &ociMemory{Limit: &memLimit}
	if g.canLimitSwap() {
		memory.Swap = &memLimit // no swap: what is over the limit would go there
	}
	// runsc restores a checkpoint only with the mounts it was made with: a
	// change here loses the hibernated sandboxes of an older build.
	mounts := []ociMount{
		{Destination: "/proc", Type: "proc", Source: "proc"},
		{Destination: gvSockDir, Type: "bind", Source: sockDir, Options: []string{"rbind", "rw"}},
	}
	if spec.AgentAuth {
		mounts = append(mounts, ociMount{Destination: guest.AuthDir, Type: "tmpfs", Source: "tmpfs",
			Options: []string{"nosuid", "nodev", "noexec", "mode=0700", "size=256m"}})
	}
	return ociSpec{
		OCIVersion: "1.0.0",
		Process: ociProcess{
			Terminal: false,
			User:     ociUser{UID: 0, GID: 0},
			Capabilities: ociCapabilities{
				Bounding:  gvCapabilities,
				Effective: gvCapabilities,
				Permitted: gvCapabilities,
			},
			Args: []string{
				gvAgentBinary,
				"--control", "unix:" + gvAgentPath,
				"--preview", "unix:" + gvPreviewPath,
				"--egress-listen", "tcp:127.0.0.1:3128",
				"--egress-upstream", "unix:" + gvEgressPath,
			},
			Env: gvEnv(spec),
			Cwd: "/",
		},
		// Writable: the writes go to the overlay. With Readonly the guest
		// could not write anywhere, overlay or not.
		Root:   ociRoot{Path: g.templateRoot(spec)},
		Mounts: mounts,
		Linux: ociLinux{
			// A private network namespace (no host sharing); --network=none
			// leaves only loopback inside.
			Namespaces: []ociNamespace{
				{Type: "pid"}, {Type: "ipc"}, {Type: "uts"}, {Type: "mount"}, {Type: "network"},
			},
			Resources: ociResources{
				Memory: memory,
				CPU:    &ociCPU{Quota: &cpuQuota, Period: &period},
			},
		},
	}
}

func writeFileAtomic(path string, b []byte, mode os.FileMode) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, mode); err != nil {
		return err
	}
	if err := os.Chmod(tmp, mode); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

func (g *GVisor) writeBundle(in *gvInst) error {
	if g.TemplatesDir == "" {
		return errors.New("runtime/gvisor: TemplatesDir is not configured")
	}
	rootfs := g.templateRoot(in.spec)
	if in.spec.NoTemplate {
		rootfs = filepath.Join(in.dir, "rootfs") // empty: all it has is in the writable layer
		if err := os.MkdirAll(rootfs, 0o755); err != nil {
			return err
		}
	}
	if st, err := os.Stat(rootfs); errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("runtime/gvisor: %w: %w", &NoTemplateError{templateName(in.spec)}, err)
	} else if err != nil || !st.IsDir() {
		if err == nil {
			err = errors.New("not a directory")
		}
		return fmt.Errorf("runtime/gvisor: template rootfs %s: %w", rootfs, err)
	}
	if err := keepTmpOnDisk(rootfs); err != nil {
		// It starts all the same, with /tmp in its memory.
		slog.Warn("runtime/gvisor: /tmp of the sandbox will be a tmpfs", "sandbox", in.id, "rootfs", rootfs, "err", err)
	}
	if err := os.MkdirAll(in.bundle, 0o700); err != nil {
		return err
	}
	if err := g.makeSockDir(in); err != nil {
		return err
	}
	if err := os.MkdirAll(in.overlay, 0o700); err != nil {
		return err
	}
	bundle := g.bundleSpec(in.spec, in.sockDir)
	bundle.Root.Path = rootfs
	if in.onFiles {
		bundle.Annotations = map[string]string{gvUpperNote: gvUpperPath}
	}
	b, err := json.MarshalIndent(bundle, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	return writeFileAtomic(filepath.Join(in.bundle, "config.json"), b, 0o600)
}

// keepTmpOnDisk puts guest.TmpKeep in the /tmp of root, the lowest layer of a
// container's root. runsc mounts a tmpfs of the sandbox's memory on a /tmp that
// is empty when the container starts, and a template's is: with this directory
// there, /tmp stays on the root's writable layer, on the disk and within its
// quota. Through an oci.Tree, so a link in the template can't lead it out of root.
func keepTmpOnDisk(root string) error {
	t, err := oci.NewTree(root)
	if err != nil {
		return err
	}
	defer t.Close()
	return t.Mkdir(path.Join("/tmp", guest.TmpKeep), 0o777|fs.ModeSticky)
}

// makeSockDir creates the directory of the sandbox's sockets, on its own small
// tmpfs with the real runsc.
func (g *GVisor) makeSockDir(in *gvInst) error {
	if err := os.MkdirAll(in.sockDir, 0o700); err != nil {
		return err
	}
	if g.Run != nil || g.noMount {
		return nil
	}
	if err := mountSockDir(in.sockDir); err != nil {
		return fmt.Errorf("mount %s: %w", in.sockDir, err)
	}
	return nil
}

// removeDir removes everything the sandbox has on the host.
func (g *GVisor) removeDir(in *gvInst) error {
	return errors.Join(unmountSockDir(in.sockDir), os.RemoveAll(in.dir))
}

func (g *GVisor) newInst(spec Spec) *gvInst {
	dir := filepath.Join(g.DataDir, spec.ID)
	return &gvInst{
		id:      spec.ID,
		spec:    spec,
		dir:     dir,
		bundle:  filepath.Join(dir, "bundle"),
		sockDir: filepath.Join(dir, "sock"),
		overlay: filepath.Join(dir, "overlay"),
	}
}

// launch starts a container for a new sandbox: prepare puts its files in
// place, start runs it. When any step fails nothing is left behind, including
// what EgressListen made for the id. When that can't be done either, the
// sandbox stays known, for Destroy and Close.
func (g *GVisor) launch(ctx context.Context, spec Spec, prepare, start func(*gvInst) error) (*Instance, error) {
	if err := checkID(spec.ID); err != nil {
		return nil, fmt.Errorf("runtime/gvisor: %w", err)
	}
	g.mu.Lock()
	if g.claimed[spec.ID] {
		g.mu.Unlock()
		return nil, fmt.Errorf("runtime/gvisor: sandbox %s already exists", spec.ID)
	}
	if g.claimed == nil {
		g.claimed = map[string]bool{}
	}
	g.claimed[spec.ID] = true
	g.mu.Unlock()

	in := g.newInst(spec)
	err := os.MkdirAll(in.dir, 0o700)
	if err == nil {
		err = prepare(in)
	}
	if err != nil {
		if rmErr := g.removeDir(in); rmErr != nil {
			g.register(in)
			return nil, errors.Join(err, rmErr)
		}
		g.forget(spec.ID)
		return nil, err
	}
	if err = start(in); err == nil {
		err = g.waitGuest(ctx, in)
	}
	if err != nil {
		if rmErr := g.discard(ctx, in); rmErr != nil {
			g.register(in)
			return nil, errors.Join(err, rmErr)
		}
		return nil, err
	}
	g.register(in)
	return &Instance{ID: spec.ID, Runtime: g.Name(), StartedAt: in.started}, nil
}

// waitGuest returns once the guest-agent answers: runsc returns when the
// container's process starts, before the agent listens on its sockets.
func (g *GVisor) waitGuest(ctx context.Context, in *gvInst) error {
	err := waitStarted(ctx, g.BootTimeout, gvPollInterval, func(ctx context.Context) (net.Conn, error) {
		return dialGuestSocket(ctx, filepath.Join(in.sockDir, gvAgentSock))
	})
	if err == nil {
		return nil
	}
	err = fmt.Errorf("runtime/gvisor: guest %s did not answer /healthz: %w", in.id, err)
	if out := in.console.String(); out != "" {
		err = fmt.Errorf("%w; output: %s", err, out)
	}
	return err
}

func (g *GVisor) register(in *gvInst) {
	g.mu.Lock()
	if g.insts == nil {
		g.insts = map[string]*gvInst{}
	}
	in.started = time.Now()
	g.insts[in.id] = in
	g.mu.Unlock()
}

func (g *GVisor) forget(id string) {
	g.mu.Lock()
	delete(g.insts, id)
	delete(g.claimed, id)
	g.mu.Unlock()
}

func (g *GVisor) get(id string) (*gvInst, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	in, ok := g.insts[id]
	if !ok {
		return nil, ErrNotFound
	}
	return in, nil
}

func (g *GVisor) createVM(ctx context.Context, spec Spec) (*Instance, error) {
	return g.launch(ctx, spec, g.writeBundle, func(in *gvInst) error { return g.start(ctx, in) })
}

func (g *GVisor) start(ctx context.Context, in *gvInst) error {
	if err := g.runSandbox(ctx, in, in.args("create", "--bundle", in.bundle, in.id)...); err != nil {
		return err
	}
	return g.run(ctx, in.args("start", in.id)...)
}

func (g *GVisor) Dial(ctx context.Context, id string, port uint32) (net.Conn, error) {
	in, err := g.get(id)
	if err != nil {
		return nil, err
	}
	var path string
	switch port {
	case 10000:
		path = filepath.Join(in.sockDir, gvAgentSock)
	case 10002:
		path = filepath.Join(in.sockDir, gvPreviewSock)
	default:
		return nil, fmt.Errorf("runtime/gvisor: no guest listener on port %d", port)
	}
	return dialGuestSocket(ctx, path)
}

// EgressListen implements EgressBinder: the guest's egress forwarder connects
// to /run/safepit/egress.sock, the bind-mounted <DataDir>/<id>/sock/egress.sock.
func (g *GVisor) EgressListen(id string) (net.Listener, error) {
	if err := checkID(id); err != nil {
		return nil, fmt.Errorf("runtime/gvisor: %w", err)
	}
	in := g.newInst(Spec{ID: id})
	g.mu.Lock()
	claimed := g.claimed[id]
	g.mu.Unlock()
	fail := func(err error) (net.Listener, error) {
		if !claimed {
			err = errors.Join(err, g.removeDir(in))
		}
		return nil, err
	}
	if err := g.makeSockDir(in); err != nil {
		return fail(fmt.Errorf("runtime/gvisor: egress dir: %w", err))
	}
	path := filepath.Join(in.sockDir, gvEgressSock)
	_ = os.Remove(path)
	ln, err := net.Listen("unix", path)
	if err != nil {
		return fail(fmt.Errorf("runtime/gvisor: egress listen: %w", err))
	}
	return ln, nil
}

func (g *GVisor) pauseVM(ctx context.Context, id string) error {
	in, err := g.get(id)
	if err != nil {
		return err
	}
	in.saving.mu.Lock()
	defer in.saving.mu.Unlock()
	if in.saving.raised {
		return nil // a save left it standing still, see lowerLimit
	}
	return g.pause(ctx, in)
}

// pause is Pause for who holds in.saving.mu.
func (g *GVisor) pause(ctx context.Context, in *gvInst) error {
	if err := g.run(ctx, in.args("pause", in.id)...); err != nil {
		return err
	}
	in.saving.paused = true
	return nil
}

func (g *GVisor) resumeVM(ctx context.Context, id string) error {
	in, err := g.get(id)
	if err != nil {
		return err
	}
	in.saving.mu.Lock()
	defer in.saving.mu.Unlock()
	if in.saving.raised { // a save left it standing still for this
		if err := g.lowerLimit(in, ""); err != nil {
			return err
		}
		g.endRoom(in, "")
	}
	if err := g.run(ctx, in.args("resume", id)...); err != nil {
		return err
	}
	in.saving.paused = false
	return nil
}

func (g *GVisor) snapshotVM(ctx context.Context, id string, store snapshot.SnapshotStore, prefix string) (*snapshot.Manifest, error) {
	in, err := g.get(id)
	if err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp(in.dir, "checkpoint-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	ckptDir := filepath.Join(dir, "checkpoint")
	if err := g.capture(ctx, in, "", ckptDir, SaveOptions{ForFork: true}); err != nil {
		return nil, err
	}
	pr, pw := io.Pipe()
	go func() { pw.CloseWithError(writeTar(pw, ckptDir)) }()
	key := prefix + "checkpoint.tar"
	n, err := store.Put(ctx, key, pr)
	if err != nil {
		pr.CloseWithError(err)
		return nil, err
	}
	_ = n
	m := &snapshot.Manifest{
		SandboxID: id,
		Runtime:   g.Name(),
		Template:  templateName(in.spec),
		CreatedAt: time.Now().UTC(),
		Parts:     map[string]string{"checkpoint.tar": key},
		// Restore needs both.
		NoTemplate: in.spec.NoTemplate, StartedOnFiles: in.onFiles,
	}
	if err := snapshot.PutManifest(ctx, store, prefix, m); err != nil {
		return nil, err
	}
	return m, nil
}

func readTarFromStore(ctx context.Context, store snapshot.SnapshotStore, key, dir string) error {
	rc, err := store.Get(ctx, key)
	if err != nil {
		return err
	}
	defer rc.Close()
	return readTar(rc, dir)
}

func (g *GVisor) restoreVM(ctx context.Context, spec Spec, store snapshot.SnapshotStore, m *snapshot.Manifest) (*Instance, error) {
	if m != nil && m.Runtime == g.Name() && m.RootOnly {
		return g.startFrom(ctx, spec, store, m)
	}
	ckptDir := func(in *gvInst) string { return filepath.Join(in.dir, "checkpoint") }
	inst, err := g.launch(ctx, spec, func(in *gvInst) error {
		if m == nil {
			return errors.New("runtime/gvisor: nil manifest")
		}
		if m.Runtime != g.Name() {
			return fmt.Errorf("runtime/gvisor: cannot restore a %q snapshot", m.Runtime)
		}
		key := m.Parts["checkpoint.tar"]
		if key == "" {
			return errors.New("runtime/gvisor: manifest is missing checkpoint.tar")
		}
		if err := readTarFromStore(ctx, store, key, ckptDir(in)); err != nil {
			return fmt.Errorf("runtime/gvisor: extract checkpoint: %w", err)
		}
		if in.onFiles = m.StartedOnFiles; in.onFiles {
			// The files are in the checkpoint: runsc opens the archive, no more.
			if err := os.WriteFile(filepath.Join(in.dir, gvUpperPart), nil, 0o600); err != nil {
				return err
			}
		}
		return g.writeBundle(in)
	}, func(in *gvInst) error {
		// --detach: restore creates the container from the fresh bundle and
		// starts it without holding the node process in the foreground.
		return g.runSandbox(ctx, in, in.args("restore", "--detach", "--image-path", ckptDir(in), "--bundle", in.bundle, spec.ID)...)
	})
	if err != nil {
		return nil, err
	}
	// The guest runs: the image, as big as the sandbox's memory, was read. If
	// it can't be removed now, Destroy removes it with the rest.
	if in, err := g.get(spec.ID); err == nil {
		_ = os.RemoveAll(ckptDir(in))
	}
	return inst, nil
}

// discard deletes the container and everything it has on the host, even when
// the caller's request was cancelled.
func (g *GVisor) discard(ctx context.Context, in *gvInst) error {
	ctx, cancel := cleanupContext(ctx)
	defer cancel()
	if err := g.run(ctx, in.args("delete", "--force", in.id)...); err != nil {
		// The container may still run on these files.
		return err
	}
	// What a cut create left, which delete doesn't know of, would run on.
	if err := killStrays(in.overlay, 5*time.Second); err != nil {
		return err
	}
	if err := g.removeDir(in); err != nil {
		return err
	}
	in.saving.mu.Lock()
	in.saving.raised = false // its cgroup is gone
	g.endRoom(in, "")
	in.saving.mu.Unlock()
	g.forget(in.id)
	return nil
}

// Destroy forgets the sandbox only once it is really gone, so that a failed
// Destroy can be called again.
func (g *GVisor) destroyVM(ctx context.Context, id string) error {
	in, err := g.get(id)
	if err != nil {
		return err
	}
	kctx, cancel := cleanupContext(ctx)
	killErr := g.run(kctx, in.args("kill", "--all", id, "SIGKILL")...)
	cancel()
	if err := g.discard(ctx, in); err != nil {
		return errors.Join(killErr, err)
	}
	return nil
}

func (g *GVisor) Close() error {
	g.mu.Lock()
	if g.retired {
		g.mu.Unlock()
		return nil
	}
	ids := make([]string, 0, len(g.insts))
	for id := range g.insts {
		ids = append(ids, id)
	}
	g.mu.Unlock()
	var firstErr error
	for _, id := range ids {
		if err := g.Destroy(context.Background(), id); err != nil && !errors.Is(err, ErrNotFound) && firstErr == nil {
			firstErr = err
		}
	}
	if g.lock != nil {
		g.lock.Close()
	}
	return firstErr
}

var _ Runtime = (*GVisor)(nil)
var _ EgressBinder = (*GVisor)(nil)
