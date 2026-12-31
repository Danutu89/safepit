package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/Danutu89/safepit/internal/guest"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
	"github.com/Danutu89/safepit/internal/snapshot"
)

// fakeGuest is an in-process guest-agent served over a short Unix socket,
// enough for the node's env push, sync and exec calls in tests.
type fakeGuest struct {
	dir string
	srv *guest.Server
	ln  net.Listener
	hs  *http.Server
}

func startFakeGuest(wrap ...func(http.Handler) http.Handler) (*fakeGuest, error) {
	dir, err := os.MkdirTemp("", "spg-")
	if err != nil {
		return nil, err
	}
	root := filepath.Join(dir, "root")
	if err := os.MkdirAll(root, 0o755); err != nil {
		os.RemoveAll(dir)
		return nil, err
	}
	srv, err := guest.New(guest.Config{Root: root, StateDir: filepath.Join(dir, "state"), Env: map[string]string{"HOME": root}})
	if err != nil {
		os.RemoveAll(dir)
		return nil, err
	}
	ln, err := net.Listen("unix", filepath.Join(dir, "c.sock"))
	if err != nil {
		srv.Close()
		os.RemoveAll(dir)
		return nil, err
	}
	h := srv.ControlHandler()
	for _, w := range wrap {
		h = w(h)
	}
	hs := &http.Server{Handler: h}
	go hs.Serve(ln)
	return &fakeGuest{dir: dir, srv: srv, ln: ln, hs: hs}, nil
}

func (g *fakeGuest) dial(ctx context.Context) (net.Conn, error) {
	var d net.Dialer
	return d.DialContext(ctx, "unix", filepath.Join(g.dir, "c.sock"))
}

func (g *fakeGuest) Close() {
	g.hs.Close()
	g.ln.Close()
	g.srv.Close()
	os.RemoveAll(g.dir)
}

// bindRuntime is a fake runtime implementing EgressBinder: it accepts the
// per-sandbox egress listener on its own Unix socket path.
type bindRuntime struct {
	dir string

	mu     sync.Mutex
	specs  map[string]runtime.Spec
	lns    map[string]net.Listener
	guests map[string]*fakeGuest

	// For Create.
	createErr error
	oldAgent  bool                            // the guest's agent is from before rebuilds
	prepare   func(root string)               // puts files in the image
	wrap      func(http.Handler) http.Handler // the guest's agent; nil leaves it as it is

	room func() runtime.Room // what Room says; plenty when nil
}

func (r *bindRuntime) Room() (runtime.Room, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.room == nil {
		return runtime.Room{DiskBytes: 1 << 50, MemoryBytes: 1 << 50}, nil
	}
	return r.room(), nil
}

// withoutStartHooks leaves out of a guest's status what an old agent doesn't say.
func withoutStartHooks(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/status" {
			h.ServeHTTP(w, r)
			return
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		var st proto.GuestStatus
		if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		st.StartHooks = ""
		_ = json.NewEncoder(w).Encode(st)
	})
}

func newBindRuntime(t testing.TB) *bindRuntime {
	t.Helper()
	dir, err := os.MkdirTemp("", "spbind-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return &bindRuntime{dir: dir, specs: map[string]runtime.Spec{}, lns: map[string]net.Listener{}, guests: map[string]*fakeGuest{}}
}

func (r *bindRuntime) Name() string { return "bindfake" }

func (r *bindRuntime) EgressListen(id string) (net.Listener, error) {
	path := filepath.Join(r.dir, id+".sock")
	_ = os.Remove(path)
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	r.mu.Lock()
	r.lns[id] = ln
	r.mu.Unlock()
	return ln, nil
}

func (r *bindRuntime) Create(ctx context.Context, spec runtime.Spec) (*runtime.Instance, error) {
	r.mu.Lock()
	createErr, oldAgent, prepare := r.createErr, r.oldAgent, r.prepare
	r.mu.Unlock()
	if createErr != nil {
		return nil, createErr
	}
	var wrap []func(http.Handler) http.Handler
	if oldAgent {
		wrap = append(wrap, withoutStartHooks)
	}
	if r.wrap != nil {
		wrap = append(wrap, r.wrap)
	}
	g, err := startFakeGuest(wrap...)
	if err != nil {
		return nil, err
	}
	if prepare != nil {
		prepare(filepath.Join(g.dir, "root"))
	}
	r.mu.Lock()
	r.specs[spec.ID] = spec
	r.guests[spec.ID] = g
	r.mu.Unlock()
	return &runtime.Instance{ID: spec.ID, Runtime: r.Name()}, nil
}

func (r *bindRuntime) Dial(ctx context.Context, id string, port uint32) (net.Conn, error) {
	if port != 10000 {
		return nil, errors.New("fake: no guest listener")
	}
	r.mu.Lock()
	g := r.guests[id]
	r.mu.Unlock()
	if g == nil {
		return nil, errors.New("fake: no guest")
	}
	return g.dial(ctx)
}

func (r *bindRuntime) Pause(ctx context.Context, id string) error  { return nil }
func (r *bindRuntime) Resume(ctx context.Context, id string) error { return nil }

func (r *bindRuntime) Snapshot(ctx context.Context, id string, store snapshot.SnapshotStore, prefix string) (*snapshot.Manifest, error) {
	return &snapshot.Manifest{SandboxID: id, Runtime: r.Name(), Parts: map[string]string{}}, nil
}

func (r *bindRuntime) Restore(ctx context.Context, spec runtime.Spec, store snapshot.SnapshotStore, m *snapshot.Manifest) (*runtime.Instance, error) {
	g, err := startFakeGuest()
	if err != nil {
		return nil, err
	}
	r.mu.Lock()
	r.specs[spec.ID] = spec
	r.guests[spec.ID] = g
	r.mu.Unlock()
	return &runtime.Instance{ID: spec.ID, Runtime: r.Name()}, nil
}

func (r *bindRuntime) Destroy(ctx context.Context, id string) error {
	r.mu.Lock()
	ln := r.lns[id]
	delete(r.lns, id)
	g := r.guests[id]
	delete(r.guests, id)
	r.mu.Unlock()
	if ln != nil {
		ln.Close()
	}
	if g != nil {
		g.Close()
	}
	_ = os.Remove(filepath.Join(r.dir, id+".sock"))
	return nil
}

func (r *bindRuntime) Close() error {
	r.mu.Lock()
	guests := make([]*fakeGuest, 0, len(r.guests))
	for _, g := range r.guests {
		guests = append(guests, g)
	}
	r.guests = map[string]*fakeGuest{}
	r.mu.Unlock()
	for _, g := range guests {
		g.Close()
	}
	return nil
}

func (r *bindRuntime) spec(id string) runtime.Spec {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.specs[id]
}

func (r *bindRuntime) root(id string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if g := r.guests[id]; g != nil {
		return filepath.Join(g.dir, "root")
	}
	return ""
}

func (r *bindRuntime) ids() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var ids []string
	for id := range r.guests {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

var _ runtime.Runtime = (*bindRuntime)(nil)
var _ runtime.EgressBinder = (*bindRuntime)(nil)

// unixProxyClient returns a client that dials the proxy on its Unix socket.
func unixProxyClient(t *testing.T, sock string) *http.Client {
	t.Helper()
	tr := &http.Transport{
		Proxy: http.ProxyURL(&url.URL{Scheme: "http", Host: "proxy"}),
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", sock)
		},
	}
	t.Cleanup(tr.CloseIdleConnections)
	return &http.Client{Transport: tr}
}

func TestEgressOverBoundSocket(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		fmt.Fprint(w, "reached-upstream")
	}))
	defer up.Close()

	rt := newBindRuntime(t)
	n := New(Config{
		ID:               "n1",
		Runtime:          rt,
		EgressHostAccess: true, // the upstream of this test listens on loopback
		Logger:           slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	ctx := context.Background()
	sb, err := n.Create(ctx, proto.NodeCreateRequest{
		ID:     "sb1",
		Egress: &proto.EgressPolicy{AllowDomains: []string{"127.0.0.1"}, BlockPrivate: new(bool)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if sb.State != proto.StateRunning {
		t.Fatalf("state %s", sb.State)
	}
	sock := filepath.Join(rt.dir, "sb1.sock")
	if got := rt.spec("sb1").EgressAddr; got != "unix:"+sock {
		t.Fatalf("Spec.EgressAddr = %q, want unix:%s", got, sock)
	}

	c := unixProxyClient(t, sock)
	resp, err := c.Get(up.URL + "/x")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(b) != "reached-upstream" {
		t.Fatalf("allowed: %d %q", resp.StatusCode, b)
	}
	// Byte counters surface in the node's view: out is all that the guest wrote, so
	// headers and what is refused below too.
	presp, err := c.Post(up.URL+"/p", "text/plain", strings.NewReader("hello"))
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, presp.Body)
	presp.Body.Close()
	if presp.StatusCode != 200 {
		t.Fatalf("post: %d", presp.StatusCode)
	}
	view, err := n.Get("sb1")
	if err != nil {
		t.Fatal(err)
	}
	if view.EgressBytesIn != int64(2*len("reached-upstream")) || view.EgressBytesOut < 5 || view.EgressBytesOut > 1000 {
		t.Fatalf("view bytes in=%d out=%d", view.EgressBytesIn, view.EgressBytesOut)
	}
	dresp, err := c.Get("http://blocked.example.com/")
	if err != nil {
		t.Fatal(err)
	}
	dresp.Body.Close()
	if dresp.StatusCode != http.StatusForbidden || dresp.Header.Get("X-Safepit-Egress") != "denied" {
		t.Fatalf("denied: want 403, got %d", dresp.StatusCode)
	}

	// Fork gets its own listener and unix path under its own id.
	child, err := n.Fork(ctx, "sb1", "sb2")
	if err != nil {
		t.Fatal(err)
	}
	if child.State != proto.StateRunning {
		t.Fatalf("fork state %s", child.State)
	}
	childSock := filepath.Join(rt.dir, "sb2.sock")
	if got := rt.spec("sb2").EgressAddr; got != "unix:"+childSock {
		t.Fatalf("fork Spec.EgressAddr = %q, want unix:%s", got, childSock)
	}
	cc := unixProxyClient(t, childSock)
	cresp, err := cc.Get(up.URL + "/y")
	if err != nil {
		t.Fatal(err)
	}
	cb, _ := io.ReadAll(cresp.Body)
	cresp.Body.Close()
	if cresp.StatusCode != 200 || string(cb) != "reached-upstream" {
		t.Fatalf("fork proxy: %d %q", cresp.StatusCode, cb)
	}
	if err := n.Destroy(ctx, "sb1"); err != nil {
		t.Fatal(err)
	}
	if err := n.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestTCPFallbackKeepsTCP(t *testing.T) {
	rt := &plainRuntime{}
	n := New(Config{ID: "n1", Runtime: rt, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if _, err := n.Create(context.Background(), proto.NodeCreateRequest{ID: "sb1"}); err != nil {
		t.Fatal(err)
	}
	defer n.Close()
	addr := rt.spec("sb1").EgressAddr
	if len(addr) < 5 || addr[:5] != "tcp:1" {
		t.Fatalf("EgressAddr = %q, want tcp:127.0.0.1:...", addr)
	}
}

// plainRuntime does not implement EgressBinder.
type plainRuntime struct {
	specs map[string]runtime.Spec
	mu    sync.Mutex // Close of the node destroys several at once
	guest *fakeGuest
}

func (r *plainRuntime) Name() string { return "plainfake" }
func (r *plainRuntime) Create(ctx context.Context, spec runtime.Spec) (*runtime.Instance, error) {
	g, err := startFakeGuest()
	if err != nil {
		return nil, err
	}
	if r.specs == nil {
		r.specs = map[string]runtime.Spec{}
	}
	r.specs[spec.ID] = spec
	r.mu.Lock()
	r.guest = g
	r.mu.Unlock()
	return &runtime.Instance{ID: spec.ID, Runtime: r.Name()}, nil
}
func (r *plainRuntime) spec(id string) runtime.Spec { return r.specs[id] }
func (r *plainRuntime) Dial(ctx context.Context, id string, port uint32) (net.Conn, error) {
	r.mu.Lock()
	g := r.guest
	r.mu.Unlock()
	if g == nil {
		return nil, errors.New("no guest")
	}
	return g.dial(ctx)
}
func (r *plainRuntime) Pause(ctx context.Context, id string) error  { return nil }
func (r *plainRuntime) Resume(ctx context.Context, id string) error { return nil }
func (r *plainRuntime) Snapshot(ctx context.Context, id string, store snapshot.SnapshotStore, prefix string) (*snapshot.Manifest, error) {
	return nil, errors.New("not implemented")
}
func (r *plainRuntime) Restore(ctx context.Context, spec runtime.Spec, store snapshot.SnapshotStore, m *snapshot.Manifest) (*runtime.Instance, error) {
	return nil, errors.New("not implemented")
}
func (r *plainRuntime) Destroy(ctx context.Context, id string) error { return r.Close() }
func (r *plainRuntime) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.guest != nil {
		r.guest.Close()
		r.guest = nil
	}
	return nil
}

func TestBoundEgressReopensOnHibernateRestore(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "reached-upstream")
	}))
	defer up.Close()
	rt := newBindRuntime(t)
	n := New(Config{ID: "n1", Runtime: rt, EgressHostAccess: true, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	ctx := context.Background()
	if _, err := n.Create(ctx, proto.NodeCreateRequest{
		ID:     "sb1",
		Egress: &proto.EgressPolicy{AllowDomains: []string{"127.0.0.1"}, BlockPrivate: new(bool)},
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { n.Close() })
	sock := filepath.Join(rt.dir, "sb1.sock")
	c := unixProxyClient(t, sock)
	resp, err := c.Get(up.URL)
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("before hibernate: %d", resp.StatusCode)
	}

	// Simulate hibernation: snapshot, runtime destroy removes the socket dir,
	// sandbox becomes hibernated while the node keeps the proxy object.
	e, _ := n.get("sb1")
	e.op.Lock()
	m, err := rt.Snapshot(ctx, "sb1", nil, "h/")
	if err != nil {
		e.op.Unlock()
		t.Fatal(err)
	}
	_ = rt.Destroy(ctx, "sb1")
	e.manifest = m
	e.state.set(proto.StateHibernated)
	e.op.Unlock()
	if _, err := os.Stat(sock); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("socket still exists after runtime destroy: %v", err)
	}

	// Any call resumes: the node reopens the listener under the same id and
	// restores the sandbox; byte counters survive the cycle.
	if _, err := n.Resume(ctx, "sb1"); err != nil {
		t.Fatal(err)
	}
	c2 := unixProxyClient(t, sock)
	resp2, err := c2.Get(up.URL)
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp2.Body)
	resp2.Body.Close()
	if resp2.StatusCode != 200 {
		t.Fatalf("after restore: %d", resp2.StatusCode)
	}
	view, err := n.Get("sb1")
	if err != nil {
		t.Fatal(err)
	}
	if view.State != proto.StateRunning || view.EgressBytesIn != 2*int64(len("reached-upstream")) {
		t.Fatalf("after restore view: state=%s bytesIn=%d", view.State, view.EgressBytesIn)
	}
}

func TestNodeForkPushesOwnSandboxID(t *testing.T) {
	base, err := os.MkdirTemp("", "spnode-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(base) })
	rt, err := runtime.NewLocal(filepath.Join(base, "local"))
	if err != nil {
		t.Fatal(err)
	}
	snaps, err := snapshot.NewDisk(filepath.Join(base, "snaps"))
	if err != nil {
		t.Fatal(err)
	}
	n := New(Config{ID: "n1", Runtime: rt, Snapshots: snaps, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	ctx := context.Background()
	if _, err := n.Create(ctx, proto.NodeCreateRequest{
		ID:  "sb1",
		Env: map[string]string{"FOO": "bar"},
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { n.Close() })
	if _, err := n.Fork(ctx, "sb1", "sb2"); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(n.Handler())
	defer ts.Close()
	exec := func(id, script string) string {
		t.Helper()
		g := &guest.Client{Base: ts.URL + "/internal/v1/sandboxes/" + id + "/guest", HTTP: ts.Client()}
		res, err := g.Exec(ctx, proto.ExecRequest{Shell: script})
		if err != nil {
			t.Fatalf("exec %s: %v", id, err)
		}
		return res.Stdout
	}
	if got := exec("sb1", `printf '%s|%s' "$SAFEPIT_SANDBOX_ID" "$FOO"`); got != "sb1|bar" {
		t.Fatalf("parent env = %q, want sb1|bar", got)
	}
	if got := exec("sb2", `printf '%s|%s' "$SAFEPIT_SANDBOX_ID" "$FOO"`); got != "sb2|bar" {
		t.Fatalf("fork env = %q, want sb2|bar", got)
	}
}

func TestNodeCredentialsWriteCA(t *testing.T) {
	base, err := os.MkdirTemp("", "spnode-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(base) })
	rt, err := runtime.NewLocal(filepath.Join(base, "local"))
	if err != nil {
		t.Fatal(err)
	}
	n := New(Config{ID: "n1", Runtime: rt, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	ctx := context.Background()
	pol := &proto.EgressPolicy{
		AllowDomains: []string{"127.0.0.1"}, BlockPrivate: new(bool),
		Credentials: []proto.Credential{{Domain: "127.0.0.1", Header: "Authorization", Value: "Bearer x"}},
	}
	if _, err := n.Create(ctx, proto.NodeCreateRequest{ID: "sb1", Egress: pol}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { n.Close() })

	caPath := filepath.Join(rt.BaseDir, "sb1", "root", "etc", "safepit", "ca.pem")
	ca, err := os.ReadFile(caPath)
	if err != nil {
		t.Fatalf("CA file not written into sandbox: %v", err)
	}
	if !strings.HasPrefix(string(ca), "-----BEGIN CERTIFICATE-----") {
		t.Fatalf("CA file content: %q", ca)
	}
	ts := httptest.NewServer(n.Handler())
	defer ts.Close()
	g := &guest.Client{Base: ts.URL + "/internal/v1/sandboxes/sb1/guest", HTTP: ts.Client()}
	res, err := g.Exec(ctx, proto.ExecRequest{Shell: `printf '%s|%s' "$NODE_EXTRA_CA_CERTS" "$SAFEPIT_CA_CERT"`})
	if err != nil {
		t.Fatal(err)
	}
	if res.Stdout != "/etc/safepit/ca.pem|/etc/safepit/ca.pem" {
		t.Fatalf("sandbox env CA vars: %q", res.Stdout)
	}
	// A credential added live writes the CA into a running guest.
	pol2 := *pol
	pol2.Credentials = nil
	if err := n.SetEgress("sb1", pol2); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(caPath); err != nil {
		t.Fatal(err)
	}
	if err := n.SetEgress("sb1", *pol); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(caPath); err != nil {
		t.Fatalf("CA not rewritten after SetEgress: %v", err)
	}
}
