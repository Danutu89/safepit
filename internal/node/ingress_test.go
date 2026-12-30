package node

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/ptywire"
)

// The guests of these tests are on this machine's loopback, so a server of the
// test stands for one in the sandbox.

// shortDir is a directory whose path leaves room for a socket.
func shortDir(t *testing.T) string {
	t.Helper()
	d, err := os.MkdirTemp("", "sping")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(d) })
	return d
}

func portOf(t *testing.T, addr string) int {
	t.Helper()
	_, p, err := net.SplitHostPort(strings.TrimPrefix(addr, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	port, _ := strconv.Atoi(p)
	return port
}

// tcpServer hands each connection to serve and returns its port.
func tcpServer(t *testing.T, serve func(c *net.TCPConn)) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				serve(c.(*net.TCPConn))
			}()
		}
	}()
	return portOf(t, ln.Addr().String())
}

func echoServer(t *testing.T) int {
	return tcpServer(t, func(c *net.TCPConn) { io.Copy(c, c) })
}

// withIngress makes a sandbox with a socket and returns its path.
func withIngress(t *testing.T, n *Node, id string, port int) string {
	t.Helper()
	s, err := n.Create(t.Context(), proto.NodeCreateRequest{ID: id, Template: "base", Ingress: &proto.IngressRequest{Port: port}})
	if err != nil {
		t.Fatal(err)
	}
	if s.Ingress == nil || s.Ingress.Port != port || s.Ingress.Socket != filepath.Join(n.cfg.Ingress.Dir, id+".sock") {
		t.Fatalf("ingress: %+v", s.Ingress)
	}
	return s.Ingress.Socket
}

func dialSocket(t *testing.T, path string) *net.UnixConn {
	t.Helper()
	c, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	c.SetDeadline(time.Now().Add(20 * time.Second))
	return c
}

// echoes says whether c leads to an echoServer.
func echoes(c net.Conn) error {
	if _, err := io.WriteString(c, "ping\n"); err != nil {
		return err
	}
	b := make([]byte, 5)
	if _, err := io.ReadFull(c, b); err != nil {
		return err
	}
	if string(b) != "ping\n" {
		return fmt.Errorf("got %q", b)
	}
	return nil
}

func wantEcho(t *testing.T, path string) {
	t.Helper()
	c := dialSocket(t, path)
	defer c.Close()
	if err := echoes(c); err != nil {
		t.Fatalf("through the socket: %v", err)
	}
}

// wantClosed fails unless the node closes c without an answer.
func wantClosed(t *testing.T, c net.Conn) {
	t.Helper()
	c.SetDeadline(time.Now().Add(10 * time.Second))
	b, err := io.ReadAll(c)
	if len(b) != 0 || errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("not closed: %q, %v", b, err)
	}
}

func await(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); !ok(); time.Sleep(2 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("still not: " + what)
		}
	}
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// Each side ends on its own, and all bytes arrive as they are.
func TestIngressHalfClose(t *testing.T) {
	n, _ := newHookNode(t, Config{Ingress: IngressConfig{Dir: shortDir(t)}})
	hash := withIngress(t, n, "sb1", tcpServer(t, func(c *net.TCPConn) {
		h := sha256.New()
		if _, err := io.Copy(h, c); err == nil {
			io.WriteString(c, hex.EncodeToString(h.Sum(nil)))
		}
	}))
	data := bytes.Repeat([]byte("\x00\x10\xffraw bytes\r\n"), 300_000)
	c := dialSocket(t, hash)
	if _, err := c.Write(data); err != nil {
		t.Fatal(err)
	}
	c.CloseWrite()
	got, err := io.ReadAll(c)
	if sum := sha256.Sum256(data); err != nil || string(got) != hex.EncodeToString(sum[:]) {
		t.Fatalf("got %q, %v", got, err)
	}

	late := make(chan string, 1)
	first := withIngress(t, n, "sb2", tcpServer(t, func(c *net.TCPConn) {
		io.WriteString(c, "banner")
		c.CloseWrite()
		b, _ := io.ReadAll(c)
		late <- string(b)
	}))
	c = dialSocket(t, first)
	if got, err := io.ReadAll(c); err != nil || string(got) != "banner" {
		t.Fatalf("got %q, %v", got, err)
	}
	io.WriteString(c, "after the end of the port")
	c.CloseWrite()
	if got := <-late; got != "after the end of the port" {
		t.Fatalf("the port got %q", got)
	}
}

// What a reverse proxy needs: connections that it keeps, answers that come as
// they are written, and WebSockets.
func TestIngressHTTP(t *testing.T) {
	var mu sync.Mutex
	conns := map[string]bool{}
	next := make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		conns[r.RemoteAddr] = true
		mu.Unlock()
		fmt.Fprint(w, r.Host, r.URL.Path)
	})
	mux.HandleFunc("/stream", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintln(w, "one")
		w.(http.Flusher).Flush()
		<-next
		fmt.Fprintln(w, "two")
	})
	mux.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
		c, rw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		defer c.Close()
		io.WriteString(c, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: "+r.Header.Get("Upgrade")+"\r\n\r\n")
		io.Copy(c, rw)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	n, _ := newHookNode(t, Config{Ingress: IngressConfig{Dir: shortDir(t)}})
	path := withIngress(t, n, "sb1", portOf(t, srv.URL))
	tr := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", path)
	}}
	defer tr.CloseIdleConnections()
	hc := &http.Client{Transport: tr} // a Timeout would wrap the upgraded connection
	for i := range 20 {
		resp, err := hc.Get(fmt.Sprintf("http://site.test/%d", i))
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if string(b) != fmt.Sprintf("site.test/%d", i) {
			t.Fatalf("got %q", b)
		}
	}
	if len(conns) != 1 {
		t.Errorf("20 requests over one kept connection made %d in the sandbox", len(conns))
	}

	resp, err := hc.Get("http://site.test/stream")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	br := bufio.NewReader(resp.Body)
	if l, err := br.ReadString('\n'); l != "one\n" {
		t.Fatalf("the first line: %q, %v", l, err)
	}
	close(next)
	if l, err := br.ReadString('\n'); l != "two\n" {
		t.Fatalf("the second line: %q, %v", l, err)
	}

	req, _ := http.NewRequest("GET", "http://site.test/ws", nil)
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	up, err := hc.Do(req)
	if err != nil || up.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("upgrade: %v, %v", up, err)
	}
	ws := up.Body.(io.ReadWriteCloser)
	defer ws.Close()
	for range 3 {
		io.WriteString(ws, "frame")
		b := make([]byte, 5)
		if _, err := io.ReadFull(ws, b); err != nil || string(b) != "frame" {
			t.Fatalf("over the upgraded connection: %q, %v", b, err)
		}
	}
}

// An open connection keeps the sandbox awake, and a new one wakes it from each
// kind of sleep but the one that a client asked for.
func TestIngressAndSleep(t *testing.T) {
	n, _ := newHookNode(t, Config{IdleTimeout: 30 * time.Millisecond, HibernateAfter: time.Hour, Ingress: IngressConfig{Dir: shortDir(t)}})
	path := withIngress(t, n, "sb1", echoServer(t))
	state := func() string {
		s, err := n.Get("sb1")
		if err != nil {
			t.Fatal(err)
		}
		if s.Ingress == nil || s.Ingress.Socket != path {
			t.Fatalf("ingress: %+v", s.Ingress)
		}
		return s.State
	}
	asleep := func(want string) {
		t.Helper()
		await(t, want, func() bool { n.reap(t.Context()); return state() == want })
	}
	c := dialSocket(t, path)
	if err := echoes(c); err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(150 * time.Millisecond); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if n.reap(t.Context()); state() != proto.StateRunning {
			t.Fatal("paused with a connection open")
		}
	}
	c.Close()
	asleep(proto.StatePaused)
	wantEcho(t, path)
	if s := state(); s != proto.StateRunning {
		t.Fatalf("a connection left it %s", s)
	}

	asleep(proto.StatePaused)
	n.cfg.HibernateAfter = time.Nanosecond
	asleep(proto.StateHibernated)
	n.cfg.HibernateAfter = time.Hour
	wantEcho(t, path)

	c = dialSocket(t, path)
	if err := echoes(c); err != nil {
		t.Fatal(err)
	}
	if _, err := n.Pause(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	wantClosed(t, c) // one that the proxy kept
	wantClosed(t, dialSocket(t, path))
	if s := state(); s != proto.StatePaused {
		t.Fatalf("a connection made it %s though a client had paused it", s)
	}
	if _, err := n.Resume(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	wantEcho(t, path)

	c = dialSocket(t, path)
	if err := echoes(c); err != nil {
		t.Fatal(err)
	}
	if _, err := n.Suspend(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	wantClosed(t, c)
	wantClosed(t, dialSocket(t, path))
	if _, err := n.Unsuspend(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	wantEcho(t, path)

	c = dialSocket(t, path)
	if err := echoes(c); err != nil {
		t.Fatal(err)
	}
	if err := n.Destroy(t.Context(), "sb1"); err != nil {
		t.Fatal(err)
	}
	wantClosed(t, c)
	if exists(path) {
		t.Error("the socket of a deleted sandbox is still there")
	}
}

func TestIngressLimit(t *testing.T) {
	n, _ := newHookNode(t, Config{Ingress: IngressConfig{Dir: shortDir(t), MaxConns: 2}})
	port := echoServer(t)
	path, other := withIngress(t, n, "sb1", port), withIngress(t, n, "sb2", port)
	a, b := dialSocket(t, path), dialSocket(t, path)
	for _, c := range []net.Conn{a, b} {
		if err := echoes(c); err != nil {
			t.Fatal(err)
		}
	}
	wantClosed(t, dialSocket(t, path))
	wantEcho(t, other) // the limit is of each
	a.Close()
	await(t, "a place for another", func() bool { return echoes(dialSocket(t, path)) == nil })
	if err := echoes(b); err != nil {
		t.Errorf("one from before the limit: %v", err)
	}
}

func TestIngressPortWithoutAServer(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	n, _ := newHookNode(t, Config{Ingress: IngressConfig{Dir: shortDir(t)}})
	path := withIngress(t, n, "sb1", portOf(t, addr))
	wantClosed(t, dialSocket(t, path))
	if ln, err = net.Listen("tcp", addr); err != nil {
		t.Skip("somebody else has the port now")
	}
	defer ln.Close()
	go func() {
		if c, err := ln.Accept(); err == nil {
			io.Copy(c, c)
			c.Close()
		}
	}()
	wantEcho(t, path)
}

// A client that is gone doesn't hold the sandbox until the port says something.
func TestIngressClientThatLeft(t *testing.T) {
	if goruntime.GOOS != "linux" {
		t.Skip("only Linux tells it from a half-close")
	}
	n, _ := newHookNode(t, Config{Ingress: IngressConfig{Dir: shortDir(t)}})
	n.ingress.grace = 0
	got := make(chan string, 2)
	path := withIngress(t, n, "sb1", tcpServer(t, func(c *net.TCPConn) {
		b, _ := io.ReadAll(c)
		got <- string(b)
		<-t.Context().Done() // it still works on the answer
	}))
	c := dialSocket(t, path)
	io.WriteString(c, "request")
	c.Close()
	if s := <-got; s != "request" {
		t.Fatalf("the port got %q", s)
	}
	e, _ := n.get("sb1")
	await(t, "no open connection", func() bool { return e.open.Load() == 0 })
	// One that only ended its side is waited for.
	c = dialSocket(t, path)
	io.WriteString(c, "request")
	c.CloseWrite()
	c.SetReadDeadline(time.Now().Add(ingressGone + 500*time.Millisecond))
	if _, err := c.Read(make([]byte, 1)); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Errorf("a client that waits for its answer: %v", err)
	}
}

// What a client sent before it left still gets to a port that reads slowly.
func TestIngressUploadOfAClientThatLeft(t *testing.T) {
	n, _ := newHookNode(t, Config{Ingress: IngressConfig{Dir: shortDir(t)}})
	read, got := make(chan struct{}), make(chan int64, 1)
	path := withIngress(t, n, "sb1", tcpServer(t, func(c *net.TCPConn) {
		c.SetReadBuffer(4 << 10)
		<-read
		k, _ := io.Copy(io.Discard, c)
		got <- k
	}))
	c := dialSocket(t, path)
	k, err := c.Write(make([]byte, 128<<10))
	if err != nil {
		t.Fatal(err)
	}
	c.Close()
	time.Sleep(2*ingressGone + 500*time.Millisecond)
	e, _ := n.get("sb1")
	if e.open.Load() != 1 {
		t.Error("the connection was given up while the port had not read")
	}
	close(read)
	if g := <-got; g != int64(k) {
		t.Errorf("the port got %d bytes of %d", g, k)
	}
	await(t, "no open connection", func() bool { return e.open.Load() == 0 })
}

// The guest must hear from the node also while its data waits for a slow client.
func TestIngressPongsBehindASlowClient(t *testing.T) {
	dir := shortDir(t)
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: filepath.Join(dir, "s"), Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	client := dialSocket(t, filepath.Join(dir, "s"))
	served, err := ln.AcceptUnix()
	if err != nil {
		t.Fatal(err)
	}
	guest, g := net.Pipe()
	done := make(chan struct{})
	go func() { pumpIngress(served, g, 5*time.Millisecond, 0); close(done) }()
	go func() {
		data := make([]byte, ptywire.MaxData)
		for ptywire.Write(guest, ptywire.Frame{Type: ptywire.TCPData, Data: data}) == nil {
		}
	}()
	guest.SetReadDeadline(time.Now().Add(20 * time.Second))
	for range 50 { // the client reads nothing
		if f, err := ptywire.Read(guest); err != nil || f.Type != ptywire.TCPPong {
			t.Fatalf("frame %#x, %v", f.Type, err)
		}
	}
	client.Close()
	guest.Close()
	<-done
}

// The next process opens the same paths for the sandboxes that it takes back,
// after a stop and after a crash, and clears those of the others.
func TestIngressOutlivesItsNode(t *testing.T) {
	dir, port := shortDir(t), echoServer(t)
	cfg := Config{Ingress: IngressConfig{Dir: dir}}
	disk := newHostDisk(t)
	n, _, _ := disk.start(t, cfg)
	slept, lost := withIngress(t, n, "slept", port), withIngress(t, n, "lost", port)
	hibernate(t, n, "slept")
	disk = disk.crashed(t) // "lost" ran, and this runtime can't leave it running
	if !exists(lost) {
		t.Fatal("no socket")
	}
	next, _, _ := disk.start(t, cfg)
	if exists(lost) {
		t.Error("the socket of a lost sandbox is still there")
	}
	if s, err := next.Get("slept"); err != nil || s.Ingress == nil || s.Ingress.Socket != slept || s.Ingress.Port != port {
		t.Fatalf("%+v, %v", s, err)
	}
	if _, err := next.Resume(t.Context(), "slept"); err != nil {
		t.Fatal(err)
	}
	wantEcho(t, slept)
	hibernate(t, next, "slept")
	if err := next.Close(); err != nil {
		t.Fatal(err)
	}
	if exists(slept) {
		t.Error("a stopped node left a socket that nobody serves")
	}

	// In another directory, by the operator's choice.
	moved := Config{Ingress: IngressConfig{Dir: shortDir(t)}}
	last, _, _ := disk.start(t, moved)
	path := filepath.Join(moved.Ingress.Dir, "slept.sock")
	if s, err := last.Get("slept"); err != nil || s.Ingress == nil || s.Ingress.Socket != path {
		t.Fatalf("%+v, %v", s, err)
	}
	if err := last.Destroy(t.Context(), "slept"); err != nil {
		t.Fatal(err)
	}
	if left, _ := os.ReadDir(filepath.Join(disk.state, ingressRoutesName)); exists(path) || len(left) != 0 {
		t.Errorf("after the delete: socket %v, records %v", exists(path), left)
	}
}

func TestIngressOfAnAdoptedSandbox(t *testing.T) {
	m, port, dir := newKeptMachine(t), echoServer(t), shortDir(t)
	in := IngressConfig{Dir: dir}
	n := startKept(t, newHostDisk(t), m)
	n.cfg.Ingress = in
	path := withIngress(t, n.Node, "sb1", port)
	wantEcho(t, path)
	if err := n.Close(); err != nil {
		t.Fatal(err)
	}
	rt := &keptRuntime{hookRuntime: &hookRuntime{bindRuntime: newBindRuntime(t), live: map[string]bool{}}, m: m}
	next := New(Config{ID: "n1", Runtime: rt, Snapshots: n.cfg.Snapshots, StateDir: n.disk.state, EgressHostAccess: true, Ingress: in,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	t.Cleanup(func() { next.Close() })
	wantEcho(t, path) // nobody called the sandbox yet
}

func TestIngressPermissions(t *testing.T) {
	gid := strconv.Itoa(os.Getegid())
	perm := func(path string) fs.FileMode {
		t.Helper()
		fi, err := os.Lstat(path)
		if err != nil {
			t.Fatal(err)
		}
		return fi.Mode().Perm()
	}
	for _, x := range []struct {
		cfg       IngressConfig
		sock, dir fs.FileMode
	}{
		{IngressConfig{}, 0o600, 0o700},
		{IngressConfig{Group: gid}, 0o660, 0o750},
		{IngressConfig{Group: gid, Mode: 0o620}, 0o620, 0o750},
	} {
		x.cfg.Dir = filepath.Join(shortDir(t), "in")
		old := syscall.Umask(0)
		n, _ := newHookNode(t, Config{Ingress: x.cfg})
		path := withIngress(t, n, "sb1", 80)
		syscall.Umask(old)
		if s, d := perm(path), perm(x.cfg.Dir); s != x.sock || d != x.dir {
			t.Errorf("%+v: socket %04o, directory %04o", x.cfg, s, d)
		}
	}

	open := shortDir(t)
	os.Chmod(open, 0o755)
	link := filepath.Join(shortDir(t), "link")
	os.Symlink(shortDir(t), link)
	for what, c := range map[string]IngressConfig{
		"open to others":     {Dir: open},
		"a link":             {Dir: link},
		"relative":           {Dir: "in"},
		"too long":           {Dir: "/" + strings.Repeat("d", 90)},
		"others may connect": {Dir: shortDir(t), Group: gid, Mode: 0o666},
		"not the owner":      {Dir: shortDir(t), Group: gid, Mode: 0o060},
		"no group":           {Dir: shortDir(t), Mode: 0o660},
		"group can't":        {Dir: shortDir(t), Group: gid, Mode: 0o640},
		"unknown group":      {Dir: shortDir(t), Group: "no-such-group-here"},
		"closed to group":    {Dir: shortDir(t), Group: gid},
	} {
		if err := c.Check(); err == nil {
			t.Errorf("%s: taken", what)
		}
	}
	if perm(open) != 0o755 {
		t.Error("the mode of a directory that isn't the node's own was changed")
	}
	if err := (IngressConfig{Dir: open, OwnDir: true}).Check(); err != nil || perm(open) != 0o700 {
		t.Errorf("the node's own directory: %v, %04o", err, perm(open))
	}

	// A sandbox without a socket is refused as a whole, and leaves nothing.
	bad, rt := newHookNode(t, Config{})
	_, err := bad.Create(t.Context(), proto.NodeCreateRequest{ID: "sb1", Ingress: &proto.IngressRequest{Port: 80}})
	if conflict := conflictError(""); !errors.As(err, &conflict) || bad.Count() != 0 || len(rt.ids()) != 0 {
		t.Errorf("%v, %d sandboxes", err, bad.Count())
	}
	// What isn't a socket is not removed for one.
	n, _ := newHookNode(t, Config{Ingress: IngressConfig{Dir: shortDir(t)}})
	file := filepath.Join(n.cfg.Ingress.Dir, "sb1.sock")
	os.WriteFile(file, nil, 0o600)
	if _, err := n.Create(t.Context(), proto.NodeCreateRequest{ID: "sb1", Ingress: &proto.IngressRequest{Port: 80}}); err == nil || !exists(file) {
		t.Errorf("a file in the place of the socket: %v", err)
	}
}

func TestIngressBlockedDir(t *testing.T) {
	top := shortDir(t) // 0700
	os.Mkdir(filepath.Join(top, "a"), 0o755)
	os.Chmod(filepath.Join(top, "a"), 0o755)
	if got := blockedDir(filepath.Join(top, "a", "in"), 1<<30); got != top {
		t.Errorf("got %q, want %q", got, top)
	}
	os.Chmod(top, 0o711)
	if got := blockedDir(filepath.Join(top, "a", "in"), 1<<30); got != "" {
		t.Errorf("got %q", got)
	}
}
