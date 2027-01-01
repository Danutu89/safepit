package runtime

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/Danutu89/safepit/internal/guest"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/snapshot"
	"github.com/Danutu89/safepit/internal/transport"
)

// Local runs one guest-agent per sandbox on the host, listening on two Unix
// sockets (control + preview), exactly like the agent inside a VM listens
// on vsock. There is NO isolation: commands run as the current user with a
// per-sandbox working directory. For dev and tests only.
type Local struct {
	// BaseDir holds one directory per sandbox. Keep it short: Unix socket
	// paths are limited to ~104 bytes on macOS.
	BaseDir string
	// AgentBinary, when set, runs the real guest-agent as a subprocess
	// (pause = SIGSTOP of its process group). Otherwise the agent runs
	// in-process, which is what the tests use.
	AgentBinary string

	mu     sync.Mutex
	insts  map[string]*localInst
	ownDir bool
}

type localInst struct {
	spec    Spec
	dir     string
	root    string
	control string
	preview string
	started time.Time
	paused  bool

	srv     *guest.Server
	servers []*http.Server
	proc    *exec.Cmd
	exited  chan struct{} // closed when proc is gone

	calls   atomic.Int64 // requests in srv
	stopped atomic.Bool  // srv takes no more
}

// serve counts the requests in h and refuses those that come after stopped.
func (in *localInst) serve(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		in.calls.Add(1)
		defer in.calls.Add(-1)
		if in.stopped.Load() {
			http.Error(w, "the sandbox is stopping", http.StatusServiceUnavailable)
			return
		}
		h.ServeHTTP(w, r)
	})
}

// maxStop is how long stopAgent waits; a killed command can take 2 s to be
// given up on when something it started still holds its output.
const maxStop = 3 * time.Second

// stopAgent ends the in-process agent and waits for the commands it ran: one
// that still writes would make the removal of the directory fail.
func (in *localInst) stopAgent() {
	in.stopped.Store(true)
	for _, hs := range in.servers {
		hs.Close() // cancels the requests, which kills their commands
	}
	for end := time.Now().Add(maxStop); time.Now().Before(end); time.Sleep(time.Millisecond) {
		served := in.calls.Load() == 0
		in.srv.Close()
		if served && in.srv.Status().Background == 0 {
			return
		}
	}
}

// NewLocal creates a local runtime. baseDir "" picks a fresh temp dir.
func NewLocal(baseDir string) (*Local, error) {
	own := false
	if baseDir == "" {
		d, err := os.MkdirTemp("", "sp-")
		if err != nil {
			return nil, err
		}
		baseDir, own = d, true
	}
	if err := os.MkdirAll(baseDir, 0o700); err != nil {
		return nil, err
	}
	return &Local{BaseDir: baseDir, insts: map[string]*localInst{}, ownDir: own}, nil
}

func (l *Local) Name() string { return "local" }

func (l *Local) createVM(ctx context.Context, spec Spec) (*Instance, error) {
	return l.create(ctx, spec, nil)
}

func (l *Local) create(ctx context.Context, spec Spec, prepare func(root string) error) (*Instance, error) {
	if spec.ID == "" || strings.ContainsAny(spec.ID, "/\\.") {
		return nil, fmt.Errorf("runtime/local: bad sandbox id %q", spec.ID)
	}
	l.mu.Lock()
	if _, ok := l.insts[spec.ID]; ok {
		l.mu.Unlock()
		return nil, fmt.Errorf("runtime/local: sandbox %s already exists", spec.ID)
	}
	l.mu.Unlock()

	dir := filepath.Join(l.BaseDir, spec.ID)
	in := &localInst{
		spec:    spec,
		dir:     dir,
		root:    filepath.Join(dir, "root"),
		control: filepath.Join(dir, "c.sock"),
		preview: filepath.Join(dir, "p.sock"),
		started: time.Now(),
	}
	if err := os.MkdirAll(in.root, 0o700); err != nil {
		return nil, err
	}
	if prepare != nil {
		if err := prepare(in.root); err != nil {
			os.RemoveAll(dir)
			return nil, err
		}
	}
	env := guestEnv(spec, in.root)
	var err error
	if l.AgentBinary != "" {
		err = l.startProcess(ctx, in, env)
	} else {
		err = l.startInProcess(in, env)
	}
	if err != nil {
		l.stop(in)
		os.RemoveAll(dir)
		return nil, err
	}
	l.mu.Lock()
	l.insts[spec.ID] = in
	l.mu.Unlock()
	return &Instance{ID: spec.ID, Runtime: l.Name(), StartedAt: in.started}, nil
}

// guestEnv is what every command in the sandbox sees on top of the host env.
func guestEnv(spec Spec, root string) map[string]string {
	env := maps.Clone(spec.Env)
	if env == nil {
		env = map[string]string{}
	}
	env["SAFEPIT_SANDBOX_ID"] = spec.guestName()
	env["HOME"] = root
	if spec.EgressAddr != "" {
		_, hostport, _ := strings.Cut(spec.EgressAddr, ":")
		u := "http://" + hostport
		for _, k := range []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy"} {
			env[k] = u
		}
		env["NO_PROXY"] = ""
	}
	return env
}

// hostEnv is the developer's environment without the node's own configuration
// (database URL, cluster secret, keys of the snapshot bucket): a command that
// prints its environment must not show those.
func hostEnv() []string {
	return slices.DeleteFunc(os.Environ(), func(kv string) bool {
		name, _, _ := strings.Cut(kv, "=")
		return strings.HasPrefix(name, "SAFEPIT_") || name == "AWS_ACCESS_KEY_ID" || name == "AWS_SECRET_ACCESS_KEY"
	})
}

func (l *Local) startInProcess(in *localInst, env map[string]string) error {
	srv, err := guest.New(guest.Config{Root: in.root, StateDir: filepath.Join(in.dir, "state"), Env: env, BaseEnv: hostEnv(), SharedHost: true})
	if err != nil {
		return err
	}
	in.srv = srv
	for _, b := range []struct {
		addr string
		h    http.Handler
	}{{in.control, srv.ControlHandler()}, {in.preview, srv.PreviewHandler()}} {
		ln, err := transport.Listen("unix:" + b.addr)
		if err != nil {
			return err
		}
		hs := &http.Server{Handler: in.serve(b.h), ReadHeaderTimeout: 10 * time.Second}
		in.servers = append(in.servers, hs)
		go hs.Serve(ln)
	}
	return nil
}

func (l *Local) startProcess(ctx context.Context, in *localInst, env map[string]string) error {
	cmd := exec.Command(l.AgentBinary,
		"--control", "unix:"+in.control,
		"--preview", "unix:"+in.preview,
		"--root", in.root,
		"--state-dir", filepath.Join(in.dir, "state"),
		"--shared-host",
	)
	cmd.Env = hostEnv()
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	in.proc, in.exited = cmd, make(chan struct{})
	go func() {
		defer close(in.exited)
		cmd.Wait()
	}()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if c, err := net.Dial("unix", in.control); err == nil {
			c.Close()
			return nil
		}
		time.Sleep(10 * time.Millisecond)
	}
	return errors.New("runtime/local: guest-agent did not start in 5s")
}

func (l *Local) get(id string) (*localInst, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	in, ok := l.insts[id]
	if !ok {
		return nil, ErrNotFound
	}
	return in, nil
}

func (l *Local) Dial(ctx context.Context, id string, port uint32) (net.Conn, error) {
	in, err := l.get(id)
	if err != nil {
		return nil, err
	}
	l.mu.Lock()
	paused := in.paused
	l.mu.Unlock()
	if paused {
		return nil, ErrPaused
	}
	switch port {
	case proto.VsockControlPort:
		return transport.Dial(ctx, "unix:"+in.control)
	case proto.VsockPreviewPort:
		return transport.Dial(ctx, "unix:"+in.preview)
	}
	return nil, fmt.Errorf("runtime/local: no guest listener on port %d", port)
}

func (l *Local) Pause(ctx context.Context, id string) error {
	in, err := l.get(id)
	if err != nil {
		return err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if in.paused {
		return nil
	}
	if in.proc != nil && in.proc.Process != nil {
		syscall.Kill(-in.proc.Process.Pid, syscall.SIGSTOP)
	}
	in.paused = true
	return nil
}

func (l *Local) Resume(ctx context.Context, id string) error {
	in, err := l.get(id)
	if err != nil {
		return err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if in.proc != nil && in.proc.Process != nil {
		syscall.Kill(-in.proc.Process.Pid, syscall.SIGCONT)
	}
	in.paused = false
	return nil
}

// Snapshot tars the sandbox root. (A local snapshot has no memory state:
// background processes are not carried over to a restore or a fork.)
func (l *Local) Snapshot(ctx context.Context, id string, store snapshot.SnapshotStore, prefix string) (*snapshot.Manifest, error) {
	in, err := l.get(id)
	if err != nil {
		return nil, err
	}
	pr, pw := io.Pipe()
	go func() { pw.CloseWithError(writeTar(pw, in.root)) }()
	key := prefix + "workdir.tar"
	if _, err := store.Put(ctx, key, pr); err != nil {
		pr.CloseWithError(err)
		return nil, err
	}
	m := &snapshot.Manifest{
		SandboxID: id,
		Runtime:   l.Name(),
		Template:  in.spec.Template,
		CreatedAt: time.Now().UTC(),
		Parts:     map[string]string{"workdir.tar": key},
	}
	if err := snapshot.PutManifest(ctx, store, prefix, m); err != nil {
		return nil, err
	}
	return m, nil
}

func (l *Local) Restore(ctx context.Context, spec Spec, store snapshot.SnapshotStore, m *snapshot.Manifest) (*Instance, error) {
	if m.Runtime != l.Name() {
		return nil, fmt.Errorf("runtime/local: cannot restore a %q snapshot", m.Runtime)
	}
	key := m.Parts["workdir.tar"]
	return l.create(ctx, spec, func(root string) error {
		rc, err := store.Get(ctx, key)
		if err != nil {
			return err
		}
		defer rc.Close()
		return readTar(rc, root)
	})
}

func (l *Local) destroyVM(ctx context.Context, id string) error {
	l.mu.Lock()
	in, ok := l.insts[id]
	delete(l.insts, id)
	l.mu.Unlock()
	if !ok {
		return ErrNotFound
	}
	l.stop(in)
	return os.RemoveAll(in.dir)
}

func (l *Local) stop(in *localInst) {
	if in.srv != nil {
		in.stopAgent()
	}
	if in.proc != nil && in.proc.Process != nil {
		// Not SIGTERM: a paused agent, or one that hangs, wouldn't act on it.
		err := guest.EndCommands(in.proc.Process)
		if errors.Is(err, os.ErrProcessDone) {
			return // its number may be anybody's
		}
		if err != nil {
			slog.Warn("runtime/local: stop", "sandbox", in.spec.ID, "err", err)
		}
		syscall.Kill(-in.proc.Process.Pid, syscall.SIGKILL)
	}
}

func (l *Local) Close() error {
	l.mu.Lock()
	ids := make([]string, 0, len(l.insts))
	for id := range l.insts {
		ids = append(ids, id)
	}
	l.mu.Unlock()
	for _, id := range ids {
		l.Destroy(context.Background(), id)
	}
	if l.ownDir {
		os.RemoveAll(l.BaseDir)
	}
	return nil
}

// writeTar archives root, which may change meanwhile: a sandbox keeps running
// during a snapshot. Entries that vanish are left out.
func writeTar(w io.Writer, root string) error {
	tw := tar.NewWriter(w)
	err := filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err == nil {
			err = tarEntry(tw, root, p, info)
		}
		if errors.Is(err, os.ErrNotExist) && p != root {
			return nil
		}
		return err
	})
	if err != nil {
		return err
	}
	return tw.Close()
}

func tarEntry(tw *tar.Writer, root, p string, info os.FileInfo) error {
	rel, err := filepath.Rel(root, p)
	if err != nil || rel == "." {
		return err
	}
	return tarNamed(tw, filepath.ToSlash(rel), p, info)
}

// tarNamed archives the file p under name.
func tarNamed(tw *tar.Writer, name, p string, info os.FileInfo) (err error) {
	link := ""
	var f *os.File
	switch {
	case info.Mode()&os.ModeSymlink != 0:
		if link, err = os.Readlink(p); err != nil {
			return err
		}
	case info.Mode().IsRegular():
		f, err = os.OpenFile(p, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
		if errors.Is(err, syscall.ELOOP) {
			return nil // replaced by a symlink since it was listed
		}
		if err != nil {
			return err
		}
		defer f.Close()
		// The size of what was opened, not of what was listed.
		if info, err = f.Stat(); err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return nil
		}
	case !info.IsDir():
		return nil // sockets, devices: not part of a snapshot
	}
	hdr, err := tar.FileInfoHeader(info, link)
	if err != nil {
		return err
	}
	hdr.Name = name
	if err := tw.WriteHeader(hdr); err != nil || f == nil {
		return err
	}
	// Exactly hdr.Size bytes: a file that grows is cut there, one that shrinks
	// is filled with zeros.
	n, err := io.Copy(tw, io.LimitReader(f, hdr.Size))
	if err != nil {
		return err
	}
	_, err = io.CopyN(tw, zeros{}, hdr.Size-n)
	return err
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

// readTar unpacks an archive of writeTar in dir. An entry that would land
// outside dir, by its name or through a symlink of the archive, is an error,
// and so is one that writeTar never writes, or an archive without its end: what
// is missing from a snapshot must not go unnoticed.
func readTar(r io.Reader, dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	cut := &eofReader{r: r}
	tr := tar.NewReader(cut)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			// The reader takes a stream that stops between two entries for a
			// whole one. It finds the end mark before the end of the stream.
			if cut.eof {
				return io.ErrUnexpectedEOF
			}
			return nil
		}
		if err != nil {
			return err
		}
		name := filepath.Clean(filepath.FromSlash(hdr.Name))
		if name == "." {
			continue
		}
		if err := untarEntry(root, dir, name, hdr, tr); err != nil {
			return fmt.Errorf("unpack %q: %w", hdr.Name, err)
		}
	}
}

// eofReader notes that its reader had nothing more to give.
type eofReader struct {
	r   io.Reader
	eof bool
}

func (e *eofReader) Read(p []byte) (int, error) {
	n, err := e.r.Read(p)
	if err == io.EOF && n > 0 {
		return n, nil
	}
	e.eof = e.eof || err == io.EOF
	return n, err
}

func untarEntry(root *os.Root, dir, name string, hdr *tar.Header, r io.Reader) error {
	if err := mkdirAllIn(root, filepath.Dir(name), 0o700); err != nil {
		return err
	}
	mode := os.FileMode(hdr.Mode).Perm()
	switch hdr.Typeflag {
	case tar.TypeDir:
		if err := mkdirAllIn(root, name, mode|0o700); err != nil {
			return err
		}
		d, err := root.Open(name)
		if err != nil {
			return err
		}
		return errors.Join(d.Chmod(mode|0o700), d.Close()) // the umask masked it
	case tar.TypeReg:
		for k := range hdr.PAXRecords {
			if strings.HasPrefix(k, "GNU.sparse.") {
				return errors.New("a sparse file")
			}
		}
		f, err := root.OpenFile(name, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
		if err != nil {
			return err
		}
		_, err = io.Copy(f, r)
		return errors.Join(err, f.Chmod(mode), f.Close()) // the umask masked it
	case tar.TypeSymlink:
		// mkdirAllIn checked the parent, and nothing else writes in dir yet.
		return os.Symlink(hdr.Linkname, filepath.Join(dir, name))
	}
	return fmt.Errorf("an entry of type %q", hdr.Typeflag)
}

func mkdirAllIn(root *os.Root, name string, perm os.FileMode) error {
	if name == "." {
		return nil
	}
	if info, err := root.Stat(name); err == nil {
		if !info.IsDir() {
			return fmt.Errorf("%s is not a directory", name)
		}
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := mkdirAllIn(root, filepath.Dir(name), 0o700); err != nil {
		return err
	}
	return root.Mkdir(name, perm)
}

var _ Runtime = (*Local)(nil)
