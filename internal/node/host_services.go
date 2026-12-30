package node

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Danutu89/safepit/internal/guest"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
	"github.com/Danutu89/safepit/internal/servicelink"
)

// Services of the host in sandboxes. A sandbox has names (runtime.Spec.Services),
// and the node a table that says where each one is and which owners may use it. It
// comes from the gateway, at once when it changes and otherwise with a heartbeat,
// and is kept in the state directory: connections work again after a restart also
// while the gateway is away. The table is looked at for every connection, so what
// is taken out of it is gone from the sandboxes too.

const (
	servicesFile = "host-services.json"
	// maxServiceConns bounds the connections of one sandbox to its services, all
	// together: less than the 151 that MySQL has for everybody. The next ones are
	// closed at once: one that waits looks like a server that hangs.
	maxServiceConns = 128
	// serviceHello is for the guest to say which service it wants.
	serviceHello = 10 * time.Second
	// serviceDial is for the service to take a connection.
	serviceDial = 5 * time.Second
	// refusalEvery is how often a sandbox gets a line in the log for connections
	// that failed.
	refusalEvery = 10 * time.Second
)

// serviceTable is the table that a node has, and where it keeps it.
type serviceTable struct {
	mu   sync.RWMutex
	t    proto.HostServiceTable
	path string // "" keeps nothing

	// The open connections of all sandboxes, by service and by its users.
	openMu sync.Mutex
	open   map[serviceUser]int
}

// serviceUser is an owner who uses a service; "" stands for all of them.
type serviceUser struct{ service, owner string }

// take counts a connection of owner to s, unless that is one too many. The
// caller calls release when it ends. A login of the service can't do this: what
// fills up its connections needs none.
func (t *serviceTable) take(s proto.HostSocket, owner string) (release func(), full string) {
	all, own := serviceUser{service: s.Name}, serviceUser{s.Name, owner}
	t.openMu.Lock()
	defer t.openMu.Unlock()
	switch {
	case s.MaxConnections > 0 && t.open[all] >= s.MaxConnections:
		return nil, "the service has as many connections as it may on this node"
	case s.MaxConnectionsPerOwner > 0 && t.open[own] >= s.MaxConnectionsPerOwner:
		return nil, "the owner has as many connections to the service as they may on this node"
	}
	if t.open == nil {
		t.open = map[serviceUser]int{}
	}
	t.open[all]++
	t.open[own]++
	return func() {
		t.openMu.Lock()
		defer t.openMu.Unlock()
		for _, u := range []serviceUser{all, own} {
			if t.open[u]--; t.open[u] == 0 {
				delete(t.open, u)
			}
		}
	}, ""
}

func (t *serviceTable) rev() int64 {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.t.Rev
}

func (t *serviceTable) find(owner, name string) proto.HostSocket {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.t.For(owner, name)
}

func (t *serviceTable) socket(owner, name string) string { return t.find(owner, name).Socket }

func (n *Node) loadServices() {
	if n.cfg.StateDir == "" || n.records.err != nil {
		return
	}
	n.services.path = filepath.Join(n.cfg.StateDir, servicesFile)
	b, err := os.ReadFile(n.services.path)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	var t proto.HostServiceTable
	if err == nil {
		err = json.NewDecoder(bytes.NewReader(b)).Decode(&t)
	}
	if err != nil {
		n.log.Warn("the services of the host are unknown until the gateway says them", "err", err)
		return
	}
	n.services.t = t
}

// setServices takes a table of the gateway and closes the connections that it
// doesn't allow. One that is older than what the node has comes late, unless the
// gateway knew that: asked is the Rev it was told, and then its store went back
// to a copy.
func (n *Node) setServices(t *proto.HostServiceTable, asked int64) {
	if t == nil {
		return
	}
	s := &n.services
	s.mu.Lock()
	if t.Rev <= s.t.Rev && t.Rev >= asked {
		s.mu.Unlock()
		return
	}
	changed := !reflect.DeepEqual(s.t, *t)
	s.t = *t
	if changed && s.path != "" {
		b, err := json.Marshal(t)
		if err == nil {
			err = writeDurable(s.path, b, os.Rename)
		}
		if err != nil {
			n.log.Warn("the services of the host are not kept for the next start", "err", err)
		}
	}
	s.mu.Unlock()
	if !changed {
		return
	}
	n.mu.Lock()
	es := make([]*entry, 0, len(n.sbx))
	for _, e := range n.sbx {
		es = append(es, e)
	}
	n.mu.Unlock()
	for _, e := range es {
		if h := e.services.Load(); h != nil {
			h.recheck()
		}
	}
}

func (n *Node) handlePutServices(w http.ResponseWriter, r *http.Request) {
	var t proto.HostServiceTable
	if !readBody(w, r, 8<<20, &t) {
		return
	}
	n.setServices(&t, 0)
	w.WriteHeader(http.StatusNoContent)
}

// takeServices is what a sandbox keeps of the services in a request.
func (n *Node) takeServices(s *proto.NodeServices) (*proto.NodeServices, error) {
	if s == nil || len(s.Services) == 0 {
		return nil, nil
	}
	if err := proto.CheckServices(s.Services); err != nil {
		return nil, publicError("services: " + err.Error())
	}
	if _, ok := n.cfg.Runtime.(runtime.ServiceBinder); !ok {
		return nil, publicError("the runtime of this node has no host services")
	}
	n.setServices(s.Table, 0)
	return &proto.NodeServices{Owner: s.Owner, Services: s.Services}, nil
}

// serviceHost is the host's end of the services of one VM.
type serviceHost struct {
	ln       net.Listener
	upstream string
	sandbox  string
	owner    string
	names    map[string]bool
	table    *serviceTable
	log      *slog.Logger

	places chan struct{}
	active atomic.Int64 // when data last went through, in unix nanoseconds

	mu      sync.Mutex
	conns   map[*serviceConn]struct{} // nil once it is closed
	refused time.Time                 // the last line in the log
}

type serviceConn struct {
	name, socket string
	link, host   net.Conn
}

// openServices listens for the connections of e's guest to its services. It
// needs the VM of e. Caller holds e.op, or e is nobody's yet.
func (n *Node) openServices(e *entry) (*serviceHost, error) {
	if h := e.services.Load(); h != nil {
		return h, nil
	}
	b, ok := n.cfg.Runtime.(runtime.ServiceBinder)
	if !ok {
		return nil, errors.New("the runtime has no host services")
	}
	ln, upstream, err := b.ServiceListen(e.vm())
	if err != nil {
		return nil, err
	}
	h := &serviceHost{ln: ln, upstream: upstream, sandbox: e.id, owner: e.spec.Services.Owner, names: map[string]bool{},
		table: &n.services, log: n.log, places: make(chan struct{}, maxServiceConns), conns: map[*serviceConn]struct{}{}}
	for _, s := range e.spec.Services.Services {
		h.names[s.Name] = true
	}
	e.services.Store(h)
	go h.serve()
	return h, nil
}

// giveServices opens the services of e and tells its guest about them. Caller
// holds e.op, or e is nobody's yet.
func (n *Node) giveServices(ctx context.Context, e *entry, limit time.Duration) error {
	if e.spec.Services == nil {
		return nil
	}
	h, err := n.openServices(e)
	if err != nil {
		return fmt.Errorf("node: services: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	err = e.guestCli.PutServices(ctx, proto.GuestServicesRequest{Upstream: h.upstream, Services: e.spec.Services.Services})
	var se *guest.StatusError
	switch {
	case errors.As(err, &se) && se.Code == http.StatusNotFound:
		return publicError("the template of this sandbox is too old for host services: update it")
	case errors.As(err, &se) && se.Code == http.StatusConflict:
		return publicError("services: " + brief(se.Message))
	case err != nil:
		return fmt.Errorf("node: services: %w", err)
	}
	return nil
}

// dropServices takes the services of the sandbox in a snapshot away from a guest
// that was made from it, unless it has its own. They would lead nowhere.
func (n *Node) dropServices(ctx context.Context, e *entry) {
	if e.spec.Services != nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, guestCallTimeout)
	defer cancel()
	err := e.guestCli.PutServices(ctx, proto.GuestServicesRequest{})
	var se *guest.StatusError
	if err != nil && !(errors.As(err, &se) && se.Code == http.StatusNotFound) { // too old to have any
		n.log.Warn("a sandbox has sockets of services from its snapshot", "sandbox", e.id, "err", err)
	}
}

func (e *entry) closeServices() {
	if h := e.services.Swap(nil); h != nil {
		h.close()
	}
}

func (h *serviceHost) serve() {
	for {
		c, err := h.ln.Accept()
		if errors.Is(err, net.ErrClosed) {
			return
		}
		if err != nil { // too many open files, for one
			time.Sleep(10 * time.Millisecond)
			continue
		}
		select {
		case h.places <- struct{}{}:
			go func() {
				defer func() { <-h.places }()
				h.link(c)
			}()
		default:
			c.Close()
			h.refuse("too many connections", "limit", maxServiceConns)
		}
	}
}

// link serves one connection. The guest is not trusted: it may say any name, or
// nothing.
func (h *serviceHost) link(link net.Conn) {
	c := &serviceConn{link: link}
	defer link.Close()
	if !h.track(c) {
		return
	}
	defer h.untrack(c)
	name, err := servicelink.ReadName(link, serviceHello)
	if err != nil {
		return
	}
	var service proto.HostSocket
	if h.names[name] {
		service = h.table.find(h.owner, name)
	}
	socket := service.Socket
	if socket == "" {
		h.refuse("not one of its services", "service", clip(name))
		return
	}
	release, full := h.table.take(service, h.owner)
	if full != "" {
		h.refuse(full, "service", name, "owner", h.owner)
		return
	}
	defer release()
	ctx, cancel := context.WithTimeout(context.Background(), serviceDial)
	host, err := servicelink.DialHost(ctx, socket)
	cancel()
	if err != nil {
		h.refuse("the service does not answer", "service", name, "err", err)
		return
	}
	defer host.Close()
	h.mu.Lock()
	c.name, c.socket, c.host = name, socket, host
	gone := h.conns == nil
	h.mu.Unlock()
	// The table may have changed since: recheck saw nothing of this one.
	if gone || h.table.socket(h.owner, name) != socket {
		return
	}
	_ = servicelink.Join(&activeConn{host, &h.active}, link)
}

// activeConn notes when something last went through it.
type activeConn struct {
	net.Conn
	at *atomic.Int64
}

func (c *activeConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	if n > 0 {
		c.at.Store(time.Now().UnixNano())
	}
	return n, err
}

func (c *activeConn) Write(b []byte) (int, error) {
	n, err := c.Conn.Write(b)
	if n > 0 {
		c.at.Store(time.Now().UnixNano())
	}
	return n, err
}

func (c *activeConn) CloseWrite() error {
	if cw, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return nil
}

// noteServices counts what e said to its services, or they to it, as work: one
// that is paused in the middle of a transaction holds its locks. Caller holds
// e.op.
func (e *entry) noteServices() {
	if h := e.services.Load(); h != nil {
		if at := h.active.Load(); at > e.busyAt.Load() {
			e.busyAt.Store(at)
		}
	}
}

func (h *serviceHost) track(c *serviceConn) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.conns == nil {
		return false
	}
	h.conns[c] = struct{}{}
	return true
}

func (h *serviceHost) untrack(c *serviceConn) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.conns, c)
}

func (c *serviceConn) close() {
	c.link.Close()
	if c.host != nil {
		c.host.Close()
	}
}

// recheck closes the connections that the table does not allow any more, or not
// to that socket.
func (h *serviceHost) recheck() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for c := range h.conns {
		if c.host != nil && h.table.socket(h.owner, c.name) != c.socket {
			c.close()
		}
	}
}

func (h *serviceHost) close() {
	h.ln.Close()
	h.mu.Lock()
	defer h.mu.Unlock()
	for c := range h.conns {
		c.close()
	}
	h.conns = nil
}

func (h *serviceHost) refuse(why string, args ...any) {
	h.mu.Lock()
	quiet := time.Since(h.refused) < refusalEvery
	if !quiet {
		h.refused = time.Now()
	}
	h.mu.Unlock()
	if !quiet {
		h.log.Warn("a connection to a host service was refused: "+why, append([]any{"sandbox", h.sandbox}, args...)...)
	}
}

// clip is for the log, of what a guest said.
func clip(s string) string { return fmt.Sprintf("%.64q", s) }
