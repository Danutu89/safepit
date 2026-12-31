package e2e

import (
	"bufio"
	"context"
	"crypto/tls"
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
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/app"
	"github.com/Danutu89/safepit/internal/gateway"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// A stopper is a server that is also the node, and that a signal can stop.
type stopper struct {
	*api
	a      *app.App
	signal context.CancelFunc
	admin  string // a token
	dir    string // of the files that hold and that tell of commands
}

func startStopper(t *testing.T, cfg app.Config) *stopper {
	t.Helper()
	ctx, signal := context.WithCancel(context.Background())
	t.Cleanup(signal)
	cfg.Role, cfg.Runtime, cfg.Domain, cfg.Logger = "all", "local", "safepit-test.local", slog.New(slog.DiscardHandler)
	a, err := app.Start(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.Close() })
	hc := &http.Client{Transport: &http.Transport{Proxy: nil}, Timeout: 60 * time.Second}
	token, prefix := gateway.NewAdminToken()
	if err := a.Store.CreateAdminToken(t.Context(), store.AdminToken{ID: gateway.NewAdminID(), Hash: store.HashKey(token), Prefix: prefix, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	return &stopper{api: &api{t: t, base: a.URL, key: a.APIKey, hc: hc}, a: a, signal: signal, admin: token, dir: t.TempDir()}
}

type stopped struct {
	took time.Duration
	err  error
}

// stop is what sp server does with SIGTERM.
func (s *stopper) stop(limit time.Duration) <-chan stopped {
	out := make(chan stopped, 1)
	t0 := time.Now()
	s.signal()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), limit)
		defer cancel()
		err := s.a.Shutdown(ctx)
		out <- stopped{time.Since(t0), err}
	}()
	return out
}

func (s *stopper) path(name string) string { return filepath.Join(s.dir, name) }

func (s *stopper) exists(name string) bool {
	_, err := os.Stat(s.path(name))
	return err == nil
}

// held is a command that says that it has begun, and ends once go is there.
func (s *stopper) held(name string) string {
	return fmt.Sprintf("echo begun; touch %s; until [ -e %s ]; do sleep 0.02; done; echo end; exit 7", s.path(name), s.path("go"))
}

func (s *stopper) letGo() {
	s.t.Helper()
	if err := os.WriteFile(s.path("go"), nil, 0o600); err != nil {
		s.t.Fatal(err)
	}
}

func (s *stopper) begun(names ...string) {
	s.t.Helper()
	for _, n := range names {
		waitFor(s.t, 15*time.Second, n+" to begin", func() bool { return s.exists(n) })
	}
}

// refusing waits until the stop has closed the door.
func (s *stopper) refusing() {
	s.t.Helper()
	u, _ := url.Parse(s.base)
	waitFor(s.t, 5*time.Second, "the port to close", func() bool {
		c, err := net.Dial("tcp", u.Host)
		if err == nil {
			c.Close()
		}
		return err != nil
	})
}

type execEnd struct {
	how, out string
	code     int
	err      error
}

// exec runs shell in all the ways that a client can wait for a command.
func (s *stopper) execs(id string, shell func(how string) string) <-chan execEnd {
	ends := make(chan execEnd, 3)
	g := s.sandbox(id)
	go func() {
		var out strings.Builder
		code, err := g.ExecStream(context.Background(), proto.ExecRequest{Shell: shell("stream")}, func(ev proto.ExecEvent) {
			if ev.Type == "stdout" {
				out.WriteString(ev.Data)
			}
		})
		ends <- execEnd{"stream", out.String(), code, err}
	}()
	go func() {
		res, err := g.Exec(context.Background(), proto.ExecRequest{Shell: shell("json")})
		ends <- execEnd{"json", res.Stdout, res.ExitCode, err}
	}()
	go func() {
		end := execEnd{how: "mcp"}
		body := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"exec","arguments":{"command":%q}}}`, shell("mcp"))
		req, _ := http.NewRequest("POST", s.base+"/mcp/"+id, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+s.key)
		req.Header.Set("Content-Type", "application/json")
		resp, err := s.hc.Do(req)
		if err != nil {
			end.err = err
			ends <- end
			return
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		if end.out, end.err = string(b), err; err == nil && resp.StatusCode != http.StatusOK {
			end.err = errors.New(resp.Status)
		}
		ends <- end
	}()
	return ends
}

// What runs in the server's own sandboxes when it is stopped gets to its end,
// and its client gets all of the output and the exit code. Meanwhile nothing
// new is let in: not on new connections, and not on those that are there.
func TestStopLetsCommandsFinish(t *testing.T) {
	dir := t.TempDir()
	s := startStopper(t, app.Config{AdminListen: "127.0.0.1:0", DataDir: dir, Store: "sqlite:" + filepath.Join(dir, "sp.db"),
		NodeID: "n1", HeartbeatInterval: 20 * time.Millisecond})
	id := createSandbox(t, s.api)
	ends := s.execs(id, s.held)
	s.begun("stream", "json", "mcp")

	// Connections from before the stop on which nothing was sent yet.
	u, _ := url.Parse(s.base)
	late := []string{
		"POST /v1/sandboxes", "POST /v1/sandboxes/" + id + "/exec", "POST /v1/sandboxes/" + id + "/fork",
		"POST /v1/sandboxes/" + id + "/wake", "PUT /v1/sandboxes/" + id + "/files?path=/tmp/late", "POST /mcp/" + id, "GET /v1/sandboxes",
	}
	conns := make([]net.Conn, len(late))
	for i := range late {
		c, err := net.Dial("tcp", u.Host)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		conns[i] = c
	}
	// The server has accepted them once it answers one that came after them.
	last := *s.api
	last.hc = &http.Client{Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true}}
	last.do("GET", "/v1/sandboxes/"+id, nil, nil)

	done := s.stop(time.Minute)
	s.refusing()
	for i, what := range late {
		body := fmt.Sprintf(`{"shell":"touch %s"}`, s.path("late"))
		conns[i].SetDeadline(time.Now().Add(10 * time.Second))
		fmt.Fprintf(conns[i], "%s HTTP/1.1\r\nHost: %s\r\nAuthorization: Bearer %s\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s",
			what, u.Host, s.key, len(body), body)
		if resp, err := http.ReadResponse(bufio.NewReader(conns[i]), nil); err == nil && resp.StatusCode != http.StatusServiceUnavailable {
			t.Errorf("%s during the stop: %d", what, resp.StatusCode) // closing it without an answer is fine too
		}
	}
	// The node is still a part of the server: calls of tools go on needing it.
	beat := func() time.Time {
		n, err := s.a.Store.GetNode(t.Context(), "n1")
		if err != nil {
			t.Fatal(err)
		}
		return n.LastHeartbeat
	}
	closed := beat()
	waitFor(t, 5*time.Second, "heartbeats during the stop", func() bool { return beat().Sub(closed) > 200*time.Millisecond })

	// The admin address is open until the other one is done.
	for _, what := range late {
		method, path, _ := strings.Cut(what, " ")
		req, _ := http.NewRequest(method, s.a.AdminURL+path, strings.NewReader(fmt.Sprintf(`{"shell":"touch %s"}`, s.path("late"))))
		req.Header.Set("Authorization", "Bearer "+s.admin)
		req.Header.Set(proto.HeaderOwner, "dev")
		resp, err := s.hc.Do(req)
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		var e struct {
			Code      string
			Retryable bool
		}
		if json.Unmarshal(b, &e); resp.StatusCode != http.StatusServiceUnavailable || e.Code != "unavailable" || !e.Retryable || resp.Header.Get("Retry-After") == "" {
			t.Errorf("%s on the admin address during the stop: %d %s", what, resp.StatusCode, b)
		}
	}
	select {
	case r := <-done:
		t.Fatalf("stopped after %v (%v) with commands under way", r.took, r.err)
	case e := <-ends:
		t.Fatalf("%+v ended by itself", e)
	default:
	}
	s.letGo()
	for range 3 {
		e := <-ends
		if e.how == "mcp" {
			if e.err != nil || !strings.Contains(e.out, "end") || !strings.Contains(e.out, "7") {
				t.Errorf("%+v", e)
			}
		} else if e.err != nil || e.code != 7 || e.out != "begun\nend\n" {
			t.Errorf("%+v", e)
		}
	}
	if r := <-done; r.err != nil {
		t.Errorf("stopped after %v: %v", r.took, r.err)
	}
	if s.exists("late") {
		t.Error("a command from during the stop ran")
	}
}

// Nothing of this is a command that somebody waits for, so it holds no stop up:
// terminals, tunnels, previews, events, jobs in the background, connections.
func TestStopWaitsForCommandsOnly(t *testing.T) {
	dir := t.TempDir()
	s := startStopper(t, app.Config{AdminListen: "127.0.0.1:0", DataDir: dir, Store: "sqlite:" + filepath.Join(dir, "sp.db")})
	id := createSandbox(t, s.api)

	if res, err := s.sandbox(id).Exec(t.Context(), proto.ExecRequest{Shell: s.held("job"), Background: true}); err != nil || res.PID == 0 {
		t.Fatal(res, err)
	}
	s.begun("job")

	pty, err := s.openPTY(id, proto.PTYStartRequest{Shell: s.held("pty")})
	if err != nil {
		t.Fatal(err)
	}
	defer pty.Close()
	s.begun("pty")
	tun, err := s.openTunnel(id, hashServer(t))
	if err != nil {
		t.Fatal(err)
	}
	defer tun.Close()

	// A preview that goes on for ever, as the events of a dev server do.
	leave := make(chan struct{})
	page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "first")
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
		case <-leave:
		}
	}))
	defer page.Close()
	defer close(leave)
	pu, _ := url.Parse(page.URL)
	req, _ := http.NewRequest("POST", s.base+"/", nil) // a page may use any method
	req.Host = pu.Port() + "-" + id + ".safepit.safepit-test.local"
	resp, err := s.hc.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if _, err := io.ReadFull(resp.Body, make([]byte, 5)); err != nil {
		t.Fatal(err)
	}

	// Somebody who waits for the next event of the admin API.
	events := make(chan int, 1)
	go func() {
		req, _ := http.NewRequest("GET", s.a.AdminURL+"/admin/v1/events?after=now&wait_sec=30", nil)
		req.Header.Set("Authorization", "Bearer "+s.admin)
		resp, err := s.hc.Do(req)
		if err != nil {
			events <- 0
			return
		}
		resp.Body.Close()
		events <- resp.StatusCode
	}()
	select {
	case code := <-events:
		t.Fatalf("events: %d at once", code)
	case <-time.After(300 * time.Millisecond):
	}
	s.do("GET", "/v1/sandboxes", nil, nil) // leaves an idle connection

	r := <-s.stop(30 * time.Second)
	if r.err != nil || r.took > 10*time.Second {
		t.Errorf("stopped after %v: %v", r.took, r.err)
	}
	if code := <-events; code != http.StatusOK {
		t.Errorf("events: %d", code)
	}
}

// A command that needs longer than the stop waits is cut. Its client never gets
// an exit code, and what a restart keeps is kept as without a command.
func TestStopCutsAfterTheLimit(t *testing.T) {
	dir := t.TempDir()
	cfg := app.Config{DataDir: dir, Store: "sqlite:" + filepath.Join(dir, "sp.db"), NodeID: "n1",
		IdleTimeout: 100 * time.Millisecond, HibernateAfter: 100 * time.Millisecond, TickInterval: 25 * time.Millisecond}
	s := startStopper(t, cfg)
	asleep := createSandbox(t, s.api)
	waitState(t, s.api, asleep, proto.StateHibernated, 15*time.Second)
	id := createSandbox(t, s.api)
	ends := s.execs(id, func(how string) string { return s.held(how) + "; touch " + s.path("finished") })
	s.begun("stream", "json", "mcp")

	const limit = time.Second
	r := <-s.stop(limit)
	if !errors.Is(r.err, context.DeadlineExceeded) || r.took < limit || r.took > limit+15*time.Second {
		t.Errorf("stopped after %v: %v", r.took, r.err)
	}
	for range 3 {
		if e := <-ends; e.err == nil && !(e.how == "mcp" && strings.Contains(e.out, `"isError":true`)) {
			t.Errorf("cut, but its client got: %+v", e)
		} else if e.how == "json" && !strings.Contains(e.err.Error(), "unreachable") {
			t.Errorf("cut, and its client got no answer that says so: %v", e.err)
		}
	}

	key := s.key
	s2 := startStopper(t, cfg)
	s2.key = key
	if got, code := getSandbox(s2.api, asleep); code != http.StatusOK || got.State != proto.StateHibernated {
		t.Errorf("the hibernated sandbox: %d %+v", code, got)
	}
	if res, err := s2.sandbox(asleep).Exec(t.Context(), proto.ExecRequest{Shell: "echo here"}); err != nil || res.Stdout != "here\n" {
		t.Errorf("a command in the hibernated sandbox: %+v %v", res, err)
	}
	waitState(t, s2.api, id, proto.StateLost, 15*time.Second) // local and gVisor keep nothing that ran
}

// Over HTTP/2 the connection of a command that finishes stays open: a request
// on it is not served either.
func TestStopTakesNothingNewOverHTTP2(t *testing.T) {
	dir := t.TempDir()
	cert, key, pool := writeTestCert(t, dir)
	s := startStopper(t, app.Config{Listen: "127.0.0.1:0", TLS: app.TLSModeFiles, TLSCert: cert, TLSKey: key})
	s.hc = &http.Client{Transport: &http.Transport{Proxy: nil, ForceAttemptHTTP2: true, TLSClientConfig: &tls.Config{RootCAs: pool}}, Timeout: 60 * time.Second}
	id := createSandbox(t, s.api)
	ends := s.execs(id, s.held)
	s.begun("stream", "json", "mcp")
	done := s.stop(time.Minute)
	s.refusing()
	for range 3 {
		res, err := s.sandbox(id).Exec(t.Context(), proto.ExecRequest{Shell: "touch " + s.path("late")})
		if err == nil {
			t.Errorf("served: %+v", res)
		}
	}
	s.letGo()
	for range 3 {
		if e := <-ends; e.err != nil {
			t.Errorf("%+v", e)
		}
	}
	if r := <-done; r.err != nil || s.exists("late") {
		t.Errorf("stopped after %v: %v; the late command ran: %v", r.took, r.err, s.exists("late"))
	}
}

// checkFinished wants all of the output and the exit code from each of execs.
func checkFinished(t *testing.T, ends <-chan execEnd) {
	t.Helper()
	for range 3 {
		e := <-ends
		if e.how == "mcp" {
			if e.err != nil || !strings.Contains(e.out, "end") || !strings.Contains(e.out, "7") {
				t.Errorf("%+v", e)
			}
		} else if e.err != nil || e.code != 7 || e.out != "begun\nend\n" {
			t.Errorf("%+v", e)
		}
	}
}

// refused wants a 503 for a command, which did not run.
func (s *stopper) refused(a *api, id string) {
	s.t.Helper()
	code, body := a.doBody("POST", "/v1/sandboxes/"+id+"/exec", proto.ExecRequest{Shell: "touch " + s.path("late")})
	if code != http.StatusServiceUnavailable {
		s.t.Errorf("a command during the stop: %d %s", code, body)
	}
}

// With --ha the other replicas still send requests to the node of one that
// stops: also what came through them gets to its end, and new sandboxes go to
// other nodes.
func TestStopOfAReplicaLetsItsNodeFinish(t *testing.T) {
	dir := shortTemp(t)
	db := "sqlite:" + filepath.Join(dir, "sp.db")
	s := startStopper(t, app.Config{HA: true, DataDir: dir, Store: db, NodeID: "n1", HeartbeatInterval: 50 * time.Millisecond})
	other := plainGateway(t, app.Config{HA: true, DataDir: dir, Store: db, Domain: "safepit-test.local"})
	through := *s.api
	through.base = other.URL
	id := createSandbox(t, s.api)
	ends := s.execs(id, s.held)
	relayed := make(chan execEnd, 1)
	go func() {
		res, err := through.sandbox(id).Exec(context.Background(), proto.ExecRequest{Shell: s.held("relayed")})
		relayed <- execEnd{"json", res.Stdout, res.ExitCode, err}
	}()
	s.begun("stream", "json", "mcp", "relayed")

	done := s.stop(time.Minute)
	s.refusing()
	waitFor(t, 5*time.Second, "the node to refuse", func() bool {
		code, _ := through.doBody("POST", "/v1/sandboxes/"+id+"/exec", proto.ExecRequest{Shell: "true"})
		return code == http.StatusServiceUnavailable
	})
	s.refused(&through, id)
	if n, err := other.Store.GetNode(t.Context(), "n1"); err != nil || n.State != proto.NodeDraining {
		t.Errorf("the node is %q for the others: %v", n.State, err)
	}
	select {
	case r := <-done:
		t.Fatalf("stopped after %v (%v) with commands under way", r.took, r.err)
	default:
	}
	s.letGo()
	checkFinished(t, ends)
	if e := <-relayed; e.err != nil || e.code != 7 || e.out != "begun\nend\n" {
		t.Errorf("through the other replica: %+v", e)
	}
	if r := <-done; r.err != nil || s.exists("late") {
		t.Errorf("stopped after %v: %v; the late command ran: %v", r.took, r.err, s.exists("late"))
	}
}

// The same for a node on its own (sp join), which a gateway reaches through its
// tunnels or directly.
func TestStopOfANodeLetsCommandsFinish(t *testing.T) {
	for _, mode := range []string{"tunnel", "direct"} {
		t.Run(mode, func(t *testing.T) {
			dir := shortTemp(t)
			gw := plainGateway(t, app.Config{DataDir: dir, Store: "sqlite:" + filepath.Join(dir, "sp.db"), Domain: "safepit-test.local", HeartbeatInterval: 50 * time.Millisecond})
			join := func(id string) (*app.App, context.CancelFunc) {
				t.Helper()
				ctx, signal := context.WithCancel(context.Background())
				t.Cleanup(signal)
				cfg := app.Config{Role: "node", Runtime: "local", DataDir: filepath.Join(dir, id), NodeID: id,
					GatewayURL: gw.URL, JoinToken: gw.JoinToken, Logger: slog.New(slog.DiscardHandler)}
				if mode == "direct" {
					cfg.Listen = freeAddr(t)
					cfg.AdvertiseURL = "http://" + cfg.Listen
				}
				a, err := app.Start(ctx, cfg)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { a.Close() })
				return a, signal
			}
			n1, signal := join("n1")
			s := &stopper{api: &api{t: t, base: gw.URL, key: gw.APIKey, hc: &http.Client{Transport: &http.Transport{Proxy: nil}, Timeout: 60 * time.Second}},
				a: n1, signal: signal, dir: t.TempDir()}
			id := createSandbox(t, s.api)
			ends := s.execs(id, s.held)
			s.begun("stream", "json", "mcp")
			if open := n1.Node.Open(); open["exec"] != 3 {
				t.Errorf("open on the node: %v", open)
			}
			join("n2")

			done := s.stop(time.Minute)
			waitFor(t, 5*time.Second, "the node to refuse", func() bool {
				code, _ := s.doBody("POST", "/v1/sandboxes/"+id+"/exec", proto.ExecRequest{Shell: "true"})
				return code == http.StatusServiceUnavailable
			})
			s.refused(s.api, id)
			for range 3 {
				var sb proto.Sandbox
				if code := s.do("POST", "/v1/sandboxes", proto.CreateSandboxRequest{}, &sb); code != http.StatusCreated || sb.NodeID != "n2" {
					t.Errorf("a create during the stop: %d, on %q", code, sb.NodeID)
				}
			}
			s.letGo()
			checkFinished(t, ends)
			if r := <-done; r.err != nil || s.exists("late") {
				t.Errorf("stopped after %v: %v; the late command ran: %v", r.took, r.err, s.exists("late"))
			}
			join("n1")
			if n, err := gw.Store.GetNode(t.Context(), "n1"); err != nil || n.State != proto.NodeReady {
				t.Errorf("the node is %q after its restart: %v", n.State, err)
			}
		})
	}
}

// A second signal, and the end of the wait, cut what a node on its own runs.
func TestStopOfANodeCutsAfterTheLimit(t *testing.T) {
	dir := shortTemp(t)
	gw := plainGateway(t, app.Config{DataDir: dir, Store: "sqlite:" + filepath.Join(dir, "sp.db"), Domain: "safepit-test.local", HeartbeatInterval: 50 * time.Millisecond})
	ctx, signal := context.WithCancel(context.Background())
	defer signal()
	n1, err := app.Start(ctx, app.Config{Role: "node", Runtime: "local", DataDir: filepath.Join(dir, "n1"), NodeID: "n1",
		GatewayURL: gw.URL, JoinToken: gw.JoinToken, Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { n1.Close() })
	s := &stopper{api: &api{t: t, base: gw.URL, key: gw.APIKey, hc: &http.Client{Transport: &http.Transport{Proxy: nil}, Timeout: 60 * time.Second}},
		a: n1, signal: signal, dir: t.TempDir()}
	id := createSandbox(t, s.api)
	ends := s.execs(id, s.held)
	s.begun("stream", "json", "mcp")
	const limit = 500 * time.Millisecond
	if r := <-s.stop(limit); !errors.Is(r.err, context.DeadlineExceeded) || r.took < limit || r.took > limit+15*time.Second {
		t.Errorf("stopped after %v: %v", r.took, r.err)
	}
	for range 3 {
		if e := <-ends; e.err == nil && !(e.how == "mcp" && strings.Contains(e.out, `"isError":true`)) {
			t.Errorf("cut, but its client got: %+v", e)
		}
	}
}
