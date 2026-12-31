package app

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/guest"
	"github.com/Danutu89/safepit/internal/handover"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
)

// box is a machine whose sandboxes stay when the process that has them hands
// over: those of the local runtime, which here belong to the test.
type box struct {
	*runtime.Local
	mu     sync.Mutex
	paused map[string]bool
}

func newBox(t *testing.T) *box {
	t.Helper()
	l, err := runtime.NewLocal("")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	return &box{Local: l, paused: map[string]bool{}}
}

func (b *box) open(string, string, runtime.Options) (runtime.Runtime, error) { return &boxed{b}, nil }

// boxed is the runtime of one process on the box.
type boxed struct{ *box }

func (b *boxed) set(id string, paused bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.paused[id] = paused
}

func (b *boxed) Pause(ctx context.Context, id string) error {
	err := b.Local.Pause(ctx, id)
	if err == nil {
		b.set(id, true)
	}
	return err
}

func (b *boxed) Resume(ctx context.Context, id string) error {
	err := b.Local.Resume(ctx, id)
	if err == nil {
		b.set(id, false)
	}
	return err
}

func (b *boxed) Keep(id string) (*runtime.Kept, error) {
	if _, err := b.Exited(id); err {
		return nil, runtime.ErrNotFound
	}
	return &runtime.Kept{BootID: "box", ExecName: id}, nil
}

func (b *boxed) Adopt(ctx context.Context, spec runtime.Spec, k *runtime.Kept) (bool, error) {
	c, err := b.Dial(ctx, spec.ID, proto.VsockControlPort)
	b.mu.Lock()
	defer b.mu.Unlock()
	if err == nil {
		c.Close()
	} else if !b.paused[spec.ID] {
		return false, err
	}
	return b.paused[spec.ID], nil
}

func (b *boxed) Movable(string) error                        { return nil }
func (b *boxed) Spare(string, *runtime.Kept, ...string) bool { return false }
func (b *boxed) Release(string)                              {}
func (b *boxed) SweepLeftovers() error                       { return nil }
func (b *boxed) Retire()                                     {}
func (b *boxed) Close() error                                { return nil }

var (
	_ runtime.Keeper    = (*boxed)(nil)
	_ runtime.Successor = (*boxed)(nil)
)

// server is a server in a directory with a short name: its sockets are in there.
type server struct {
	t   *testing.T
	cfg Config
	log *syncBuffer
	key string
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

func newServer(t *testing.T, change func(*Config)) (*server, *App) {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "sph-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	s := &server{t: t, log: &syncBuffer{}}
	s.cfg = Config{Role: "all", Runtime: "local", Domain: "safepit-test.local", DataDir: dir, Listen: "127.0.0.1:0",
		Store: "sqlite:" + filepath.Join(dir, "safepit.db"), openRuntime: newBox(t).open,
		Logger: slog.New(slog.NewTextHandler(s.log, nil))}
	if change != nil {
		change(&s.cfg)
	}
	a, err := Start(t.Context(), s.cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.Close() })
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("log:\n%s", s.log)
		}
	})
	s.key = a.APIKey
	return s, a
}

// next starts a process that takes the place of the one that runs.
func (s *server) next(opt TakeOptions) (*App, error) {
	s.t.Helper()
	from, err := Precede(s.t.Context(), s.cfg, opt)
	if err != nil {
		return nil, err
	}
	cfg := s.cfg
	cfg.From = from
	a, err := Start(s.t.Context(), cfg)
	if err == nil {
		s.t.Cleanup(func() { a.Close() })
	}
	return a, err
}

func (s *server) call(ctx context.Context, hc *http.Client, url, method string, in, out any) error {
	b, _ := json.Marshal(in)
	req, _ := http.NewRequestWithContext(ctx, method, url, bytes.NewReader(b))
	req.Header.Set("Authorization", "Bearer "+s.key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode >= 300 {
		return fmt.Errorf("%s %s: %s: %s", method, url, resp.Status, body)
	}
	if out != nil {
		return json.Unmarshal(body, out)
	}
	return nil
}

// hcOnce is a client that keeps no connection.
func hcOnce() *http.Client {
	return &http.Client{Transport: &http.Transport{DisableKeepAlives: true, TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}
}

func (s *server) create(url string) string {
	s.t.Helper()
	var sb proto.Sandbox
	if err := s.call(s.t.Context(), hcOnce(), url+"/v1/sandboxes", "POST", map[string]any{}, &sb); err != nil {
		s.t.Fatal(err)
	}
	return sb.ID
}

func (s *server) guest(url, id string, hc *http.Client) *guest.Client {
	return &guest.Client{Base: url + "/v1/sandboxes/" + id, Public: true, HTTP: hc, Header: http.Header{"Authorization": {"Bearer " + s.key}}}
}

// load is clients that call a server all the time. Each error fails the test.
type load struct {
	t     *testing.T
	calls atomic.Int64
	stop  func()
}

func (s *server) load(url, id string) *load {
	l := &load{t: s.t}
	ctx, cancel := context.WithCancel(s.t.Context())
	var wg sync.WaitGroup
	l.stop = func() { cancel(); wg.Wait() }
	s.t.Cleanup(l.stop)
	clients := func(name string, do func(hc *http.Client) error) {
		for range 3 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				tr := &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}
				defer tr.CloseIdleConnections()
				for ctx.Err() == nil {
					if err := do(&http.Client{Transport: tr, Timeout: 20 * time.Second}); err != nil {
						s.t.Errorf("%s: %v", name, err)
						return
					}
					l.calls.Add(1)
				}
			}()
		}
	}
	all := context.WithoutCancel(ctx)
	clients("list", func(hc *http.Client) error {
		return s.call(all, hc, url+"/v1/sandboxes", "GET", nil, nil)
	})
	clients("exec", func(hc *http.Client) error {
		r, err := s.guest(url, id, hc).Exec(all, proto.ExecRequest{Cmd: []string{"echo", "hi"}})
		if err == nil && r.Stdout != "hi\n" {
			err = fmt.Errorf("answered %+v", r)
		}
		return err
	})
	clients("create", func(hc *http.Client) error {
		var sb proto.Sandbox
		if err := s.call(all, hc, url+"/v1/sandboxes", "POST", map[string]any{}, &sb); err != nil {
			return err
		}
		return s.call(all, hc, url+"/v1/sandboxes/"+sb.ID, "DELETE", nil, nil)
	})
	return l
}

func (l *load) goesOn() {
	l.t.Helper()
	before := l.calls.Load()
	waitUntil(l.t, "clients go on", func() bool { return l.calls.Load() > before+50 || l.t.Failed() })
}

// Clients of a server that is replaced notice nothing: not those that call it,
// create sandboxes or change them, nor one whose command runs meanwhile.
func TestServerIsReplacedWhileItWorks(t *testing.T) {
	s, old := newServer(t, nil)
	id := s.create(old.URL)

	l := s.load(old.URL, id)

	type ended struct {
		out string
		err error
	}
	long := func(gate string) <-chan ended {
		done := make(chan ended, 1)
		go func() {
			tr := &http.Transport{}
			defer tr.CloseIdleConnections()
			r, err := s.guest(old.URL, id, &http.Client{Transport: tr}).Exec(t.Context(),
				proto.ExecRequest{Cmd: []string{"sh", "-c", "echo start; while [ ! -e " + gate + " ]; do sleep 0.02; done; echo end"}})
			if err != nil {
				done <- ended{err: err}
				return
			}
			done <- ended{out: r.Stdout}
		}()
		return done
	}
	dir := t.TempDir()
	servers, commands := []*App{old}, []<-chan ended{}
	for i := range 3 {
		commands = append(commands, long(filepath.Join(dir, fmt.Sprint(i))))
		time.Sleep(200 * time.Millisecond)
		opt := TakeOptions{}
		if i == 2 {
			if _, err := s.next(opt); err == nil || !strings.Contains(err.Error(), "--end-old") {
				t.Fatalf("with two older processes: %v", err)
			}
			if err := os.WriteFile(filepath.Join(dir, "0"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			if r := <-commands[0]; r.err != nil || r.out != "start\nend\n" {
				t.Fatalf("the command that ran over the handover: %q, %v", r.out, r.err)
			}
			// Its process has nothing left, but maybe idle connections.
			waitUntil(t, "nothing is open in the first process", func() bool {
				old := servers[2].olders()
				return len(old) < 2 || len(old[1].Open) == 0
			})
		}
		a, err := s.next(opt)
		if err != nil {
			t.Fatal(err)
		}
		if a.URL != old.URL {
			t.Fatalf("the new process is at %s, not %s", a.URL, old.URL)
		}
		last := servers[len(servers)-1]
		select {
		case <-last.HandedOver():
		case <-time.After(5 * time.Second):
			t.Fatal("the old process doesn't know that it handed over")
		}
		go last.Retire(context.WithoutCancel(t.Context()))
		servers = append(servers, a)
		l.goesOn()
	}
	for i := range 3 {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprint(i)), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for i, c := range commands[1:] {
		if r := <-c; r.err != nil || r.out != "start\nend\n" {
			t.Errorf("command %d: %q, %v", i+1, r.out, r.err)
		}
	}
	waitUntil(t, "the old processes end", func() bool { return len(servers[3].olders()) == 0 })
	l.stop()
	nodes, err := servers[3].Store.ListNodes(t.Context())
	if err != nil || len(nodes) != 1 {
		t.Errorf("nodes: %v, %v", nodes, err)
	}
}

func waitUntil(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(20 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("not so after 20 s: %s", what)
		}
	}
}

// replace is next for a server that has to go well.
func (s *server) replace(old *App) *App {
	s.t.Helper()
	a, err := s.next(TakeOptions{})
	if err != nil {
		s.t.Fatal(err)
	}
	select {
	case <-old.HandedOver():
	case <-time.After(5 * time.Second):
		s.t.Fatal("the old process doesn't know that it handed over")
	}
	go old.Retire(context.WithoutCancel(s.t.Context()))
	return a
}

// A gateway and the node of another machine are replaced one by one.
func TestGatewayAndNodeAreReplaced(t *testing.T) {
	for name, change := range map[string]func(gw, node *Config){
		"tunnel": func(*Config, *Config) {},
		"direct": func(_, node *Config) {
			node.Listen = freePort(t)
			node.AdvertiseURL = "http://" + node.Listen
		},
		"ha":                 func(gw, _ *Config) { gw.HA = true },
		"tokens that change": func(gw, _ *Config) { gw.NodeTokenTTL, gw.HeartbeatInterval = time.Millisecond, 50*time.Millisecond },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var nodeCfg Config
			gw, g := newServer(t, func(c *Config) {
				c.Role, c.openRuntime = "gateway", nil
				change(c, &nodeCfg)
			})
			n, m := newServer(t, func(c *Config) {
				c.Role, c.Listen, c.AdvertiseURL, c.Store = "node", nodeCfg.Listen, nodeCfg.AdvertiseURL, ""
				c.GatewayURL, c.JoinToken = g.URL, g.JoinToken
			})
			id := gw.create(g.URL)
			l := gw.load(g.URL, id)
			l.goesOn()
			m = n.replace(m)
			l.goesOn()
			g = gw.replace(g)
			l.goesOn()
			m = n.replace(m)
			l.goesOn()
			gw.replace(g)
			l.goesOn()
			l.stop()
			if st := m.Status(); st.Sandboxes[proto.StateRunning] != 1 {
				t.Errorf("the node has %v", st.Sandboxes)
			}
		})
	}
}

// Over TLS too.
func TestTLSServerIsReplaced(t *testing.T) {
	s, a := newServer(t, func(c *Config) {
		c.TLS = TLSModeFiles
		c.TLSCert, c.TLSKey, _ = selfSignedCert(t, c.DataDir, "cert", 1, "127.0.0.1")
	})
	id := s.create(a.URL)
	h2 := &http.Client{Transport: &http.Transport{ForceAttemptHTTP2: true, TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}
	defer h2.CloseIdleConnections()
	hello := func() {
		t.Helper()
		req, _ := http.NewRequest("GET", a.URL+"/v1/sandboxes/"+id, nil)
		req.Header.Set("Authorization", "Bearer "+s.key)
		resp, err := h2.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if _, err := io.Copy(io.Discard, resp.Body); err != nil || resp.StatusCode != 200 {
			t.Fatalf("%s over %s: %v", resp.Status, resp.Proto, err)
		}
	}
	hello()
	l := s.load(a.URL, id)
	for range 2 {
		l.goesOn()
		a = s.replace(a)
		hello()
	}
	l.goesOn()
	l.stop()
}

// The link ends, or the new process hangs, at each step: one process has the
// server then, and no client notices.
func TestHandoverCutAtEachStep(t *testing.T) {
	was := switchLimit
	switchLimit = 2 * time.Second
	t.Cleanup(func() { switchLimit = was })
	var at atomic.Pointer[string]
	var hang atomic.Bool
	s, a := newServer(t, func(c *Config) {
		c.onStep = func(kind string, l *handover.Link) {
			if p := at.Load(); p == nil || *p != kind || !at.CompareAndSwap(p, nil) {
				return
			}
			if hang.Load() {
				time.Sleep(switchLimit + 500*time.Millisecond)
				return
			}
			l.Close()
		}
	})
	id := s.create(a.URL)
	l := s.load(a.URL, id)
	owners := func() (n int) {
		var all []proto.Sandbox
		if err := s.call(t.Context(), http.DefaultClient, a.URL+"/v1/sandboxes", "GET", nil, &all); err != nil {
			t.Error(err)
		}
		for _, sb := range all {
			if sb.ID == id && sb.State == proto.StateRunning {
				n++
			}
		}
		return n
	}
	try := func(kind string, hangs bool) {
		hang.Store(hangs)
		at.Store(&kind)
		next, err := s.next(TakeOptions{SettleTimeout: 5 * time.Second})
		if at.Load() != nil {
			t.Fatalf("%q did not come", kind)
		}
		moved := false
		select {
		case <-a.HandedOver():
			moved = true
		case <-time.After(300 * time.Millisecond):
		}
		if moved != (err == nil) {
			t.Fatalf("cut at %q: the old process says it moved: %v, the new one: %v", kind, moved, err)
		}
		if moved {
			go a.Retire(context.WithoutCancel(t.Context()))
			a = next
		}
		l.goesOn()
		if n := owners(); n != 1 {
			t.Errorf("cut at %q: the sandbox is there %d times", kind, n)
		}
		if st := a.Status(); st.Sandboxes[proto.StateRunning] < 1 {
			t.Errorf("cut at %q: the node has %v", kind, st.Sandboxes)
		}
	}
	for _, kind := range []string{msgHello, msgInventory, msgPrepared, msgSettled, msgOpened, msgSwitch, msgReady, msgCommit, msgAck} {
		try(kind, false)
		if kind != msgAck { // a cut after it is one after the handover, which cuts what is open
			try("after "+kind, false)
		}
		if t.Failed() {
			return
		}
	}
	try(msgReady, true)
	try(msgOpened, true) // longer than the limit of the switch, which did not begin
	l.stop()
}

// What goes wrong in the new process leaves the server as it was.
func TestServerGoesOnWhenItsSuccessorFails(t *testing.T) {
	s, a := newServer(t, nil)
	id := s.create(a.URL)
	l := s.load(a.URL, id)
	good := s.cfg
	for name, change := range map[string]func(*Config){
		"no runtime": func(c *Config) {
			c.openRuntime = func(string, string, runtime.Options) (runtime.Runtime, error) {
				return nil, errors.New("no runtime here")
			}
		},
		"no sandboxes":   func(c *Config) { c.openRuntime = newBox(t).open }, // another machine
		"no snapshots":   func(c *Config) { c.Snapshots = "nonsense:" },
		"another node":   func(c *Config) { c.NodeID = "other" },
		"another role":   func(c *Config) { c.Role, c.Instance = "gateway", "all" },
		"no certificate": func(c *Config) { c.TLS, c.TLSCert, c.TLSKey = TLSModeFiles, "/nowhere", "/nowhere" },
	} {
		s.cfg = good
		change(&s.cfg)
		if _, err := s.next(TakeOptions{SettleTimeout: 5 * time.Second}); err == nil {
			t.Fatalf("%s: taken over", name)
		} else {
			t.Logf("%s: %v", name, err)
		}
		l.goesOn()
	}
	s.cfg = good
	b := s.replace(a)
	l.goesOn()
	l.stop()
	if st := b.Status(); st.Sandboxes[proto.StateRunning] != 1 {
		t.Errorf("sandboxes: %v", st.Sandboxes)
	}
}

// How long requests wait must not grow much with the sandboxes: the goal is less
// than 500 ms for 100 running ones. The bound here leaves room for a machine that
// is busy with other tests.
func TestHandoverOfAHundredSandboxes(t *testing.T) {
	s, old := newServer(t, nil)
	var wg sync.WaitGroup
	for range 10 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 10 {
				if err := s.call(t.Context(), hcOnce(), old.URL+"/v1/sandboxes", "POST", map[string]any{}, nil); err != nil {
					t.Error(err)
				}
			}
		}()
	}
	wg.Wait()
	last := old
	for range 3 {
		before := len(s.log.String())
		a, err := s.next(TakeOptions{EndOld: true})
		if err != nil {
			t.Fatal(err)
		}
		go last.Retire(t.Context())
		last = a
		if n := a.Status().Sandboxes[proto.StateRunning]; n != 100 {
			t.Errorf("%d sandboxes run, not 100", n)
		}
		var held int
		waitUntil(t, "the old process says how long requests waited", func() bool {
			_, after, ok := strings.Cut(s.log.String()[before:], "held_ms=")
			return ok && strings.Contains(after, "\n") && func() bool { _, err := fmt.Sscan(after, &held); return err == nil }()
		})
		t.Logf("requests waited %d ms", held)
		if held > 2000 {
			t.Errorf("requests waited %d ms", held)
		}
	}
}
