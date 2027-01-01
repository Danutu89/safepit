// Package guest is the guest-agent: the small HTTP/JSON server that runs as
// PID 1's companion inside every sandbox. It executes commands, reads and
// writes files, tracks background processes and reports activity for
// auto-pause. The same code serves a Unix socket in dev and vsock in a VM.
package guest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/transport"
	"github.com/Danutu89/safepit/internal/version"
	"github.com/Danutu89/safepit/internal/x11"
)

// maxFileSize bounds a single read or write through the API.
const maxFileSize = 64 << 20

// copyBuffers holds what copyFile copies with.
var copyBuffers = sync.Pool{New: func() any { return new([256 << 10]byte) }}

// maxJSONBody bounds an exec or env request, stdin included.
const maxJSONBody = 1 << 20

// maxSyncEntropy bounds the entropy accepted by POST /v1/system/sync.
const maxSyncEntropy = 512

// Config configures a guest-agent.
type Config struct {
	// Root is the filesystem root the file API sees. "/" inside a VM; a
	// per-sandbox directory in local dev.
	Root string
	// Workdir is the default cwd of exec (absolute path under Root's view).
	// Defaults to Root.
	Workdir string
	// StateDir holds background process logs. Defaults to a temp dir.
	StateDir string
	// Env is added to every command (e.g. HTTP_PROXY to the egress proxy).
	Env map[string]string
	// BaseEnv is the environment Env is added to. nil means the agent's own.
	BaseEnv []string
	// PreviewHost is the loopback host preview traffic is forwarded to.
	PreviewHost string
	// System allows POST /v1/system/sync to set the wall clock and reseed the
	// kernel CRNG. Set it only when the agent runs inside a VM (init mode),
	// never in local dev: it would touch the developer's host clock.
	System bool
	// SystemTrust lets PUT /v1/ca add the egress CA to the system trust store
	// under Root. Set it only when the sandbox owns the whole system (a VM or
	// a container), never in local dev.
	SystemTrust bool
	// SwitchUser lets exec run a command as another user of the system. Set it
	// under the same conditions as SystemTrust.
	SwitchUser bool
	// SharedHost says that the commands run among the other processes of a
	// machine that goes on without the sandbox (the local runtime). Close then
	// also ends what a finished command left behind (`server &`), which a VM or
	// a container takes along by itself.
	SharedHost bool
	// Locked is for a VM that becomes a template snapshot: the agent does
	// nothing for anyone until POST /v1/identity.
	Locked bool
	// StartHooksDir holds executable start hooks run once after the first
	// environment/identity of a sandbox, in lexicographic order. Empty means
	// <Root>/etc/safepit/start.d (so /etc/safepit/start.d in a VM). A missing
	// directory is a no-op.
	StartHooksDir string
	// Logger receives agent messages such as start hook results. Defaults to
	// slog.Default().
	Logger *slog.Logger
}

// Server implements the guest-agent API.
type Server struct {
	cfg     Config
	log     *slog.Logger
	started atomic.Value // time.Time

	keepAwake []string // pid files of the template's services, see keep_awake.go

	hooksMu  sync.Mutex
	hooksRan bool
	hooksID  string // sandbox ID the hooks last ran for

	locked     atomic.Bool
	identityMu sync.Mutex
	identified bool // POST /v1/identity was used

	templateHooksRan bool // under identityMu; a snapshot takes it along

	inFlight     atomic.Int64
	lastActivity atomic.Int64 // unix nanos

	pingEvery time.Duration // see keepPinging; shorter in tests

	oomCounters []string // see oom.go; others in tests

	envMu sync.RWMutex
	env   map[string]string // merged into every command's environment

	trimMu sync.Mutex // held by the trim that runs
	caMu   sync.Mutex // serializes PUT /v1/ca
	authMu sync.Mutex // serializes /v1/auth-bundle
	cpuMu  sync.Mutex // serializes /v1/system/cpus

	cpuDir  string // cpuDir, others in tests
	memInfo string // "" = /proc/meminfo

	mu     sync.Mutex
	procs  map[int]*bgProc
	logs   []*bgLog               // of background processes (bglog.go)
	ptys   map[*cmdGroup]struct{} // sessions with a terminal
	groups map[*cmdGroup]struct{} // with SharedHost: may have something in them

	logLimits    logLimits     // set before the first background process
	watchingLogs bool          // under mu
	checkingLogs sync.Mutex    // held by checkLogs, before mu
	logStarted   chan struct{} // there is another log to watch
	logWoken     chan struct{} // a quiet log was written to, or its process ended
	stopLogs     chan struct{} // closed by Close
	closeOnce    sync.Once

	newLogWatch func(wake func()) logWatch // returns nil if there is none; others in tests
	logChecks   int                        // calls of checkLogs, under checkingLogs; for the tests

	openElsewhere func([]*os.File) map[*os.File]bool // counted in tests

	x11Dir       string        // where the screens have their sockets
	desktopPort  int           // of the web page of the desktop
	desktopInput chan struct{} // held by the action on the desktop

	tcpPing time.Duration // how often a tunnel asks whether its client is there

	starting sync.RWMutex // held for reading from the look at closed until the group is known
	closed   bool
}

// New builds a guest-agent server.
func New(cfg Config) (*Server, error) {
	if cfg.Root == "" {
		cfg.Root = "/"
	}
	root, err := filepath.Abs(cfg.Root)
	if err != nil {
		return nil, err
	}
	cfg.Root = root
	if cfg.Workdir == "" {
		cfg.Workdir = root
	}
	if cfg.StateDir == "" {
		d, err := os.MkdirTemp("", "sp-guest-state")
		if err != nil {
			return nil, err
		}
		cfg.StateDir = d
	}
	if err := os.MkdirAll(cfg.StateDir, 0o755); err != nil {
		return nil, err
	}
	if cfg.PreviewHost == "" {
		cfg.PreviewHost = "127.0.0.1"
	}
	if cfg.StartHooksDir == "" {
		cfg.StartHooksDir = filepath.Join(cfg.Root, "etc", "safepit", "start.d")
	} else if !filepath.IsAbs(cfg.StartHooksDir) {
		cfg.StartHooksDir = filepath.Join(cfg.Root, cfg.StartHooksDir)
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	s := &Server{cfg: cfg, log: cfg.Logger, env: maps.Clone(cfg.Env), procs: map[int]*bgProc{},
		groups: map[*cmdGroup]struct{}{}, ptys: map[*cmdGroup]struct{}{}, keepAwake: keepAwakeFiles(cfg.Root)}
	if s.env == nil {
		s.env = map[string]string{}
	}
	s.tcpPing = tcpPingEvery
	s.x11Dir, s.desktopPort, s.desktopInput = x11.SocketDir, proto.DesktopPort, make(chan struct{}, 1)
	s.logLimits, s.logStarted, s.stopLogs = defaultLogLimits, make(chan struct{}, 1), make(chan struct{})
	s.logWoken, s.newLogWatch = make(chan struct{}, 1), newLogWatch
	s.openElsewhere, s.cpuDir = openElsewhere, cpuDir
	s.started.Store(time.Now())
	s.locked.Store(cfg.Locked)
	s.touch()
	s.pingEvery = pingEvery
	s.oomCounters = oomCounters
	return s, nil
}

// ControlHandler serves the control API (vsock port 10000).
func (s *Server) ControlHandler() http.Handler {
	outer, mux := http.NewServeMux(), http.NewServeMux()
	outer.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok", "version": version.Version})
	})
	outer.HandleFunc("POST /v1/template/prepare", s.handleTemplatePrepare)
	outer.HandleFunc("POST /v1/identity", s.handleIdentity)
	outer.Handle("/", s.lockable(mux))
	mux.HandleFunc("GET /v1/status", s.handleStatus)
	mux.HandleFunc("POST /v1/system/sync", s.handleSystemSync)
	mux.HandleFunc("POST /v1/system/trim", s.handleSystemTrim) // not activity: the node asks by itself
	mux.HandleFunc("POST /v1/system/grow", s.handleSystemGrow)
	mux.HandleFunc("POST /v1/system/cpus", s.handleSystemCPUs)
	mux.Handle("PUT /v1/env", s.active(http.HandlerFunc(s.handleSetEnv)))
	mux.Handle("PUT /v1/ca", s.active(http.HandlerFunc(s.handleSetCA)))
	mux.Handle("PUT /v1/placeholders", s.active(http.HandlerFunc(s.handlePlaceholders)))
	// Not activity: the gateway and the node ask for these by themselves.
	mux.HandleFunc("PUT /v1/auth-bundle", s.handlePutAuth)
	mux.HandleFunc("GET /v1/auth-bundle", s.handleGetAuth)
	mux.HandleFunc("DELETE /v1/auth-bundle", s.handleDeleteAuth)
	mux.Handle("POST /v1/exec", s.active(http.HandlerFunc(s.handleExec)))
	mux.Handle("POST /v1/pty", s.active(http.HandlerFunc(s.handlePTY)))
	mux.Handle("POST /v1/tcp/{port}", s.active(http.HandlerFunc(s.handleTCP)))
	mux.Handle("GET /v1/files", s.active(http.HandlerFunc(s.handleReadFile)))
	mux.Handle("PUT /v1/files", s.active(http.HandlerFunc(s.handleWriteFile)))
	mux.Handle("DELETE /v1/files", s.active(http.HandlerFunc(s.handleDeleteFile)))
	mux.Handle("POST /v1/import", s.active(http.HandlerFunc(s.handleImport)))
	mux.Handle("GET /v1/files/list", s.active(http.HandlerFunc(s.handleListFiles)))
	mux.Handle("POST /v1/files/archive", s.active(http.HandlerFunc(s.handleReadArchive)))
	mux.Handle("PUT /v1/files/archive", s.active(http.HandlerFunc(s.handleWriteArchive)))
	mux.Handle("GET /v1/procs", s.active(http.HandlerFunc(s.handleListProcs)))
	mux.Handle("GET /v1/procs/{pid}/log", s.active(http.HandlerFunc(s.handleProcLog)))
	mux.Handle("POST /v1/procs/{pid}/kill", s.active(http.HandlerFunc(s.handleKillProc)))
	s.desktopRoutes(mux)
	return outer
}

// PreviewHandler serves preview traffic (vsock port 10002): every request is
// forwarded to PreviewHost:<X-Safepit-Port> inside the sandbox.
func (s *Server) PreviewHandler() http.Handler {
	return s.lockable(s.active(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		port, err := strconv.Atoi(r.Header.Get(proto.HeaderPreviewPort))
		if err != nil || port <= 0 || port > 65535 {
			writeErr(w, http.StatusBadRequest, "missing or bad "+proto.HeaderPreviewPort)
			return
		}
		target := &url.URL{Scheme: "http", Host: s.cfg.PreviewHost + ":" + strconv.Itoa(port)}
		rp := &httputil.ReverseProxy{
			Rewrite: func(pr *httputil.ProxyRequest) {
				pr.SetURL(target)
				pr.Out.Host = pr.In.Host
				pr.Out.Header.Del(proto.HeaderPreviewPort)
			},
			FlushInterval:  -1,
			BufferPool:     &transport.Buffers,
			ModifyResponse: transport.CheckStatus,
			ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
				if errors.Is(err, syscall.ECONNREFUSED) {
					writeErr(w, http.StatusBadGateway, "preview: nothing listening on port "+strconv.Itoa(port))
					return
				}
				writeErr(w, http.StatusBadGateway, fmt.Sprintf("preview: the app on port %d gave no answer (%v); it may have stopped, or get more connections at once than it accepts", port, err))
			},
		}
		transport.FullDuplex(w)
		rp.ServeHTTP(w, r)
	})))
}

// Status reports activity counters.
func (s *Server) Status() proto.GuestStatus {
	hooks := proto.StartHooksPending
	s.hooksMu.Lock()
	if s.hooksRan {
		hooks = proto.StartHooksRan
	}
	s.hooksMu.Unlock()
	total, used := s.memory()
	return proto.GuestStatus{
		MemoryMiB: total, MemoryUsedMiB: used,
		InFlight:     int(s.inFlight.Load()),
		Background:   s.runningBackground() + s.keptAwake(),
		UptimeMs:     time.Since(s.started.Load().(time.Time)).Milliseconds(),
		LastActivity: time.Unix(0, s.lastActivity.Load()),
		Version:      version.Version,
		StartHooks:   hooks,
	}
}

// Close kills every background process and, with SharedHost, everything else
// the commands left running.
func (s *Server) Close() error {
	s.closeOnce.Do(func() { close(s.stopLogs) })
	s.starting.Lock()
	s.closed = true
	s.starting.Unlock()
	s.mu.Lock()
	procs := make([]*bgProc, 0, len(s.procs))
	for _, p := range s.procs {
		procs = append(procs, p)
	}
	ptys := slices.Collect(maps.Keys(s.ptys))
	s.mu.Unlock()
	for _, p := range procs {
		p.kill()
	}
	for _, g := range ptys {
		g.kill()
	}
	s.closeGroups()
	return nil
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.Status())
}

// handleSetEnv merges env vars into every command's environment. It only
// affects the agent's own children, never the agent process itself.
func (s *Server) handleSetEnv(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Env map[string]string `json:"env"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	if err := checkEnv(req.Env); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	s.mergeEnv(req.Env)
	s.startHooks(s.snapshotEnv())
	w.WriteHeader(http.StatusNoContent)
}

func checkEnv(env map[string]string) error {
	for k, v := range env {
		if k == "" || strings.ContainsAny(k, "=\x00") {
			return errors.New("invalid env key")
		}
		// Kept, it would make every later command fail to start.
		if strings.ContainsRune(v, 0) {
			return fmt.Errorf("the value of %q has a NUL character", k)
		}
	}
	return nil
}

func (s *Server) mergeEnv(env map[string]string) {
	s.envMu.Lock()
	defer s.envMu.Unlock()
	maps.Copy(s.env, env)
}

// snapshotEnv returns a copy of the current command environment.
func (s *Server) snapshotEnv() map[string]string {
	s.envMu.RLock()
	defer s.envMu.RUnlock()
	out := make(map[string]string, len(s.env))
	for k, v := range s.env {
		out[k] = v
	}
	return out
}

func (s *Server) handleSystemSync(w http.ResponseWriter, r *http.Request) {
	var req proto.SyncRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "bad json: "+err.Error())
		return
	}
	if req.UnixNano <= 0 {
		writeErr(w, http.StatusBadRequest, "unix_nano must be positive")
		return
	}
	if len(req.Entropy) > maxSyncEntropy {
		writeErr(w, http.StatusBadRequest, "entropy too large (max 512 bytes)")
		return
	}
	if !s.cfg.System {
		// Local dev runs on the developer's machine: never touch its clock.
		writeJSON(w, http.StatusOK, proto.SyncResponse{})
		return
	}
	res, err := applySystemSync(req)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// maxTrim bounds a trim whose request doesn't.
const maxTrim = 5 * time.Minute

func (s *Server) handleSystemTrim(w http.ResponseWriter, r *http.Request) {
	var req proto.TrimRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.LimitMs < 0 {
		writeErr(w, http.StatusBadRequest, "limit_ms must not be negative")
		return
	}
	if !s.cfg.System {
		// The disk is that of the machine this runs on, not a sandbox's.
		writeJSON(w, http.StatusOK, proto.TrimResponse{})
		return
	}
	if !s.trimMu.TryLock() {
		writeErr(w, http.StatusConflict, "a trim is running")
		return
	}
	defer s.trimMu.Unlock()
	limit := maxTrim
	if ms := req.LimitMs; ms > 0 && ms < maxTrim.Milliseconds() {
		limit = time.Duration(ms) * time.Millisecond
	}
	ctx, cancel := context.WithTimeout(r.Context(), limit)
	defer cancel()
	res, err := trimFS(ctx, "/")
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// active counts a request as in flight for its whole duration.
func (s *Server) active(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.inFlight.Add(1)
		s.touch()
		defer func() {
			s.inFlight.Add(-1)
			s.touch()
		}()
		h.ServeHTTP(w, r)
	})
}

func (s *Server) touch() { s.lastActivity.Store(time.Now().UnixNano()) }

// resolve maps an API path into the sandbox root. Absolute paths are taken
// from the sandbox root; relative ones from the workdir. ".." cannot escape.
func (s *Server) resolve(p string) (string, error) {
	if p == "" {
		return "", errors.New("path is required")
	}
	if !strings.HasPrefix(p, "/") {
		rel, err := filepath.Rel(s.cfg.Root, s.cfg.Workdir)
		if err != nil {
			return "", err
		}
		p = "/" + filepath.ToSlash(rel) + "/" + p
	}
	clean := filepath.Clean("/" + p)
	return filepath.Join(s.cfg.Root, clean), nil
}

// apiPath turns a host path back into the sandbox's view.
func (s *Server) apiPath(host string) string {
	rel, err := filepath.Rel(s.cfg.Root, host)
	if err != nil {
		return host
	}
	if rel == "." {
		return "/"
	}
	return "/" + filepath.ToSlash(rel)
}

// notRegular says why the file API can't read or write st, or "".
func notRegular(st os.FileInfo) string {
	switch {
	case st.Mode().IsRegular():
		return ""
	case st.IsDir():
		return "is a directory; use /v1/files/list"
	default:
		return "not a regular file (a pipe, socket or device); use exec"
	}
}

// openRegular opens the file that the API calls path. An error that isn't a
// *badFile is one of the file system.
func (s *Server) openRegular(path string) (*os.File, os.FileInfo, error) {
	p, err := s.resolve(path)
	if err != nil {
		return nil, nil, &badFile{err.Error()}
	}
	// Checked before opening, which blocks on a FIFO and can act on a device.
	if st, err := os.Stat(p); err != nil {
		return nil, nil, err
	} else if msg := notRegular(st); msg != "" {
		return nil, nil, &badFile{msg}
	}
	// O_NONBLOCK and the second check are for a file swapped in between.
	f, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, err
	}
	st, err := f.Stat()
	if err == nil {
		if msg := notRegular(st); msg != "" {
			err = &badFile{msg}
		}
	}
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	return f, st, nil
}

// badFile is why the file API can't use a path, for the caller as it is.
type badFile struct{ msg string }

func (e *badFile) Error() string { return e.msg }

func (s *Server) handleReadFile(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Query().Get("path")
	f, st, err := s.openRegular(path)
	if err != nil {
		writeFSErr(w, path, err)
		return
	}
	defer f.Close()
	if st.Size() > maxFileSize {
		writeErr(w, http.StatusRequestEntityTooLarge, "file too large")
		return
	}
	if sendWindow(w, r, f, st.Size()) {
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	if st.Size() > 0 {
		w.Header().Set("Content-Length", strconv.FormatInt(st.Size(), 10))
	}
	// No length for files that do not know it (/proc, /sys), and never more
	// than the limit, which such a file or one still growing can pass.
	copyFile(w, io.LimitReader(f, maxFileSize))
}

// copyFile is io.Copy in larger pieces: each one crosses the VM's boundary, or
// the sandbox's kernel, on its own.
func copyFile(w io.Writer, r io.Reader) (int64, error) {
	// Without the methods io.Copy would rather use, which bring their own buffer.
	buf := copyBuffers.Get().(*[256 << 10]byte)
	defer copyBuffers.Put(buf)
	return io.CopyBuffer(struct{ io.Writer }{w}, struct{ io.Reader }{r}, buf[:])
}

func (s *Server) handleWriteFile(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Query().Get("path")
	var mode *os.FileMode
	if m := r.URL.Query().Get("mode"); m != "" {
		v, err := strconv.ParseUint(m, 8, 32)
		if err != nil || v > 0o777 {
			writeErr(w, http.StatusBadRequest, "bad mode: want octal permissions, at most 0777")
			return
		}
		mode = new(os.FileMode)
		*mode = os.FileMode(v)
	}
	p, n, err := s.writeFile(path, mode, http.MaxBytesReader(w, r.Body, maxFileSize))
	if err != nil {
		writeFSErr(w, path, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"path": s.apiPath(p), "size": n})
}

// writeFile makes data the file that the API calls path, wholly or not at all.
// Without a mode it keeps that of the file that is there, or gets 0644. It
// returns where that is and how much was written.
func (s *Server) writeFile(path string, mode *os.FileMode, data io.Reader) (string, int64, error) {
	asked, err := s.resolve(path)
	if err != nil {
		return "", 0, &badFile{err.Error()}
	}
	p := s.behindLink(asked)
	perm := os.FileMode(0o644)
	old, err := os.Stat(p)
	if err == nil {
		// The rename below would put a plain file in place of a device.
		if msg := notRegular(old); msg != "" {
			return "", 0, &badFile{msg}
		}
		perm = old.Mode().Perm() // overwriting a script keeps its x bit
	}
	if mode != nil {
		perm = *mode
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return "", 0, err
	}
	tmp, err := os.CreateTemp(filepath.Dir(p), ".safepit-write-*")
	if err != nil {
		return "", 0, err
	}
	n, err := copyFile(tmp, data)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil && old != nil {
		keepOwner(tmp.Name(), old)
	}
	if err == nil {
		err = os.Chmod(tmp.Name(), perm)
	}
	if err == nil {
		err = os.Rename(tmp.Name(), p)
	}
	if err != nil {
		os.Remove(tmp.Name())
		return "", 0, err
	}
	return asked, n, nil
}

func (s *Server) handleDeleteFile(w http.ResponseWriter, r *http.Request) {
	p, err := s.resolve(r.URL.Query().Get("path"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if p == s.cfg.Root {
		writeErr(w, http.StatusBadRequest, "refusing to delete the root")
		return
	}
	if err := os.RemoveAll(p); err != nil {
		writeFSErr(w, r.URL.Query().Get("path"), err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleListFiles(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query().Get("path")
	if q == "" {
		q = "."
	}
	p, err := s.resolve(q)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	out, err := s.list(p)
	if err != nil {
		writeFSErr(w, r.URL.Query().Get("path"), err)
		return
	}
	if r.URL.Query().Get("tree") == "1" {
		s.listBelow(p, out)
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) list(p string) ([]proto.TreeEntry, error) {
	entries, err := os.ReadDir(p)
	if err != nil {
		return nil, err
	}
	out := make([]proto.TreeEntry, 0, len(entries))
	for _, e := range entries {
		info, err := e.Info()
		if err != nil {
			continue
		}
		out = append(out, proto.TreeEntry{FileEntry: proto.FileEntry{
			Name:    e.Name(),
			Path:    s.apiPath(filepath.Join(p, e.Name())),
			Size:    info.Size(),
			Mode:    info.Mode().String(),
			IsDir:   e.IsDir(),
			ModTime: info.ModTime(),
		}})
	}
	return out, nil
}

// decodeJSON reads a request body into v, or answers why it can't.
func decodeJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxJSONBody)).Decode(v)
	switch {
	case err == nil:
		return true
	case errors.As(err, new(*http.MaxBytesError)):
		writeErr(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("request body is over the %d MiB limit", maxJSONBody>>20))
	default:
		writeErr(w, http.StatusBadRequest, "bad json: "+err.Error())
	}
	return false
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, proto.Error{Error: msg})
}

// writeFSErr answers a failed file operation. The reason names the path that
// was asked for: the error's own may be a temporary file or, on the local
// runtime, a path of the host.
func writeFSErr(w http.ResponseWriter, path string, err error) {
	if bad := (*badFile)(nil); errors.As(err, &bad) {
		writeErr(w, http.StatusBadRequest, bad.msg)
		return
	}
	if errors.As(err, new(*http.MaxBytesError)) {
		writeErr(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("file is over the %d MiB limit", maxFileSize>>20))
		return
	}
	reason := err
	if pe := (*os.PathError)(nil); errors.As(err, &pe) {
		reason = pe.Err
	} else if le := (*os.LinkError)(nil); errors.As(err, &le) {
		reason = le.Err
	}
	code := http.StatusInternalServerError
	switch {
	case errors.Is(err, os.ErrNotExist):
		code = http.StatusNotFound
	case errors.Is(err, os.ErrPermission), errors.Is(err, syscall.EROFS):
		code = http.StatusForbidden
	case errors.Is(err, io.ErrUnexpectedEOF): // the upload was cut
		code = http.StatusBadRequest
	default:
		// A path that can't be used is the caller's mistake, not a failure here.
		for _, e := range []syscall.Errno{
			syscall.ENOTDIR, syscall.EISDIR, syscall.EEXIST, syscall.ELOOP,
			syscall.ENAMETOOLONG, syscall.EINVAL, syscall.EILSEQ, syscall.EBUSY,
		} {
			if errors.Is(err, e) {
				code = http.StatusBadRequest
			}
		}
	}
	if len(path) > 256 {
		path = path[:256] + "..."
	}
	writeErr(w, code, fmt.Sprintf("%q: %v", path, reason))
}
