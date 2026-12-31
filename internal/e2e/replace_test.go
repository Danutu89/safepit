package e2e

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/app"
	"github.com/Danutu89/safepit/internal/node"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
	"github.com/Danutu89/safepit/internal/snapshot"
	"github.com/Danutu89/safepit/internal/store"
)

// replica is a gateway with --ha in a process of its own: what it cuts at its end
// is cut.
type replica struct {
	url, id, joinToken, key string
	cmd                     *exec.Cmd
}

const replicaEnv = "SAFEPIT_E2E_REPLICA"

type replicaSpec struct {
	Dir, Store, Relay string
	Delay             time.Duration
}

// TestReplicaProcess is the process of a replica, and no test.
func TestReplicaProcess(t *testing.T) {
	var spec replicaSpec
	if json.Unmarshal([]byte(os.Getenv(replicaEnv)), &spec) != nil {
		t.Skip("only for startReplica")
	}
	go func() { // it doesn't outlive the test, however that ends
		io.Copy(io.Discard, os.Stdin)
		os.Exit(4)
	}()
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGTERM)
	cfg := app.Config{Role: "gateway", Listen: "127.0.0.1:0", DataDir: spec.Dir, Store: spec.Store, PreviewSecret: "preview",
		RelayListen: spec.Relay, Domain: "safepit-test.local", HA: true, ReaperInterval: 50 * time.Millisecond, Logger: slog.New(slog.DiscardHandler)}
	drainFor(&cfg, spec.Delay)
	a, err := app.Start(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Println("replica", a.URL, a.Gateway.ReplicaID(), a.JoinToken, a.APIKey)
	<-stop
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	if err := a.Shutdown(ctx); err != nil {
		os.Exit(3)
	}
	os.Exit(0)
}

func startReplica(t *testing.T, spec replicaSpec) *replica {
	t.Helper()
	b, _ := json.Marshal(spec)
	r := &replica{cmd: exec.Command(os.Args[0], "-test.run=^TestReplicaProcess$")}
	r.cmd.Env = append(os.Environ(), replicaEnv+"="+string(b))
	out, err := r.cmd.StdoutPipe()
	if err == nil {
		_, err = r.cmd.StdinPipe() // ends with this process
	}
	if err == nil {
		err = r.cmd.Start()
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.cmd.Process.Kill() })
	lines := bufio.NewReader(out)
	for r.url == "" {
		line, err := lines.ReadString('\n')
		if err != nil {
			t.Fatalf("the replica did not start: %q %v", line, err)
		}
		if f := strings.Split(strings.TrimSuffix(line, "\n"), " "); f[0] == "replica" && len(f) == 5 {
			r.url, r.id, r.joinToken, r.key = f[1], f[2], f[3], f[4]
		}
	}
	return r
}

// stop is a SIGTERM; it says how the process ended.
func (r *replica) stop() <-chan stopped {
	out, t0 := make(chan stopped, 1), time.Now()
	r.cmd.Process.Signal(syscall.SIGTERM)
	go func() {
		err := r.cmd.Wait()
		out <- stopped{time.Since(t0), err}
	}()
	return out
}

// balancer is a load balancer in front of replicas: each new connection goes to
// one that says that it is ready, in turn, or with sticky to the first of them.
type balancer struct {
	ln     net.Listener
	sticky bool
	turn   atomic.Int64
	mu     sync.Mutex
	hosts  []string // ready or not
	ready  map[string]bool
}

const readyPath = "/readyz"

func newBalancer(t *testing.T, sticky bool) *balancer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	b := &balancer{ln: ln, sticky: sticky, ready: map[string]bool{}}
	done := make(chan struct{})
	t.Cleanup(func() { close(done); ln.Close() })
	go func() {
		for {
			b.look()
			select {
			case <-done:
				return
			case <-time.After(20 * time.Millisecond):
			}
		}
	}()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go b.serve(c)
		}
	}()
	return b
}

func (b *balancer) url() string { return "http://" + b.ln.Addr().String() }

func (b *balancer) add(t *testing.T, a *replica) {
	t.Helper()
	u, _ := url.Parse(a.url)
	b.mu.Lock()
	b.hosts = append(b.hosts, u.Host)
	b.mu.Unlock()
	b.look()
	if !b.isReady(a) {
		t.Fatalf("%s is not ready", u.Host)
	}
}

func (b *balancer) isReady(a *replica) bool {
	u, _ := url.Parse(a.url)
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.ready[u.Host]
}

var lookClient = &http.Client{Timeout: time.Second, Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true}}

func (b *balancer) look() {
	b.mu.Lock()
	hosts := b.hosts
	b.mu.Unlock()
	for _, h := range hosts {
		resp, err := lookClient.Get("http://" + h + readyPath)
		if err == nil {
			resp.Body.Close()
		}
		b.mu.Lock()
		b.ready[h] = err == nil && resp.StatusCode == http.StatusOK
		b.mu.Unlock()
	}
}

func (b *balancer) serve(c net.Conn) {
	defer c.Close()
	b.mu.Lock()
	var ready []string
	for _, h := range b.hosts {
		if b.ready[h] {
			ready = append(ready, h)
		}
	}
	b.mu.Unlock()
	if len(ready) == 0 {
		return
	}
	to := ready[0]
	if !b.sticky {
		to = ready[int(b.turn.Add(1))%len(ready)]
	}
	d, err := net.Dial("tcp", to)
	if err != nil {
		return
	}
	defer d.Close()
	go func() {
		io.Copy(d, c)
		d.(*net.TCPConn).CloseWrite()
	}()
	io.Copy(c, d)
}

// echoServer answers an upgrade, or any other connection, with what it gets, of
// which the first part has to be at least 4 bytes.
func echoServer(t *testing.T) int {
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
				br := bufio.NewReader(c)
				if b, err := br.Peek(4); err == nil && string(b) == "GET " {
					if _, err := http.ReadRequest(br); err != nil {
						return
					}
					io.WriteString(c, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: echo\r\n\r\n")
				}
				io.Copy(c, br)
			}()
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port
}

// longStreams are what a client may have open for hours, on one replica.
type longStreams struct {
	t        *testing.T
	name     string
	exec     <-chan execEnd
	pty      <-chan execEnd
	typePTY  func(string)
	ptyOut   *lockedBuffer
	tunnel   io.ReadWriteCloser
	preview  net.Conn
	previewR *bufio.Reader
}

type lockedBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func openStreams(t *testing.T, name, key string, a *replica, id string, port int, goFile string) *longStreams {
	t.Helper()
	c := &api{t: t, base: a.url, key: key, hc: &http.Client{Transport: &http.Transport{Proxy: nil}}}
	s := &longStreams{t: t, name: name, ptyOut: &lockedBuffer{}}

	began, ended := make(chan struct{}), make(chan execEnd, 1)
	s.exec = ended
	go func() {
		var out strings.Builder
		begin := sync.OnceFunc(func() { close(began) })
		code, err := c.sandbox(id).ExecStream(context.Background(), proto.ExecRequest{
			Shell: fmt.Sprintf("echo begun; until [ -e %s ]; do sleep 0.05; done; echo end; exit 7", goFile)}, func(ev proto.ExecEvent) {
			if ev.Type == "stdout" {
				out.WriteString(ev.Data)
				begin()
			}
		})
		ended <- execEnd{"stream", out.String(), code, err}
	}()
	select {
	case <-began:
	case e := <-ended:
		t.Fatalf("%s: exec: %+v", name, e)
	case <-time.After(15 * time.Second):
		t.Fatalf("%s: exec did not begin", name)
	}

	p, err := c.openPTY(id, proto.PTYStartRequest{Shell: "stty -echo; echo ready; while read x; do [ \"$x\" = bye ] && exit 7; echo got $x; done"})
	if err != nil {
		t.Fatalf("%s: terminal: %v", name, err)
	}
	t.Cleanup(func() { p.Close() })
	over := make(chan execEnd, 1)
	s.pty = over
	go func() {
		code, err := p.Run(func(b []byte) error { _, err := s.ptyOut.Write(b); return err })
		over <- execEnd{"pty", s.ptyOut.String(), code, err}
	}()
	s.typePTY = func(line string) {
		if _, err := p.Write([]byte(line + "\r")); err != nil {
			t.Errorf("%s: terminal: %v", name, err)
		}
	}
	waitFor(t, 10*time.Second, name+": the terminal", func() bool { return strings.Contains(s.ptyOut.String(), "ready") })

	if s.tunnel, err = c.openTunnel(id, port); err != nil {
		t.Fatalf("%s: tunnel: %v", name, err)
	}
	t.Cleanup(func() { s.tunnel.Close() })

	u, _ := url.Parse(a.url)
	if s.preview, err = net.Dial("tcp", u.Host); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.preview.Close() })
	fmt.Fprintf(s.preview, "GET / HTTP/1.1\r\nHost: %d-%s.safepit.safepit-test.local\r\nConnection: Upgrade\r\nUpgrade: echo\r\n\r\n", port, id)
	s.previewR = bufio.NewReader(s.preview)
	if resp, err := http.ReadResponse(s.previewR, nil); err != nil || resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("%s: preview: %v %v", name, resp, err)
	}
	return s
}

// alive sends word through each of them and wants it back.
func (s *longStreams) alive(word string) {
	s.t.Helper()
	s.typePTY(word)
	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(s.ptyOut.String(), "got "+word) {
		if time.Now().After(deadline) {
			s.t.Errorf("%s: the terminal does not answer %q: %q", s.name, word, s.ptyOut.String())
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	for what, rw := range map[string]io.ReadWriter{"tunnel": s.tunnel, "preview": struct {
		io.Reader
		io.Writer
	}{s.previewR, s.preview}} {
		s.preview.SetReadDeadline(deadline)
		late := time.AfterFunc(time.Until(deadline), func() { s.tunnel.Close() })
		got := make([]byte, len(word))
		if _, err := io.WriteString(rw, word); err != nil {
			s.t.Errorf("%s: %s: %v", s.name, what, err)
		} else if _, err := io.ReadFull(rw, got); err != nil || string(got) != word {
			s.t.Errorf("%s: %s: %q %v", s.name, what, got, err)
		}
		late.Stop()
	}
	select {
	case e := <-s.exec:
		s.t.Errorf("%s: the command ended: %+v", s.name, e)
	default:
	}
}

func (s *longStreams) end() {
	s.t.Helper()
	s.typePTY("bye")
	s.tunnel.Close()
	s.preview.Close()
	for what, c := range map[string]<-chan execEnd{"exec": s.exec, "terminal": s.pty} {
		select {
		case e := <-c:
			if e.err != nil || e.code != 7 || what == "exec" && e.out != "begun\nend\n" {
				s.t.Errorf("%s: %+v", s.name, e)
			}
		case <-time.After(10 * time.Second):
			s.t.Errorf("%s: the %s did not end", s.name, what)
		}
	}
}

// load runs commands, creates and lists through base until stop, and counts what
// fails.
type load struct {
	done, failed atomic.Int64
	first        atomic.Pointer[string]
	stop         func()
}

func startLoad(t *testing.T, base, key, id string) *load {
	l := &load{}
	over := make(chan struct{})
	var wg sync.WaitGroup
	fail := func(what string, err any) {
		l.failed.Add(1)
		s := fmt.Sprintf("%s: %v", what, err)
		l.first.CompareAndSwap(nil, &s)
	}
	for i := range 8 {
		c := &api{t: t, base: base, key: key, hc: &http.Client{Timeout: 30 * time.Second,
			Transport: &http.Transport{Proxy: nil, DisableKeepAlives: i%2 == 0}}}
		wg.Add(1)
		go func() {
			defer wg.Done()
			for n := 0; ; n++ {
				select {
				case <-over:
					return
				default:
				}
				if i == 7 {
					req, _ := http.NewRequest("POST", base+"/v1/sandboxes", strings.NewReader("{}"))
					req.Header.Set("Authorization", "Bearer "+key)
					req.Header.Set("Content-Type", "application/json")
					resp, err := c.hc.Do(req)
					if err != nil {
						fail("create", err)
						continue
					}
					b, _ := io.ReadAll(resp.Body)
					resp.Body.Close()
					_, rest, _ := strings.Cut(string(b), `"id":"`)
					made, _, _ := strings.Cut(rest, `"`)
					if resp.StatusCode != http.StatusCreated || made == "" {
						fail("create", string(b))
						continue
					}
					req, _ = http.NewRequest("DELETE", base+"/v1/sandboxes/"+made, nil)
					req.Header.Set("Authorization", "Bearer "+key)
					if resp, err = c.hc.Do(req); err != nil {
						fail("delete", err)
						continue
					}
					resp.Body.Close()
					if resp.StatusCode != http.StatusNoContent {
						fail("delete", resp.Status)
						continue
					}
					l.done.Add(2)
					continue
				}
				want := fmt.Sprintf("%d-%d", i, n)
				res, err := c.sandbox(id).Exec(context.Background(), proto.ExecRequest{Shell: "echo " + want})
				if err != nil || res.Stdout != want+"\n" {
					fail("exec", fmt.Sprint(res, err))
					continue
				}
				l.done.Add(1)
			}
		}()
	}
	l.stop = sync.OnceFunc(func() { close(over); wg.Wait() })
	t.Cleanup(l.stop)
	return l
}

// Both replicas are replaced, one after the other, under load and with streams
// open on each of them. The first one has all the tunnels of the node, so that
// what is open on the second one goes through its relay. Nothing fails, and
// nothing is cut.
func TestReplacingReplicasCutsNothing(t *testing.T) {
	dir := shortTemp(t)
	lg := slog.New(slog.DiscardHandler)
	dsn := postgresSchema(t)
	started := 0
	start := func() *replica {
		t.Helper()
		started++
		spec := replicaSpec{Dir: dir, Store: "sqlite:" + filepath.Join(dir, "sp.db"), Delay: 300 * time.Millisecond}
		if dsn != "" { // as on several hosts
			spec = replicaSpec{Dir: filepath.Join(dir, fmt.Sprint(started)), Store: dsn, Relay: freeAddr(t), Delay: spec.Delay}
			if err := os.MkdirAll(spec.Dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(spec.Dir, "cluster-secret"), []byte(netSecret), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		return startReplica(t, spec)
	}
	a := start()
	clients, nodes := newBalancer(t, false), newBalancer(t, true)
	clients.add(t, a)
	nodes.add(t, a)

	rt, err := runtime.NewLocal(filepath.Join(dir, "rt"))
	if err != nil {
		t.Fatal(err)
	}
	snaps, err := snapshot.NewDisk(filepath.Join(dir, "snaps"))
	if err != nil {
		t.Fatal(err)
	}
	n := node.New(node.Config{ID: "node1", Runtime: rt, Snapshots: snaps, Logger: lg})
	nodeCtx, stopNode := context.WithCancel(context.Background())
	t.Cleanup(func() { stopNode(); n.Close() })
	if err := n.Join(nodeCtx, node.JoinConfig{GatewayURL: nodes.url(), JoinToken: a.joinToken}); err != nil {
		t.Fatal(err)
	}
	key := a.key
	b := start()
	clients.add(t, b)
	nodes.add(t, b)
	st, err := store.Open(cmp.Or(dsn, "sqlite:"+filepath.Join(dir, "sp.db")))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	routed := func(to *replica) func() bool {
		return func() bool {
			since := time.Now().UTC().Add(-10 * time.Second)
			routes, err := st.(store.NodeRouteStore).ListNodeRoutes(t.Context(), "node1", "", since, since)
			return err == nil && len(routes) == 1 && routes[0].ID == to.id
		}
	}
	waitFor(t, 5*time.Second, "the node on the first replica", routed(a))

	id := createSandbox(t, &api{t: t, base: a.url, key: key, hc: http.DefaultClient})
	goFile, port := filepath.Join(dir, "go"), echoServer(t)
	onA := openStreams(t, "on the first", key, a, id, port, goFile)
	onB := openStreams(t, "on the second, through the relay", key, b, id, port, goFile)
	l := startLoad(t, clients.url(), key, id)

	replace := func(old *replica) <-chan stopped {
		next := start()
		clients.add(t, next)
		nodes.add(t, next)
		done := old.stop()
		waitFor(t, 5*time.Second, "the balancer to see that a replica goes", func() bool { return !clients.isReady(old) })
		waitFor(t, 5*time.Second, "the port to close", func() bool {
			u, _ := url.Parse(old.url)
			c, err := net.Dial("tcp", u.Host)
			if err == nil {
				c.Close()
			}
			return err != nil
		})
		time.Sleep(500 * time.Millisecond) // the load finds what is missing now
		return done
	}
	goneA := replace(a)
	onA.alive("after the first")
	onB.alive("after the first")
	waitFor(t, 5*time.Second, "the node on the second replica", routed(b))
	goneB := replace(b)
	onA.alive("after the second")
	onB.alive("after the second")
	select {
	case r := <-goneA:
		t.Errorf("the first replica left after %v with streams open: %v", r.took, r.err)
	case r := <-goneB:
		t.Errorf("the second replica left after %v with streams open: %v", r.took, r.err)
	default:
	}
	if err := os.WriteFile(goFile, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	onB.end()
	onA.end()
	for name, gone := range map[string]<-chan stopped{"first": goneA, "second": goneB} {
		select {
		case r := <-gone:
			if r.err != nil {
				t.Errorf("the %s replica left after %v: %v", name, r.took, r.err)
			}
		case <-time.After(15 * time.Second):
			t.Errorf("the %s replica stays with nothing open", name)
		}
	}
	l.stop()
	if l.failed.Load() > 0 {
		t.Errorf("%d requests failed, first: %s", l.failed.Load(), *l.first.Load())
	}
	t.Logf("%d requests, %d failed", l.done.Load(), l.failed.Load())
	if l.done.Load() < 50 {
		t.Error("hardly any load")
	}
}

func drainFor(cfg *app.Config, d time.Duration) { cfg.DrainDelay = d }

// freeAddr is an address that nobody listens on.
func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().String()
}
