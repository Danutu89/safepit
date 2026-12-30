package guest

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/servicelink"
	"github.com/Danutu89/safepit/internal/transport"
)

// Services of the host. For each one the agent listens on a Unix socket, and on
// a loopback port if asked, and links every connection to the node, which knows
// where the service is and whether this sandbox may use it. The listeners are in
// the agent, so a paused or hibernated sandbox wakes with them.

// serviceDialFor is how long a connection waits for the node: it may be starting
// again, or not listen yet for a sandbox that just woke.
const serviceDialFor = 5 * time.Second

type services struct {
	mu  sync.Mutex
	now map[string]*service // by name
}

// service is one that programs can connect to.
type service struct {
	proto.SandboxService
	upstream string
	log      *slog.Logger
	path     string // on the filesystem of the agent
	sock     fs.FileInfo
	lns      []net.Listener

	ctx    context.Context
	cancel context.CancelFunc
	mu     sync.Mutex
	conns  map[net.Conn]struct{} // nil once it is closed
}

// handlePutServices makes the services of the request those of the sandbox. The
// ones that are there already keep their connections.
func (s *Server) handlePutServices(w http.ResponseWriter, r *http.Request) {
	var req proto.GuestServicesRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if err := proto.CheckServices(req.Services); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.services.set(req, s.cfg.Root, s.log); err != nil {
		writeErr(w, http.StatusConflict, err.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (l *services) set(req proto.GuestServicesRequest, root string, log *slog.Logger) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	keep := map[string]*service{}
	var fresh []proto.SandboxService
	for _, want := range req.Services {
		if have := l.now[want.Name]; have != nil && have.SandboxService == want && have.upstream == req.Upstream && have.there() {
			keep[want.Name] = have
			continue
		}
		fresh = append(fresh, want)
	}
	// Those that go first: another one may want their path or port.
	for name, have := range l.now {
		if keep[name] == nil {
			have.close()
		}
	}
	l.now = keep
	var errs []error
	for _, want := range fresh {
		sv, err := openService(want, req.Upstream, root, log)
		if err != nil {
			errs = append(errs, fmt.Errorf("service %s: %w", want.Name, err))
			continue
		}
		l.now[want.Name] = sv
	}
	return errors.Join(errs...)
}

func (l *services) close() {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, sv := range l.now {
		sv.close()
	}
	l.now = nil
}

func openService(want proto.SandboxService, upstream, root string, log *slog.Logger) (*service, error) {
	sv := &service{SandboxService: want, upstream: upstream, log: log, path: filepath.Join(root, want.Path), conns: map[net.Conn]struct{}{}}
	sv.ctx, sv.cancel = context.WithCancel(context.Background())
	if err := sv.listen(); err != nil {
		sv.close()
		return nil, err
	}
	for _, ln := range sv.lns {
		go sv.serve(ln)
	}
	return sv, nil
}

func (sv *service) listen() error {
	if err := os.MkdirAll(filepath.Dir(sv.path), 0o755); err != nil {
		return err
	}
	switch st, err := os.Lstat(sv.path); {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return err
	case st.Mode().Type() != fs.ModeSocket:
		return fmt.Errorf("%s is there and is no socket", sv.Path)
	default: // of an earlier run, or in the image
		if err := os.Remove(sv.path); err != nil {
			return err
		}
	}
	ln, err := net.Listen("unix", sv.path)
	if err != nil {
		return err
	}
	sv.lns = append(sv.lns, ln)
	ln.(*net.UnixListener).SetUnlinkOnClose(false) // close looks first whose it is
	// Whoever runs in the sandbox may use it, as on the host.
	if err := os.Chmod(sv.path, 0o666); err != nil {
		return err
	}
	if sv.sock, err = os.Lstat(sv.path); err != nil {
		return err
	}
	if sv.TCPPort != 0 {
		ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(sv.TCPPort)))
		if err != nil {
			return err
		}
		sv.lns = append(sv.lns, ln)
	}
	return nil
}

// there reports whether the socket is still at its path.
func (sv *service) there() bool {
	st, err := os.Lstat(sv.path)
	return err == nil && sv.sock != nil && os.SameFile(st, sv.sock)
}

func (sv *service) serve(ln net.Listener) {
	for {
		c, err := ln.Accept()
		if errors.Is(err, net.ErrClosed) {
			return
		}
		if err != nil { // too many open files, for one
			time.Sleep(10 * time.Millisecond)
			continue
		}
		go sv.link(c)
	}
}

func (sv *service) link(app net.Conn) {
	defer app.Close()
	if !sv.track(app) {
		return
	}
	defer sv.untrack(app)
	up, err := sv.dial()
	if err != nil {
		if tc, ok := app.(*net.TCPConn); ok {
			_ = tc.SetLinger(0)
		}
		sv.log.Warn("a service of the host does not answer", "service", sv.Name, "err", err)
		return
	}
	defer up.Close()
	if !sv.track(up) {
		return
	}
	defer sv.untrack(up)
	_ = servicelink.Join(app, up)
}

// dial connects to the node, again and again for a while.
func (sv *service) dial() (net.Conn, error) {
	ctx, cancel := context.WithTimeout(sv.ctx, serviceDialFor)
	defer cancel()
	for wait := 5 * time.Millisecond; ; wait = min(2*wait, 100*time.Millisecond) {
		c, err := transport.Dial(ctx, sv.upstream)
		if err == nil {
			if err = servicelink.WriteName(c, sv.Name); err == nil {
				return c, nil
			}
			c.Close()
		}
		select {
		case <-ctx.Done():
			return nil, err
		case <-time.After(wait):
		}
	}
}

func (sv *service) track(c net.Conn) bool {
	sv.mu.Lock()
	defer sv.mu.Unlock()
	if sv.conns == nil {
		return false
	}
	sv.conns[c] = struct{}{}
	return true
}

func (sv *service) untrack(c net.Conn) {
	sv.mu.Lock()
	defer sv.mu.Unlock()
	delete(sv.conns, c)
}

func (sv *service) close() {
	sv.cancel()
	for _, ln := range sv.lns {
		ln.Close()
	}
	if sv.there() {
		_ = os.Remove(sv.path)
	}
	sv.mu.Lock()
	defer sv.mu.Unlock()
	for c := range sv.conns {
		c.Close()
	}
	sv.conns = nil
}
