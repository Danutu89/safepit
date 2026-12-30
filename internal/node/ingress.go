package node

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/user"
	"path/filepath"
	goruntime "runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/ptywire"
)

// A sandbox can have a Unix socket on this machine that leads to one of its
// ports (proto.IngressRequest), for a reverse proxy that runs here. The node
// passes the bytes on as they are, over the TCP tunnel of the guest agent, and
// needs no gateway for that. A connection is a call like any other: it wakes the
// sandbox, and while it is open the sandbox isn't idle.
//
//	<Dir>/<name>.sock                        the socket
//	<StateDir>/ingress-routes/<name>.json    where it leads, for the next process
//
// The name is the id of the sandbox that the socket was made for. Where it leads
// is something else (ingressTarget): that can change while the socket and its
// path stay.

const (
	// DefaultIngressConns is how many connections one socket has at most.
	DefaultIngressConns = 1024

	ingressRoutesName = "ingress-routes"
	ingressSuffix     = ".sock"

	// ingressDial is how long the guest has to connect to the port.
	ingressDial = 15 * time.Second
	// ingressPong is how often the guest hears that this side is there. It gives
	// up after 60 seconds without.
	ingressPong = 15 * time.Second
	// ingressGone is how often a client that has sent all is checked for having
	// left, and ingressGrace how long the port then still has to read what it
	// sent: how far it got can't be seen from here.
	ingressGone  = time.Second
	ingressGrace = time.Minute
)

// IngressConfig says where the sockets of the sandboxes are and who gets in.
type IngressConfig struct {
	// Dir is the directory for the sockets; without one there are none.
	Dir string
	// OwnDir: the directory is the node's own, which sets its mode and group. Any
	// other one is made if it isn't there, and else has to be right already.
	OwnDir bool
	// Group, a name or a number, may connect. "" is only the node's user.
	Group string
	// Mode of the sockets; 0 is 0660 with a Group and 0600 without.
	Mode fs.FileMode
	// MaxConns bounds the open connections of each socket (0 = DefaultIngressConns).
	MaxConns int
}

// maxSocketPath is the longest path a Unix socket can have here.
const maxSocketPath = len(syscall.RawSockaddrUnix{}.Path) - 1

// ingressName is as long as the id of a sandbox.
const ingressName = "sb0123456789abcdef"

// Check returns why this can't work, and makes the directory.
func (c IngressConfig) Check() error {
	_, err := c.prepare()
	return err
}

// prepare returns the id of the group, -1 without one.
func (c IngressConfig) prepare() (gid int, err error) {
	if c.Dir == "" {
		return 0, errors.New("there is no directory for ingress sockets")
	}
	if !filepath.IsAbs(c.Dir) {
		return 0, fmt.Errorf("%s: the directory for ingress sockets must be an absolute path", c.Dir)
	}
	if over := len(filepath.Join(c.Dir, ingressName+ingressSuffix)) - maxSocketPath; over > 0 {
		return 0, fmt.Errorf("%s: the path is %d bytes too long for the ingress sockets in it: use a shorter --ingress-dir", c.Dir, over)
	}
	if c.MaxConns < 0 {
		return 0, errors.New("the most connections of an ingress socket can't be negative")
	}
	if gid, err = lookupGroup(c.Group); err != nil {
		return 0, err
	}
	switch m := c.mode(); {
	case m&^0o660 != 0:
		return 0, fmt.Errorf("mode %#o for ingress sockets: only the owner and the group may have rights, to read and write", m)
	case m&0o600 != 0o600:
		return 0, fmt.Errorf("mode %#o for ingress sockets: the owner needs to read and write", m)
	case gid < 0 && m&0o060 != 0:
		return 0, fmt.Errorf("mode %#o for ingress sockets gives rights to a group, and none is set (--ingress-group)", m)
	case gid >= 0 && m&0o020 == 0:
		return 0, fmt.Errorf("mode %#o for ingress sockets: without the right to write, the group can't connect", m)
	}
	return gid, c.prepareDir(gid)
}

func (c IngressConfig) mode() fs.FileMode {
	switch {
	case c.Mode != 0:
		return c.Mode
	case c.Group != "":
		return 0o660
	}
	return 0o600
}

func lookupGroup(name string) (int, error) {
	if name == "" {
		return -1, nil
	}
	if n, err := strconv.ParseUint(name, 10, 31); err == nil {
		return int(n), nil
	}
	g, err := user.LookupGroup(name)
	if err != nil {
		return 0, fmt.Errorf("the group for ingress sockets: %w", err)
	}
	return strconv.Atoi(g.Gid)
}

// prepareDir sees to it that nobody else can get to a socket, whatever its mode
// is for the moment between its creation and chmod.
func (c IngressConfig) prepareDir(gid int) error {
	want := fs.FileMode(0o700)
	if gid >= 0 {
		want = 0o750
	}
	set := c.OwnDir
	if err := os.MkdirAll(filepath.Dir(c.Dir), 0o755); err != nil {
		return err
	}
	if err := os.Mkdir(c.Dir, 0o700); err == nil {
		set = true
	} else if !errors.Is(err, fs.ErrExist) {
		return err
	}
	fi, err := os.Lstat(c.Dir)
	if err != nil {
		return err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || !fi.IsDir() {
		return fmt.Errorf("%s: not a directory", c.Dir)
	}
	if int(st.Uid) != os.Geteuid() {
		return fmt.Errorf("%s: it belongs to another user", c.Dir)
	}
	if set {
		// The group first: the one from before must not get the new rights.
		if gid >= 0 && int(st.Gid) != gid {
			if err := os.Chown(c.Dir, -1, gid); err != nil {
				return err
			}
		}
		return os.Chmod(c.Dir, want)
	}
	perm := fi.Mode().Perm()
	if perm&0o027 != 0 || gid >= 0 && (int(st.Gid) != gid || perm&0o010 == 0) {
		fix := fmt.Sprintf("chmod %04o %s", want, c.Dir)
		if gid >= 0 {
			fix = fmt.Sprintf("chgrp %s %s && %s", c.Group, c.Dir, fix)
		}
		return fmt.Errorf("%s has mode %04o and group %d: ingress sockets need a directory that only their group can enter (%s)", c.Dir, perm, st.Gid, fix)
	}
	return nil
}

// blockedDir returns a directory above dir that the group gid can't pass, "" if
// there is none. It doesn't know about access lists.
func blockedDir(dir string, gid int) string {
	for {
		up := filepath.Dir(dir)
		if up == dir {
			return ""
		}
		dir = up
		fi, err := os.Stat(dir)
		if err != nil {
			return ""
		}
		st, ok := fi.Sys().(*syscall.Stat_t)
		if ok && fi.Mode()&0o001 == 0 && (int(st.Gid) != gid || fi.Mode()&0o010 == 0) {
			return dir
		}
	}
}

// ingress is all of a node's.
type ingress struct {
	grace   time.Duration // ingressGrace; shorter in tests
	warnDir sync.Once
	mu      sync.Mutex
	routes  map[*ingressRoute]struct{}
	stopped bool
}

// ingressTarget is where a socket leads. It never changes; a route gets another
// one.
type ingressTarget struct {
	Sandbox string `json:"sandbox"`
	Port    int    `json:"port"`
}

// savedIngress is the file of a route.
type savedIngress struct {
	Socket string `json:"socket"`
	ingressTarget
}

// ingressRoute is one socket.
type ingressRoute struct {
	name, path string
	// target is where new connections go. Those that are open stay where they are.
	target atomic.Pointer[ingressTarget]
	max    int
	warned atomic.Int64 // when a connection was last complained about

	mu     sync.Mutex
	ln     *net.UnixListener // nil if it can't be opened
	conns  map[*net.UnixConn]struct{}
	closed bool
}

// view is nil without a route.
func (r *ingressRoute) view() *proto.Ingress {
	if r == nil {
		return nil
	}
	return &proto.Ingress{Port: r.target.Load().Port, Socket: r.path}
}

// cut ends the open connections; new ones may come.
func (r *ingressRoute) cut() {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for c := range r.conns {
		c.Close()
	}
}

// close ends the route in this process, with its connections and its socket.
func (r *ingressRoute) close() error {
	r.mu.Lock()
	r.closed = true
	ln := r.ln
	r.ln = nil
	r.mu.Unlock()
	r.cut()
	if ln == nil {
		return nil
	}
	ln.Close()
	return removeSocket(r.path)
}

// take counts c, and reports false when there is no place for it.
func (r *ingressRoute) take(c *net.UnixConn) (ok, full bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return false, false
	}
	if len(r.conns) >= r.max {
		return false, true
	}
	r.conns[c] = struct{}{}
	return true, false
}

func (r *ingressRoute) drop(c *net.UnixConn) {
	c.Close()
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.conns, c)
}

// removeSocket removes what was left at path, if it is a socket.
func removeSocket(path string) error {
	fi, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if fi.Mode().Type() != fs.ModeSocket {
		return fmt.Errorf("%s: not a socket", path)
	}
	return os.Remove(path)
}

// openIngress gives a new sandbox its socket, if it is to have one. Caller holds
// e.op.
func (n *Node) openIngress(e *entry, req *proto.IngressRequest) error {
	if req == nil {
		return nil
	}
	if req.Port < 1 || req.Port > 65535 || !validRecordID(e.id) {
		return publicError("ingress: bad port or sandbox id")
	}
	r := n.newRoute(e.id, ingressTarget{Sandbox: e.id, Port: req.Port})
	// The file first: whatever happens from here on, the next process knows of the
	// socket.
	err := n.saveRoute(r)
	if err == nil {
		err = n.listenIngress(r)
	}
	if err != nil {
		n.log.Error("a sandbox can't have its ingress socket", "sandbox", e.id, "err", err)
		n.forgetRoute(r)
		return conflictError("this node can't open ingress sockets; its log says why")
	}
	e.ingress.Store(r)
	return nil
}

func (n *Node) newRoute(name string, to ingressTarget) *ingressRoute {
	r := &ingressRoute{name: name, path: filepath.Join(n.cfg.Ingress.Dir, name+ingressSuffix), max: n.cfg.Ingress.MaxConns, conns: map[*net.UnixConn]struct{}{}}
	if r.max <= 0 {
		r.max = DefaultIngressConns
	}
	r.target.Store(&to)
	return r
}

// listenIngress opens the socket of r and serves it.
func (n *Node) listenIngress(r *ingressRoute) error {
	c := n.cfg.Ingress
	gid, err := c.prepare()
	if err != nil {
		return err
	}
	if gid >= 0 {
		n.ingress.warnDir.Do(func() {
			if dir := blockedDir(c.Dir, gid); dir != "" {
				n.log.Warn("the group of --ingress-group can't get to the ingress sockets: it may not enter a directory above them; use another --ingress-dir", "group", c.Group, "dir", dir)
			}
		})
	}
	if err := removeSocket(r.path); err != nil {
		return err
	}
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: r.path, Net: "unix"})
	if err != nil {
		return err
	}
	ln.SetUnlinkOnClose(false) // close does it, in its own time
	if gid >= 0 {
		err = os.Lchown(r.path, -1, gid)
	}
	if err == nil {
		err = os.Chmod(r.path, c.mode())
	}
	n.ingress.mu.Lock()
	defer n.ingress.mu.Unlock()
	if err == nil && n.ingress.stopped {
		err = errClosing
	}
	if err != nil {
		ln.Close()
		return errors.Join(err, removeSocket(r.path))
	}
	if n.ingress.routes == nil {
		n.ingress.routes = map[*ingressRoute]struct{}{}
	}
	n.ingress.routes[r] = struct{}{}
	r.ln = ln
	go n.serveIngress(r, ln)
	return nil
}

// dropIngress removes the socket of a sandbox that ends. Caller holds e.op.
func (n *Node) dropIngress(e *entry) {
	r := e.ingress.Swap(nil)
	if r == nil {
		return
	}
	n.ingress.mu.Lock()
	delete(n.ingress.routes, r)
	n.ingress.mu.Unlock()
	if err := r.close(); err != nil {
		n.log.Warn("the ingress socket of a sandbox that ended is still there", "sandbox", e.id, "err", err)
	}
	n.forgetRoute(r)
}

// stopIngress closes all sockets of a node that stops. Their files stay for the
// next process, but for those of the sandboxes that end with this one.
func (n *Node) stopIngress() {
	n.ingress.mu.Lock()
	n.ingress.stopped = true
	routes := n.ingress.routes
	n.ingress.routes = nil
	n.ingress.mu.Unlock()
	for r := range routes {
		if err := r.close(); err != nil {
			n.log.Warn("an ingress socket is still there", "socket", r.path, "err", err)
		}
	}
}

// ---- On disk ----

func (n *Node) routePath(name string) string {
	return filepath.Join(filepath.Dir(n.records.dir), ingressRoutesName, name+".json")
}

func (n *Node) saveRoute(r *ingressRoute) error {
	if n.records == nil {
		return nil // nothing outlives this process
	}
	b, err := json.Marshal(savedIngress{Socket: r.path, ingressTarget: *r.target.Load()})
	if err != nil {
		return err
	}
	path := n.routePath(r.name)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return writeDurable(path, b, os.Rename)
}

func (n *Node) forgetRoute(r *ingressRoute) {
	if n.records == nil {
		return
	}
	if err := os.Remove(n.routePath(r.name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		n.log.Warn("the record of an ingress socket is still there", "socket", r.path, "err", err)
	}
}

// findIngress opens the sockets of the sandboxes that New took back, and removes
// those that a killed node left of the others.
func (n *Node) findIngress() {
	if n.records == nil || n.records.err != nil {
		return
	}
	dir := filepath.Dir(n.routePath("x"))
	files, err := os.ReadDir(dir)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			n.log.Warn("can't read which ingress sockets the sandboxes have", "dir", dir, "err", err)
		}
		return
	}
	for _, f := range files {
		file := filepath.Join(dir, f.Name())
		name, ok := strings.CutSuffix(f.Name(), ".json")
		if !ok || !validRecordID(name) { // half-written
			_ = os.Remove(file)
			continue
		}
		var s savedIngress
		b, err := os.ReadFile(file)
		if err == nil {
			err = json.Unmarshal(b, &s)
		}
		if err != nil || !validRecordID(s.Sandbox) || s.Port < 1 || s.Port > 65535 || filepath.Base(s.Socket) != name+ingressSuffix {
			n.log.Error("an ingress socket is not opened again: its record can't be read", "record", file, "err", err)
			continue
		}
		r := n.newRoute(name, s.ingressTarget)
		if s.Socket != r.path { // the operator chose another directory
			if err := removeSocket(s.Socket); err != nil {
				n.log.Warn("an ingress socket is still in the directory from before", "socket", s.Socket, "err", err)
			}
		}
		e, here := n.get(s.Sandbox)
		if !here {
			if _, err := os.Stat(n.records.path(s.Sandbox, recordSuffix)); err == nil {
				continue // it sleeps, and its record couldn't be read; see loadHibernated
			}
			if err := removeSocket(r.path); err != nil {
				n.log.Warn("the ingress socket of a lost sandbox is still there", "socket", r.path, "err", err)
			}
			n.forgetRoute(r)
			continue
		}
		e.ingress.Store(r)
		if s.Socket != r.path {
			err = n.saveRoute(r)
		}
		if err = errors.Join(err, n.listenIngress(r)); err != nil {
			n.log.Error("a sandbox is back without its ingress socket", "sandbox", e.id, "socket", r.path, "err", err)
		}
	}
}

// ---- Connections ----

func (n *Node) serveIngress(r *ingressRoute, ln *net.UnixListener) {
	for {
		c, err := ln.AcceptUnix()
		if errors.Is(err, net.ErrClosed) {
			return
		}
		if err != nil { // out of file descriptors, for one
			r.warn(n.log, "an ingress socket can't take a connection", "err", err)
			time.Sleep(50 * time.Millisecond)
			continue
		}
		if ok, full := r.take(c); !ok {
			// At once, not left to wait: the proxy can tell its client.
			c.Close()
			if full {
				r.warn(n.log, "an ingress socket refuses connections: it has as many as it may (--ingress-max-conns)", "max", r.max)
			}
			continue
		}
		go func() {
			defer r.drop(c)
			n.relayIngress(r, c)
		}()
	}
}

// warn logs a trouble with connections, once a minute: whoever can connect can
// cause it as often as they like.
func (r *ingressRoute) warn(log *slog.Logger, msg string, args ...any) {
	now, last := time.Now().UnixNano(), r.warned.Load()
	if last != 0 && now-last < int64(time.Minute) || !r.warned.CompareAndSwap(last, now) {
		return
	}
	log.Warn(msg, append([]any{"sandbox", r.target.Load().Sandbox, "socket", r.path}, args...)...)
}

// relayIngress connects c to the port that r leads to, for as long as both are
// there. What goes wrong before that can only be said by closing c.
func (n *Node) relayIngress(r *ingressRoute, c *net.UnixConn) {
	to := r.target.Load()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	e, call, done, err := n.acquireCall(ctx, to.Sandbox)
	if err != nil {
		if !errors.Is(err, errPausedByUser) && !errors.Is(err, errSuspended) && !errors.Is(err, errRebuilding) && !errors.Is(err, errClosing) {
			r.warn(n.log, "a connection to an ingress socket did not get to its sandbox", "err", err)
		}
		return
	}
	defer done()
	late := time.AfterFunc(ingressDial, cancel)
	// Without a value it isn't sent. It says that a connection to the guest that
	// has died in the pool may be exchanged for a new one.
	again := http.Header{"Idempotency-Key": nil}
	g, err := ptywire.Dial(call, e.guestRT, "http://guest/v1/tcp/"+strconv.Itoa(to.Port), again, ptywire.TCPProtocol)
	var refused *ptywire.StatusError
	if errors.As(err, &refused) {
		refused.Response.Body.Close()
		if refused.Response.StatusCode == http.StatusNotFound {
			err = errors.New("its template is too old for ingress: update it")
		} else {
			err = fmt.Errorf("nothing answers on port %d in the sandbox", to.Port)
		}
	}
	if err == nil && !late.Stop() {
		g.Close()
		err = context.DeadlineExceeded
	}
	if err != nil {
		late.Stop()
		r.warn(n.log, "a connection to an ingress socket did not get to its port", "port", to.Port, "err", err)
		return
	}
	pumpIngress(c, g, ingressPong, n.ingress.grace)
}

// lockedFrames lets the client's data and the pongs share a connection.
type lockedFrames struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lockedFrames) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

// pumpIngress passes on what c and the guest's port send, each direction until
// its own end, and returns once both have ended or one side is gone.
func pumpIngress(c *net.UnixConn, g io.ReadWriteCloser, pong, grace time.Duration) {
	w := &lockedFrames{w: g}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		// Without waiting for the guest's pings: they come behind its data, which
		// isn't read while the client is slow. Nor may an answer hold up the
		// reading, when the port in turn waits for that before it reads.
		t := time.NewTicker(pong)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				if ptywire.Write(w, ptywire.Frame{Type: ptywire.TCPPong}) != nil {
					return
				}
			}
		}
	}()
	go func() {
		defer wg.Done()
		if err := ingressToGuest(c, w); err != nil {
			g.Close() // ends the other direction too
			return
		}
		t := time.NewTicker(ingressGone)
		defer t.Stop()
		var left time.Time
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				if left.IsZero() {
					if !hungUp(c) {
						continue
					}
					left = time.Now()
				}
				if time.Since(left) >= grace { // nobody waits for the answer
					g.Close()
					return
				}
			}
		}
	}()
	ingressToClient(g, c)
	close(stop)
	c.Close()
	g.Close()
	wg.Wait()
}

// ingressToGuest returns nil once the client has sent all and the guest knows.
func ingressToGuest(c io.Reader, w io.Writer) error {
	const head = 5 // type and length, as in ptywire.Append
	b := make([]byte, head+32<<10)
	b[0] = ptywire.TCPData
	for {
		k, err := c.Read(b[head:])
		if k > 0 {
			binary.BigEndian.PutUint32(b[1:], uint32(k))
			if _, err := w.Write(b[:head+k]); err != nil {
				return err
			}
		}
		if errors.Is(err, io.EOF) {
			return ptywire.Write(w, ptywire.Frame{Type: ptywire.TCPEnd})
		}
		if err != nil {
			return err
		}
	}
}

// ingressToClient returns once the guest closes the connection, which it does
// when both directions have ended, or one of the two breaks it.
func ingressToClient(g io.Reader, c *net.UnixConn) {
	for {
		f, err := ptywire.Read(g)
		if err != nil {
			return
		}
		switch f.Type {
		case ptywire.TCPData:
			_, err = c.Write(f.Data)
		case ptywire.TCPEnd:
			err = c.CloseWrite()
		case ptywire.TCPPing:
		default: // TCPError, or nothing that belongs here
			return
		}
		if err != nil {
			return
		}
	}
}

// hungUp reports whether the client has closed its end, and not only said that
// it sends no more. Other systems than Linux don't tell the two apart: there a
// client that left is noticed when the port sends something.
func hungUp(c *net.UnixConn) (gone bool) {
	if goruntime.GOOS != "linux" {
		return false
	}
	raw, err := c.SyscallConn()
	if err != nil {
		return true
	}
	if err := raw.Control(func(fd uintptr) {
		p := []unix.PollFd{{Fd: int32(fd)}}
		k, err := unix.Poll(p, 0)
		gone = err == nil && k > 0 && p[0].Revents&unix.POLLHUP != 0
	}); err != nil {
		return true
	}
	return gone
}
